package fleet

import (
	"context"
	"fmt"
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
		{"system label only", []DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", Labels: []string{"orchard-managed"}}}, scopes},
	}
	for _, c := range cases {
		if err := ValidateDeclaredRunners(c.declared, c.scopes); err == nil {
			t.Errorf("%s: accepted invalid declaration", c.name)
		}
	}
	// A function label plus the system label is accepted.
	if err := ValidateDeclaredRunners([]DeclaredRunner{{Scope: "orgs/example", Name: "a", Host: "h", Labels: []string{"apple-build", "orchard-managed"}}}, scopes); err != nil {
		t.Fatal("function label with system label rejected:", err)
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
		{Scope: "orgs/example", ID: 3, Name: "mac-3", Labels: []string{"apple-build"}},
		{Scope: "orgs/example", ID: 4, Name: "stray", Labels: []string{"self-hosted"}},
	}
	fresh := map[string]bool{"orgs/example": true}
	groups := map[string]GroupSource{"orgs/example": {Fresh: true, Snapshot: GroupSnapshot{
		Names:   map[int64]string{7: "build", 8: "other"},
		Members: map[int64]string{3: "build"},
	}}}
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
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh}); len(got) != 1 || got[0].Kind != "group_unknown" {
		t.Fatal("missing group snapshot not reported unknown:", got)
	}
	// Stale or failed snapshot: unknown.
	stale := GroupSource{Fresh: false, Snapshot: GroupSnapshot{Names: map[int64]string{7: "build"}}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": stale}}); len(got) != 1 || got[0].Kind != "group_unknown" {
		t.Fatal("stale group snapshot not reported unknown:", got)
	}
	// Fresh snapshot but the runner is in no fetched group: unknown.
	empty := GroupSource{Fresh: true, Snapshot: GroupSnapshot{Names: map[int64]string{7: "build"}}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": empty}}); len(got) != 1 || got[0].Kind != "group_unknown" {
		t.Fatal("runner outside fetched groups not reported unknown:", got)
	}
	// Runner in a group with another name: drift, even though the declared
	// group is absent from the listing.
	other := GroupSource{Fresh: true, Snapshot: GroupSnapshot{Names: map[int64]string{8: "other"}, Members: map[int64]string{1: "other"}}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh, Groups: map[string]GroupSource{"orgs/example": other}}); len(got) != 1 || got[0].Kind != "group" {
		t.Fatal("mismatched group not reported as drift:", got)
	}
	// Matching membership is clean.
	match := GroupSource{Fresh: true, Snapshot: GroupSnapshot{Names: map[int64]string{7: "build"}, Members: map[int64]string{1: "build"}}}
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

func TestDriftCapability(t *testing.T) {
	declared := []DeclaredRunner{{Scope: "orgs/example", Name: "mac-1", Host: "h", Labels: []string{"apple-build", "ios"}}}
	polled := []Runner{{Scope: "orgs/example", ID: 9, Name: "mac-1", Labels: []string{"ios"}}}
	fresh := map[string]bool{"orgs/example": true}
	capability := func(scope string, r Runner) []string { return []string{"apple-build"} }
	for reason, want := range map[string]string{
		"withdrawn": "withdrawn",
		"drift":     "labels",
		"no host":   "withdrawn_unknown",
	} {
		got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: fresh,
			Capability:       capability,
			CapabilityReason: func(scope string, r Runner, label string) string { return reason }})
		if len(got) != 1 || got[0].Kind != want {
			t.Fatalf("reason %s: got %+v want %s", reason, got, want)
		}
		if want == "withdrawn_unknown" && got[0].Reason != reason {
			t.Fatal("reason not carried:", got)
		}
	}
}

func TestSystemLabelIgnored(t *testing.T) {
	// orchard-managed is a system label: present on the runner but not
	// declared, and never counted as a function label.
	declared := []DeclaredRunner{{Scope: "orgs/example", Name: "mac-1", Host: "h", Labels: []string{"apple-build"}}}
	polled := []Runner{{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "orchard-managed", "apple-build"}}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: map[string]bool{"orgs/example": true}}); len(got) != 0 {
		t.Fatal("system label produced findings:", got)
	}
}

// Real GitHub response shapes, with synthetic names.
const runnerFixture = `{"total_count":1,"runners":[{"id":1,"name":"mac-1","os":"macOS","status":"online","busy":false,"version":"2.320.0","labels":[{"id":1,"name":"self-hosted","type":"organization"},{"id":2,"name":"apple-build","type":"custom"}]}]}`
const groupFixture = `{"total_count":1,"runner_groups":[{"id":7,"name":"build","visibility":"selected","default":false,"inherited":false,"allows_public_repositories":false,"runners_url":"https://api.github.com/orgs/example/actions/runner-groups/7/runners"}]}`

