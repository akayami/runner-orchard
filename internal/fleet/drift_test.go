package fleet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidateDeclaredRunners(t *testing.T) {
	scopes := []string{"orgs/example", "repos/example/app"}
	valid := DeclaredRunner{Scope: "orgs/example", Name: "mac-1", Host: "host-a", Labels: []string{"apple-build", "ios"}}
	if err := ValidateDeclaredRunners([]DeclaredRunner{valid}, scopes); err != nil {
		t.Fatal("valid declaration rejected:", err)
	}
	// Dotted names/accounts/services and spaced group names are allowed.
	ok := DeclaredRunner{Scope: "orgs/example", Name: "com.example.runner", Host: "host-a",
		Account: "com.example.ci", Service: "x.service", RunnerGroup: "build team",
		Labels: []string{"apple-build"}}
	if err := ValidateDeclaredRunners([]DeclaredRunner{ok}, scopes); err != nil {
		t.Fatal("dotted/spaced declaration rejected:", err)
	}
	// Printable Unicode group names are allowed.
	ok.RunnerGroup = "build équipe 团队"
	if err := ValidateDeclaredRunners([]DeclaredRunner{ok}, scopes); err != nil {
		t.Fatal("unicode group rejected:", err)
	}
	// systemd template service names with @ are allowed for service only.
	ok.Service = "x@y"
	if err := ValidateDeclaredRunners([]DeclaredRunner{ok}, scopes); err != nil {
		t.Fatal("template service rejected:", err)
	}
	ok.Service = "x@y"
	ok.Name = "x@y"
	if err := ValidateDeclaredRunners([]DeclaredRunner{ok}, scopes); err == nil {
		t.Fatal("@ accepted in runner name")
	}
	cases := []struct {
		name     string
		declared []DeclaredRunner
		scopes   []string
	}{
		{"scope not configured", []DeclaredRunner{valid}, []string{"orgs/other"}},
		{"scope case mismatch", []DeclaredRunner{valid}, []string{"orgs/Example"}},
		{"invalid scope", []DeclaredRunner{{Scope: "bad", Name: "a", Host: "h", Labels: []string{"x"}}}, scopes},
		{"invalid name", []DeclaredRunner{{Scope: "orgs/example", Name: "../x", Host: "h", Labels: []string{"x"}}}, scopes},
		{"invalid host", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h;rm", Labels: []string{"x"}}}, scopes},
		{"empty labels", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", Labels: nil}}, scopes},
		{"default label", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", Labels: []string{"self-hosted"}}}, scopes},
		{"os label", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", Labels: []string{"macos"}}}, scopes},
		{"duplicate labels", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", Labels: []string{"ios", "IOS"}}}, scopes},
		{"duplicate runner", []DeclaredRunner{valid, {Scope: "orgs/EXAMPLE", Name: "MAC-1", Host: "host-b", Labels: []string{"apple-build"}}}, []string{"orgs/example", "orgs/EXAMPLE"}},
		{"group with control char", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", RunnerGroup: "bad\nname", Labels: []string{"x"}}}, scopes},
		{"group with trailing space", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", RunnerGroup: "name ", Labels: []string{"x"}}}, scopes},
		{"group with leading space", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", RunnerGroup: " name", Labels: []string{"x"}}}, scopes},
		{"group too long", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", RunnerGroup: strings.Repeat("g", 129), Labels: []string{"x"}}}, scopes},
		{"group on repo scope", []DeclaredRunner{{Scope: "repos/example/app", Name: "a", Host: "h", RunnerGroup: "build", Labels: []string{"x"}}}, scopes},
		{"invalid account", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", Account: "bad!", Labels: []string{"x"}}}, scopes},
	}
	for _, c := range cases {
		if err := ValidateDeclaredRunners(c.declared, c.scopes); err == nil {
			t.Errorf("%s: accepted invalid declaration", c.name)
		}
	}
	if err := ValidateDeclaredRunners(nil, scopes); err != nil {
		t.Fatal("empty inventory rejected:", err)
	}
}

func TestDriftKinds(t *testing.T) {
	declared := []DeclaredRunner{
		{Scope: "orgs/example", Name: "mac-1", Host: "h1", Labels: []string{"apple-build", "ios"}},
		{Scope: "orgs/example", Name: "mac-2", Host: "h2", Labels: []string{"apple-build"}},
		{Scope: "orgs/example", Name: "mac-3", Host: "h3", Labels: []string{"apple-build"}, RunnerGroup: "build"},
		{Scope: "orgs/example", Name: "mac-4", Host: "h4", Labels: []string{"apple-build"}},
	}
	polled := []Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "macos", "arm64", "apple-build"}},
		{Scope: "orgs/example", ID: 2, Name: "mac-2", Labels: []string{"self-hosted", "apple-build", "extra-lab"}},
		{Scope: "orgs/example", ID: 3, Name: "mac-3", Labels: []string{"apple-build"}, RunnerGroupID: 7},
		{Scope: "orgs/example", ID: 4, Name: "stray", Labels: []string{"self-hosted"}},
	}
	fresh := map[string]bool{"orgs/example": true}
	groups := map[string]GroupSource{"orgs/example": {Fresh: true, Names: map[int64]string{7: "build", 8: "other"}}}
	findings := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: groups})
	want := map[string]int{"missing": 1, "undeclared": 1, "labels": 2, "group": 0, "group_unknown": 0, "withdrawn": 0}
	got := map[string]int{}
	missingLabels, extraLabels := 0, 0
	for _, f := range findings {
		got[f.Kind]++
		if f.Kind == "labels" {
			missingLabels += len(f.Labels)
			extraLabels += len(f.Extra)
		}
	}
	if missingLabels != 1 || extraLabels != 1 {
		t.Fatalf("label drift detail wrong: %+v", findings)
	}
	for kind, n := range want {
		if got[kind] != n {
			t.Fatalf("kind %s: got %d want %d (%+v)", kind, got[kind], n, findings)
		}
	}
	// Offline runners are not drift: status is irrelevant to the comparison.
	// Stale, errored or never-polled scopes are unknown, never missing/clean.
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: map[string]bool{"orgs/example": false}}); len(got) != 0 {
		t.Fatal("stale scope reported drift:", got)
	}
	// Scopes with no declared runners produce no findings.
	if got := Drift(DriftInput{Polled: polled, Fresh: fresh}); len(got) != 0 {
		t.Fatal("undeclared-only scope produced findings:", got)
	}
}

func TestDriftGroupUnknown(t *testing.T) {
	declared := []DeclaredRunner{{Scope: "orgs/example", Name: "mac-1", Host: "h", Labels: []string{"apple-build"}, RunnerGroup: "build"}}
	polled := []Runner{{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"apple-build"}}}
	fresh := map[string]bool{"orgs/example": true}
	// No group snapshot at all: unknown, not drift.
	got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh})
	if len(got) != 1 || got[0].Kind != "group_unknown" {
		t.Fatal("missing group snapshot not reported unknown:", got)
	}
	// Stale or failed snapshot: unknown.
	stale := GroupSource{Fresh: false, Names: map[int64]string{7: "build"}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": stale}}); len(got) != 1 || got[0].Kind != "group_unknown" {
		t.Fatal("stale group snapshot not reported unknown:", got)
	}
	// Runner without a group id: unknown.
	match := GroupSource{Fresh: true, Names: map[int64]string{7: "build"}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": match}}); len(got) != 1 || got[0].Kind != "group_unknown" {
		t.Fatal("runner without group id not reported unknown:", got)
	}
	// Fresh snapshot but the runner's group id maps to another name: drift,
	// even though the declared group is absent from the listing.
	polled[0].RunnerGroupID = 7
	other := GroupSource{Fresh: true, Names: map[int64]string{7: "other"}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": other}}); len(got) != 1 || got[0].Kind != "group" {
		t.Fatal("mismatched group not reported as drift:", got)
	}
	// Runner group id not mapped: unknown.
	polled[0].RunnerGroupID = 9
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": match}}); len(got) != 1 || got[0].Kind != "group_unknown" {
		t.Fatal("unmapped group id not reported unknown:", got)
	}
	// Matching group is clean.
	polled[0].RunnerGroupID = 7
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": match}}); len(got) != 0 {
		t.Fatal("matching group reported drift:", got)
	}
}

