package fleet

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// DeclaredRunner is an operator-declared expectation for a registered runner.
// The console compares these declarations against polled runners in
// report-only mode; it never changes GitHub state to reconcile drift.
type DeclaredRunner struct {
	Scope       string   `json:"scope"`
	Name        string   `json:"name"`
	Host        string   `json:"host"`
	Account     string   `json:"account,omitempty"`
	Service     string   `json:"service,omitempty"`
	RunnerGroup string   `json:"runner_group,omitempty"`
	Labels      []string `json:"labels"`
}

var (
	declaredName    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	declaredHost    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	declaredLabel   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	declaredService = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]{0,63}$`)
)

// Group refresh schedule for background drift snapshots. Refresh runs on
// GroupRefresh; a snapshot stays usable until GroupMaxAge, which is longer
// than one refresh interval so a single failed refresh does not immediately
// blank the data.
const (
	GroupRefresh = 5 * time.Minute
	GroupMaxAge  = 11 * time.Minute
)

// validGroupName accepts printable Unicode up to 128 characters, rejecting
// control characters and leading or trailing whitespace.
func validGroupName(s string) bool {
	runes := []rune(s)
	if len(runes) == 0 || len(runes) > 128 {
		return false
	}
	if unicode.IsSpace(runes[0]) || unicode.IsSpace(runes[len(runes)-1]) {
		return false
	}
	for _, r := range runes {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// defaultLabels are GitHub's automatic runner labels; they are never drift.
var defaultLabels = []string{"self-hosted", "macos", "linux", "windows", "arm64", "x64", "x86", "arm"}

func isDefaultLabel(label string) bool {
	return slices.ContainsFunc(defaultLabels, func(d string) bool { return strings.EqualFold(d, label) })
}

// ValidateDeclaredRunners strictly checks the declared inventory against the
// configured scopes. It is pure so configuration and drift code share one rule.
func ValidateDeclaredRunners(declared []DeclaredRunner, scopes []string) error {
	if len(declared) > 64 {
		return errors.New("too many declared runners")
	}
	scopeSet := map[string]bool{}
	for _, s := range scopes {
		scopeSet[s] = true
	}
	seen := map[string]bool{}
	for _, d := range declared {
		if !ValidScope(d.Scope) {
			return errors.New("invalid declared runner scope")
		}
		if !scopeSet[d.Scope] {
			return errors.New("declared runner scope must exactly match a configured scope")
		}
		if !declaredName.MatchString(d.Name) || !declaredHost.MatchString(d.Host) {
			return errors.New("invalid declared runner name or host")
		}
		if d.Account != "" && !declaredName.MatchString(d.Account) {
			return errors.New("invalid declared runner account")
		}
		if d.Service != "" && !declaredService.MatchString(d.Service) {
			return errors.New("invalid declared runner service")
		}
		if d.RunnerGroup != "" && !validGroupName(d.RunnerGroup) {
			return errors.New("invalid declared runner group")
		}
		if strings.HasPrefix(d.Scope, "repos/") && d.RunnerGroup != "" {
			return errors.New("runner_group is only valid on org scopes")
		}
		if len(d.Labels) < 1 || len(d.Labels) > 32 {
			return errors.New("declared runner needs 1–32 labels")
		}
		labelSeen := map[string]bool{}
		for _, l := range d.Labels {
			if !declaredLabel.MatchString(l) || isDefaultLabel(l) || labelSeen[strings.ToLower(l)] {
				return errors.New("invalid or duplicate declared label")
			}
			labelSeen[strings.ToLower(l)] = true
		}
		key := strings.ToLower(d.Scope + "#" + d.Name)
		if seen[key] {
			return errors.New("duplicate declared runner")
		}
		seen[key] = true
	}
	return nil
}

// DriftFinding is one report-only difference between declaration and reality.
// withdrawn and group_unknown are informational; they are not drift.
type DriftFinding struct {
	Scope  string   `json:"scope"`
	Runner string   `json:"runner"`
	Kind   string   `json:"kind"` // missing | undeclared | labels | group | withdrawn | group_unknown
	Detail string   `json:"detail,omitempty"`
	Labels []string `json:"labels,omitempty"`       // declared labels not present
	Extra  []string `json:"extra_labels,omitempty"` // custom labels present but not declared
}

// GroupSource is one scope's runner-group snapshot and whether it is fresh.
type GroupSource struct {
	Fresh bool
	Names map[int64]string
}

// DriftInput carries everything the pure comparison needs.
type DriftInput struct {
	Declared []DeclaredRunner
	Polled   []Runner
	// Fresh marks scopes whose polled data is current and error-free.
	// Stale, errored or never-polled scopes must be omitted: they are
	// unknown, never missing or clean.
	Fresh map[string]bool
	// Groups carries the background group snapshots per scope.
	Groups map[string]GroupSource
	// Withdrawn marks function labels that are intentionally absent for a
	// runner, keyed by lowercased "scope#runner-id". This is the extension
	// point for later changes that withdraw labels (for example drain,
	// battery or sibling host-lock holds); today the console marks the
	// capability label of bound mac/windows workers.
	Withdrawn map[string]map[string]bool
}

func withdrawnKey(scope string, id int64) string {
	return strings.ToLower(scope + "#" + strconv.FormatInt(id, 10))
}

func compareLabels(declared, actual []string, withdrawn map[string]bool) (missing, extra, gone []string) {
	has := func(list []string, label string) bool {
		return slices.ContainsFunc(list, func(s string) bool { return strings.EqualFold(s, label) })
	}
	for _, l := range declared {
		if isDefaultLabel(l) || has(actual, l) {
			continue
		}
		if withdrawn[strings.ToLower(l)] {
			gone = append(gone, l)
			continue
		}
		missing = append(missing, l)
	}
	for _, l := range actual {
		if !isDefaultLabel(l) && !has(declared, l) {
			extra = append(extra, l)
		}
	}
	return missing, extra, gone
}

// Drift compares declared runners with polled runners, per scope. It is pure
// and read-only: offline runners are not drift, and scopes without declared
// runners produce no findings.
func Drift(in DriftInput) []DriftFinding {
	findings := []DriftFinding{}
	polled := map[string][]Runner{}
	for _, r := range in.Polled {
		polled[r.Scope] = append(polled[r.Scope], r)
	}
	declared := map[string][]DeclaredRunner{}
	scopes := []string{}
	for _, d := range in.Declared {
		if _, ok := declared[d.Scope]; !ok {
			scopes = append(scopes, d.Scope)
		}
		declared[d.Scope] = append(declared[d.Scope], d)
	}
	sort.Strings(scopes)
	for _, scope := range scopes {
		if !in.Fresh[scope] {
			continue
		}
		list := polled[scope]
		matched := map[int]bool{}
		for _, d := range declared[scope] {
			match := -1
			for i, r := range list {
				if strings.EqualFold(r.Name, d.Name) {
					match = i
					break
				}
			}
			if match < 0 {
				findings = append(findings, DriftFinding{Scope: scope, Runner: d.Name, Kind: "missing"})
				continue
			}
			matched[match] = true
			r := list[match]
			missing, extra, gone := compareLabels(d.Labels, r.Labels, in.Withdrawn[withdrawnKey(scope, r.ID)])
			if len(gone) > 0 {
				findings = append(findings, DriftFinding{Scope: scope, Runner: d.Name, Kind: "withdrawn", Labels: gone})
			}
			if len(missing) > 0 || len(extra) > 0 {
				findings = append(findings, DriftFinding{Scope: scope, Runner: d.Name, Kind: "labels", Labels: missing, Extra: extra})
			}
			if d.RunnerGroup != "" {
				src := in.Groups[scope]
				switch {
				case !src.Fresh:
					findings = append(findings, DriftFinding{Scope: scope, Runner: d.Name, Kind: "group_unknown", Detail: "group lookup failed or stale"})
				case r.RunnerGroupID == 0:
					findings = append(findings, DriftFinding{Scope: scope, Runner: d.Name, Kind: "group_unknown", Detail: "runner has no runner group"})
				default:
					// A fresh listing that maps the runner's group id to a
					// different name is drift even when the declared group is
					// absent from the listing; only unmapped or missing ids
					// are unknown.
					got, ok := src.Names[r.RunnerGroupID]
					if !ok {
						findings = append(findings, DriftFinding{Scope: scope, Runner: d.Name, Kind: "group_unknown", Detail: "runner group id not mapped"})
					} else if !strings.EqualFold(got, d.RunnerGroup) {
						findings = append(findings, DriftFinding{Scope: scope, Runner: d.Name, Kind: "group", Detail: fmt.Sprintf("expected %s, got %s", d.RunnerGroup, got)})
					}
				}
			}
		}
		for i, r := range list {
			if !matched[i] {
				findings = append(findings, DriftFinding{Scope: scope, Runner: r.Name, Kind: "undeclared"})
			}
		}
	}
	return findings
}