func TestRunnersRealShape(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(runnerFixture))
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	runners, err := g.Runners(context.Background(), "orgs/example")
	if err != nil || len(runners) != 1 {
		t.Fatal(runners, err)
	}
	r := runners[0]
	if r.ID != 1 || r.Name != "mac-1" || r.OS != "macOS" || r.Status != "online" || r.Busy {
		t.Fatal("runner fields wrong:", r)
	}
	if len(r.Labels) != 2 || r.Labels[0] != "self-hosted" || r.Labels[1] != "apple-build" {
		t.Fatal("labels wrong:", r.Labels)
	}
}

func TestEphemeralUndeclared(t *testing.T) {
	declared := []DeclaredRunner{{Scope: "orgs/example", Name: "mac-1", Host: "h", Labels: []string{"apple-build"}}}
	polled := []Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"apple-build"}},
		{Scope: "orgs/example", ID: 2, Name: "a", Labels: nil},
		{Scope: "orgs/example", ID: 3, Name: "b", Labels: []string{"self-hosted"}},
		{Scope: "orgs/example", ID: 4, Name: "c", Labels: []string{"orchard-managed"}},
		{Scope: "orgs/example", ID: 5, Name: "d", Labels: []string{"custom-lab"}},
	}
	findings := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: map[string]bool{"orgs/example": true}})
	want := map[string]string{"a": "ephemeral", "b": "undeclared", "c": "undeclared", "d": "undeclared"}
	if len(findings) != len(want) {
		t.Fatal("unexpected finding count:", findings)
	}
	for _, f := range findings {
		if want[f.Runner] != f.Kind {
			t.Fatalf("runner %s: got %s want %s", f.Runner, f.Kind, want[f.Runner])
		}
	}
	// A declared runner with an empty label list still reports its missing
	// labels as drift.
	declared = []DeclaredRunner{{Scope: "orgs/example", Name: "mac-1", Host: "h", Labels: []string{"apple-build"}}}
	polled = []Runner{{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: nil}}
	if got := Drift(DriftInput{Declared: declared, Polled: polled, Fresh: map[string]bool{"orgs/example": true}}); len(got) != 1 || got[0].Kind != "labels" || len(got[0].Labels) != 1 {
		t.Fatal("declared runner with no labels not drift:", got)
	}
}

func TestGroupsSnapshotMembership(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/example/actions/runner-groups":
			_, _ = w.Write([]byte(groupFixture))
		case "/orgs/example/actions/runner-groups/7/runners":
			_, _ = w.Write([]byte(runnerFixture))
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	snapshot, err := g.GroupsSnapshot(context.Background(), "example")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Names[7] != "build" || snapshot.Members[1] != "build" {
		t.Fatal("membership wrong:", snapshot)
	}
}

func TestGroupsSnapshotPagination(t *testing.T) {
	groupPages := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/orgs/example/actions/runner-groups":
			groupPages++
			if groupPages == 1 {
				groups := make([]string, 100)
				for i := range groups {
					groups[i] = fmt.Sprintf(`{"id":%d,"name":"g%d","visibility":"selected","default":false,"inherited":false,"allows_public_repositories":false}`, i+1, i+1)
				}
				_, _ = fmt.Fprintf(w, `{"total_count":101,"runner_groups":[%s]}`, strings.Join(groups, ","))
			} else {
				_, _ = w.Write([]byte(`{"total_count":101,"runner_groups":[{"id":101,"name":"g101","visibility":"selected","default":false,"inherited":false,"allows_public_repositories":false}]}`))
			}
		case strings.HasPrefix(r.URL.Path, "/orgs/example/actions/runner-groups/"):
			// Group 1 spans two runner pages; every other group has one runner.
			gid := strings.TrimPrefix(r.URL.Path, "/orgs/example/actions/runner-groups/")
			gid = strings.TrimSuffix(strings.Split(gid, "/")[0], "/runners")
			if gid == "1" && r.URL.Query().Get("page") == "1" {
				runners := make([]string, 100)
				for i := range runners {
					runners[i] = fmt.Sprintf(`{"id":%d,"name":"r%d","os":"macOS","status":"online","busy":false,"version":"2.320.0","labels":[]}`, 1000+i, 1000+i)
				}
				_, _ = fmt.Fprintf(w, `{"total_count":101,"runners":[%s]}`, strings.Join(runners, ","))
			} else if gid == "1" {
				_, _ = w.Write([]byte(`{"total_count":101,"runners":[{"id":1100,"name":"r1100","os":"macOS","status":"online","busy":false,"version":"2.320.0","labels":[]}]}`))
			} else {
				_, _ = fmt.Fprintf(w, `{"total_count":1,"runners":[{"id":%s,"name":"rx","os":"macOS","status":"online","busy":false,"version":"2.320.0","labels":[]}]}`, gid)
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	snapshot, err := g.GroupsSnapshot(context.Background(), "example")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Names) != 101 || snapshot.Names[101] != "g101" {
		t.Fatal("group pagination wrong:", len(snapshot.Names))
	}
	if len(snapshot.Members) != 201 || snapshot.Members[1100] != "g1" || snapshot.Members[2] != "g2" {
		t.Fatal("group runner pagination wrong:", len(snapshot.Members))
	}
}