func TestDriftWithdrawnLabels(t *testing.T) {
	declared := []DeclaredRunner{{Scope: "orgs/example", Name: "mac-1", Host: "h", Labels: []string{"apple-build", "ios"}}}
	polled := []Runner{{Scope: "orgs/example", ID: 9, Name: "mac-1", Labels: []string{"ios"}}}
	fresh := map[string]bool{"orgs/example": true}
	// Without the withdrawal marker the missing capability label is drift.
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh}); len(got) != 1 || got[0].Kind != "labels" {
		t.Fatal("missing capability label not reported as drift:", got)
	}
	// With the marker it is a withdrawn finding, not labels drift.
	withdrawn := map[string]map[string]bool{"orgs/example#9": {"apple-build": true}}
	got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Withdrawn: withdrawn})
	if len(got) != 1 || got[0].Kind != "withdrawn" || len(got[0].Labels) != 1 || got[0].Labels[0] != "apple-build" {
		t.Fatal("withdrawn finding wrong:", got)
	}
}

func TestGroupsSnapshotNoSharedBackoff(t *testing.T) {
	groupCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/orgs/example/actions/runner-groups" {
			groupCalls++
			w.WriteHeader(403)
			return
		}
		_, _ = w.Write([]byte(`{"total_count":1,"runners":[{"id":5,"name":"mac-1","os":"macOS","status":"online","runner_group_id":12,"labels":[{"name":"apple-build"}]}]}`))
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	if _, err := g.GroupsSnapshot(context.Background(), "example"); err == nil {
		t.Fatal("403 accepted")
	}
	if !g.RetryAfter.IsZero() {
		t.Fatal("groups failure set shared backoff")
	}
	// Runner polling still works immediately after the groups failure.
	runners, err := g.Runners(context.Background(), "orgs/example")
	if err != nil || len(runners) != 1 || runners[0].RunnerGroupID != 12 {
		t.Fatal(runners, err)
	}
	if groupCalls != 1 {
		t.Fatal(groupCalls)
	}
}

