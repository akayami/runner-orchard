package console

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/akayami/runner-orchard/internal/fleet"
)

// GroupScopes maps the organization name to the exact configured scope for
// every org scope that declares a runner_group. The background poll loop
// fetches these groups on its own slower schedule; drift requests never call
// GitHub.
func (c Config) GroupScopes() map[string]string {
	out := map[string]string{}
	for _, d := range c.Runners {
		if d.RunnerGroup == "" || !strings.HasPrefix(d.Scope, "orgs/") {
			continue
		}
		out[strings.TrimPrefix(d.Scope, "orgs/")] = d.Scope
	}
	return out
}

// DriftReport compares the declared runner inventory with the last polled
// state, read-only. Group data comes from the background snapshots stored in
// state; a missing or stale snapshot yields group_unknown, never drift.
func DriftReport(state *fleet.State, config Config) map[string]any {
	v := state.Snapshot()
	fresh := map[string]bool{}
	for scope, source := range v.Sources {
		fresh[scope] = !source.Stale
	}
	groups := map[string]fleet.GroupSource{}
	for _, d := range config.Runners {
		if d.RunnerGroup == "" {
			continue
		}
		if _, ok := groups[d.Scope]; ok {
			continue
		}
		names, source := state.GroupSource(d.Scope)
		groups[d.Scope] = fleet.GroupSource{Fresh: !source.Stale, Names: names}
	}
	// Extension point: labels intentionally withdrawn for bound workers.
	// A later change can extend this for drain, battery or sibling
	// host-lock holds without touching the pure comparison.
	withdrawn := map[string]map[string]bool{}
	mark := func(org string, id int64, label string) {
		key := strings.ToLower("orgs/" + org + "#" + strconv.FormatInt(id, 10))
		if withdrawn[key] == nil {
			withdrawn[key] = map[string]bool{}
		}
		withdrawn[key][strings.ToLower(label)] = true
	}
	for _, b := range config.MacWorkers {
		mark(b.Organization, b.RunnerID, "apple-build")
	}
	for _, b := range config.WindowsWorkers {
		mark(b.Organization, b.RunnerID, "windows-build")
	}
	findings := fleet.Drift(fleet.DriftInput{Declared: config.Runners, Polled: v.Runners, Fresh: fresh, Groups: groups, Withdrawn: withdrawn})
	// withdrawn and group_unknown findings are informational, not drift.
	driftCount := 0
	for _, f := range findings {
		if f.Kind != "withdrawn" && f.Kind != "group_unknown" {
			driftCount++
		}
	}
	scopes := map[string]string{}
	for _, d := range config.Runners {
		if _, ok := scopes[d.Scope]; !ok {
			scopes[d.Scope] = "unknown"
		}
		if fresh[d.Scope] {
			scopes[d.Scope] = "checked"
		}
	}
	return map[string]any{"time": v.Time, "scopes": scopes, "drift": driftCount > 0, "drift_count": driftCount, "findings": findings}
}

func driftHandler(state *fleet.State, config Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, DriftReport(state, config))
	}
}