func TestGroupsSnapshotErrorNoPartial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/orgs/example/actions/runner-groups" {
			_, _ = w.Write([]byte(groupFixture))
			return
		}
		w.WriteHeader(500)
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	snapshot, err := g.GroupsSnapshot(context.Background(), "example")
	if err == nil {
		t.Fatal("mid-pagination error accepted")
	}
	if len(snapshot.Names) != 0 || len(snapshot.Members) != 0 {
		t.Fatal("partial snapshot returned:", snapshot)
	}
}

func TestGroupsSnapshotRespectsBackoff(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(groupFixture))
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	g.RetryAfter = time.Now().Add(time.Minute)
	if _, err := g.GroupsSnapshot(context.Background(), "example"); err == nil {
		t.Fatal("fetch during backoff accepted")
	}
	if calls != 0 {
		t.Fatal("requests made during backoff:", calls)
	}
	// The groups fetch must never set the shared backoff itself.
	g.RetryAfter = time.Time{}
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
	}))
	defer server2.Close()
	g.Base = server2.URL
	if _, err := g.GroupsSnapshot(context.Background(), "example"); err == nil {
		t.Fatal("403 accepted")
	}
	if !g.RetryAfter.IsZero() {
		t.Fatal("groups failure set shared backoff")
	}
}

func TestOnlineSinceTracking(t *testing.T) {
	base := time.Now()
	clock := base
	s := New()
	s.SetClock(func() time.Time { return clock })
	online := &WorkerStatus{State: "online", Eligible: true}
	paused := &WorkerStatus{State: "paused", PauseUntil: &base}
	report := func(worker *WorkerStatus) Report {
		return Report{Schema: 1, ID: "host-1", Name: "Host", OS: "darwin", Arch: "arm64", Cores: 8, Worker: worker}
	}
	// Continuous online keeps the transition time.
	clock = base
	if err := s.Ingest(report(online)); err != nil {
		t.Fatal(err)
	}
	if got := s.HostOnlineSince("host-1"); !got.Equal(base) {
		t.Fatal("first online not tracked:", got)
	}
	clock = base.Add(10 * time.Second)
	if err := s.Ingest(report(online)); err != nil {
		t.Fatal(err)
	}
	if got := s.HostOnlineSince("host-1"); !got.Equal(base) {
		t.Fatal("continuous online reset the transition:", got)
	}
	// A non-online report resets it.
	clock = base.Add(20 * time.Second)
	if err := s.Ingest(report(paused)); err != nil {
		t.Fatal(err)
	}
	clock = base.Add(30 * time.Second)
	if err := s.Ingest(report(online)); err != nil {
		t.Fatal(err)
	}
	if got := s.HostOnlineSince("host-1"); !got.Equal(base.Add(30 * time.Second)) {
		t.Fatal("paused did not reset the transition:", got)
	}
	// A gap over the freshness window resets it too.
	clock = base.Add(76 * time.Second)
	if err := s.Ingest(report(online)); err != nil {
		t.Fatal(err)
	}
	if got := s.HostOnlineSince("host-1"); !got.Equal(base.Add(76 * time.Second)) {
		t.Fatal("gap did not reset the transition:", got)
	}
}

func TestGroupsSnapshotGroupRunnerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/example/actions/runner-groups":
			_, _ = w.Write([]byte(groupFixture))
		case "/orgs/example/actions/runner-groups/7/runners":
			if r.URL.Query().Get("page") == "1" {
				runners := make([]string, 100)
				for i := range runners {
					runners[i] = fmt.Sprintf(`{"id":%d,"name":"r%d","os":"macOS","status":"online","busy":false,"version":"2.320.0","labels":[]}`, i+1, i+1)
				}
				_, _ = fmt.Fprintf(w, `{"total_count":101,"runners":[%s]}`, strings.Join(runners, ","))
				return
			}
			w.WriteHeader(500)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	snapshot, err := g.GroupsSnapshot(context.Background(), "example")
	if err == nil {
		t.Fatal("group runner page error accepted")
	}
	if len(snapshot.Names) != 0 || len(snapshot.Members) != 0 {
		t.Fatal("partial snapshot returned:", snapshot)
	}
}