func TestGroupSourceFreshness(t *testing.T) {
	s := New()
	now := time.Now()
	s.now = func() time.Time { return now }
	s.UpdateGroups("orgs/example", map[int64]string{1: "build"}, nil)
	names, source := s.GroupSource("orgs/example")
	if len(names) != 1 || source.Stale {
		t.Fatal("fresh snapshot not fresh:", names, source)
	}
	// Just below GroupMaxAge the snapshot is still fresh.
	now = now.Add(GroupMaxAge - time.Second)
	if _, source := s.GroupSource("orgs/example"); source.Stale {
		t.Fatal("snapshot aged just under GroupMaxAge marked stale")
	}
	// Just above GroupMaxAge it is stale.
	now = now.Add(2 * time.Second)
	if _, source := s.GroupSource("orgs/example"); !source.Stale {
		t.Fatal("snapshot aged past GroupMaxAge not stale")
	}
	// A failed refresh keeps the last names but marks them not fresh.
	s.UpdateGroups("orgs/example", nil, context.DeadlineExceeded)
	names, source = s.GroupSource("orgs/example")
	if len(names) != 1 || !source.Stale {
		t.Fatal("failed refresh lost names or stayed fresh:", names, source)
	}
	// Never-polled scope is unknown.
	_, source = s.GroupSource("orgs/other")
	if !source.Stale {
		t.Fatal("never-polled scope not unknown")
	}
}

func TestRunnersParseGroupID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"total_count":1,"runners":[{"id":5,"name":"mac-1","os":"macOS","status":"online","runner_group_id":12,"labels":[{"name":"apple-build"}]}]}`))
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	runners, err := g.Runners(context.Background(), "orgs/example")
	if err != nil || len(runners) != 1 || runners[0].RunnerGroupID != 12 {
		t.Fatal(runners, err)
	}
}
