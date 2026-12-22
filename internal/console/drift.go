package console

import (
	"net/http"
	"strconv"
	"strings"
	"time"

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

// driftFreshWindow is the runner-source freshness window used for drift only:
// at least 90 s and at least three poll cycles, so a slow poll interval does
// not leave every scope unknown. The web UI keeps its fixed 90 s staleness.
func driftFreshWindow(pollSeconds int) time.Duration {
	window := time.Duration(pollSeconds) * 3 * time.Second
	if window < 90*time.Second {
		window = 90 * time.Second
	}
	return window
}

// DriftReport compares the declared runner inventory with the last polled
// state, read-only. Group data comes from the background snapshots stored in
// state; a missing or stale snapshot yields group_unknown, never drift.
// unknown_count counts unknown scopes plus group_unknown and withdrawn_unknown
// findings; complete is true only when unknown_count is zero, so drift:false
// is a clean result only when complete is true.
func DriftReport(state *fleet.State, config Config) map[string]any {
	v := state.Snapshot()
	window := driftFreshWindow(config.PollSeconds)
	fresh := map[string]bool{}
	lastPoll := map[string]time.Time{}
	for scope, source := range v.Sources {
		if source.Error != "" || source.Updated == nil || v.Time.Sub(*source.Updated) > window {
			continue
		}
		fresh[scope] = true
		lastPoll[scope] = *source.Updated
	}
	groups := map[string]fleet.GroupSource{}
	for _, d := range config.Runners {
		if d.RunnerGroup == "" {
			continue
		}
		if _, ok := groups[d.Scope]; ok {
			continue
		}
		snapshot, source := state.GroupSource(d.Scope)
		groups[d.Scope] = fleet.GroupSource{Fresh: !source.Stale, Snapshot: snapshot}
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
	hosts := map[string]fleet.Host{}
	for _, h := range v.Hosts {
		hosts[h.ID] = h
	}
	capability := func(scope string, r fleet.Runner) []string {
		if !strings.HasPrefix(scope, "orgs/") {
			return nil
		}
		org := strings.ToLower(strings.TrimPrefix(scope, "orgs/"))
		for _, b := range config.MacWorkers {
			if strings.ToLower(b.Organization) == org && b.RunnerID == r.ID {
				return []string{"apple-build"}
			}
		}
		for _, b := range config.WindowsWorkers {
			if strings.ToLower(b.Organization) == org && b.RunnerID == r.ID {
				return []string{"windows-build"}
			}
		}
		return nil
	}
	reason := func(scope string, r fleet.Runner, label string) string {
		host := hosts[r.HostID]
		return fleet.CapabilityLabelReason(host, host.Stale, state.HostOnlineSince(r.HostID), lastPoll[scope], v.Time)
	}
	findings := fleet.Drift(fleet.DriftInput{Declared: config.Runners, Polled: v.Runners, Fresh: fresh, Groups: groups, Withdrawn: withdrawn, Capability: capability, CapabilityReason: reason})
	// withdrawn, ephemeral, withdrawn_unknown and group_unknown findings are
	// informational, not drift; ephemeral counts towards neither counter.
	driftCount, unknownCount := 0, 0
	for _, f := range findings {
		switch f.Kind {
		case "withdrawn", "ephemeral":
		case "withdrawn_unknown", "group_unknown":
			unknownCount++
		default:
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
	for _, scope := range scopes {
		if scope == "unknown" {
			unknownCount++
		}
	}
	return map[string]any{"time": v.Time, "scopes": scopes, "drift": driftCount > 0, "drift_count": driftCount, "unknown_count": unknownCount, "complete": unknownCount == 0, "findings": findings}
}

func driftHandler(state *fleet.State, config Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, DriftReport(state, config))
	}
}