func TestGroupSourceFreshness(t *testing.T) {
	s := New()
	now := time.Now()
	s.now = func() time.Time { return now }
	snapshot := GroupSnapshot{Names: map[int64]string{1: "build"}, Members: map[int64]string{5: "build"}}
	s.UpdateGroups("orgs/example", snapshot, nil)
	got, source := s.GroupSource("orgs/example")
	if got.Names[1] != "build" || got.Members[5] != "build" || source.Stale {
		t.Fatal("fresh snapshot not fresh:", got, source)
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
	s.UpdateGroups("orgs/example", GroupSnapshot{}, context.DeadlineExceeded)
	got, source = s.GroupSource("orgs/example")
	if len(got.Names) != 1 || !source.Stale {
		t.Fatal("failed refresh lost names or stayed fresh:", got, source)
	}
	// Never-polled scope is unknown.
	_, source = s.GroupSource("orgs/other")
	if !source.Stale {
		t.Fatal("never-polled scope not unknown")
	}
}

func TestCapabilityLabelReason(t *testing.T) {
	now := time.Now()
	ac := true
	online := WorkerStatus{State: "online", Eligible: true}
	host := Host{Report: Report{Power: &Power{AC: &ac}, Worker: &online, Runners: []RunnerRef{{Scope: "orgs/example", ID: 1}}}, Received: now.Add(-10 * time.Second)}
	// Fresh telemetry, online since before the last poll, and the latest
	// report at least the margin after the poll: drift.
	if got := CapabilityLabelReason(host, false, now.Add(-20*time.Second), now.Add(-20*time.Second), now); got != "drift" {
		t.Fatal("online worker not drift:", got)
	}
	// Latest report too close to the poll: the poll may have run before the
	// label was withdrawn, so this is unknown.
	if got := CapabilityLabelReason(host, false, now.Add(-20*time.Second), now, now); got != "telemetry older than runner poll" {
		t.Fatal("recent telemetry not unknown:", got)
	}
	// Online only after the last poll: the poll cannot prove drift.
	if got := CapabilityLabelReason(host, false, now.Add(-5*time.Second), now.Add(-30*time.Second), now); got != "poll older than online transition" {
		t.Fatal("late transition not unknown:", got)
	}
	// Battery: withdrawn.
	off := false
	battery := host
	battery.Power = &Power{AC: &off}
	if got := CapabilityLabelReason(battery, false, now, now, now); got != "withdrawn" {
		t.Fatal("battery not withdrawn:", got)
	}
	// Paused: withdrawn.
	pauseUntil := now.Add(time.Hour)
	paused := host
	paused.Worker = &WorkerStatus{State: "paused", PauseUntil: &pauseUntil}
	if got := CapabilityLabelReason(paused, false, now, now, now); got != "withdrawn" {
		t.Fatal("paused not withdrawn:", got)
	}
	// Stale telemetry: unknown.
	if got := CapabilityLabelReason(host, true, now, now, now); got != "host telemetry stale or missing" {
		t.Fatal("stale host not unknown:", got)
	}
	// Eligible without a listener: unknown.
	eligible := host
	eligible.Worker = &WorkerStatus{State: "eligible"}
	if got := CapabilityLabelReason(eligible, false, now, now, now); got != "listener not started" {
		t.Fatal("eligible not unknown:", got)
	}
}

func TestSingleUseRunners(t *testing.T) {
	label := func(name, kind string) string { return `{"name":"` + name + `","type":"` + kind + `"}` }
	runner := func(id, name string, labels ...string) string {
		return `{"id":` + id + `,"name":"` + name + `","os":"Linux","status":"online","labels":[` + strings.Join(labels, ",") + `]}`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"total_count":4,"runners":[` + strings.Join([]string{
			runner("1", "jit", label("self-hosted", "read-only"), label("X64", "read-only"), label("linux-build", "read-only")),
			runner("2", "static", label("self-hosted", "read-only"), label("linux-build", "custom")),
			runner("3", "defaults", label("self-hosted", "read-only"), label("Linux", "read-only")),
			runner("4", "untyped", `{"name":"linux-build"}`)}, ",") + `]}`))
	}))
	defer server.Close()
	g := NewGitHub(func() string { return "" })
	g.Base = server.URL
	polled, err := g.Runners(context.Background(), "orgs/example")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range Drift(DriftInput{Polled: polled, Declared: []DeclaredRunner{{Scope: "orgs/example", Name: "gone", Host: "h", Labels: []string{"x"}}}, Fresh: map[string]bool{"orgs/example": true}}) {
		got[f.Runner] = f.Kind
	}
	for name, kind := range map[string]string{"jit": "ephemeral", "static": "undeclared", "defaults": "undeclared", "untyped": "undeclared", "gone": "missing"} {
		if got[name] != kind {
			t.Errorf("%s: got %q want %q", name, got[name], kind)
		}
	}
}
