package console

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func driftConfig() Config {
	return Config{
		AllowedHosts: []string{"localhost"},
		Scopes:       []string{"orgs/example"},
		Runners: []fleet.DeclaredRunner{
			{Scope: "orgs/example", Name: "mac-1", Host: "host-a", Labels: []string{"apple-build", "ios"}},
			{Scope: "orgs/example", Name: "mac-4", Host: "host-d", Labels: []string{"apple-build"}},
		},
	}
}

func driftState(t *testing.T) *fleet.State {
	t.Helper()
	s := fleet.New()
	s.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "apple-build"}},
	}, nil, nil)
	return s
}

func ingestHost(t *testing.T, s *fleet.State, id string, worker *fleet.WorkerStatus, ac bool) {
	t.Helper()
	acValue := ac
	report := fleet.Report{Schema: 1, ID: id, Name: "Host", OS: "darwin", Arch: "arm64", Cores: 8,
		Runners: []fleet.RunnerRef{{Scope: "orgs/example", ID: 1}}, Worker: worker, Power: &fleet.Power{AC: &acValue}}
	if err := s.Ingest(report); err != nil {
		t.Fatal(err)
	}
}

func driftFindings(t *testing.T, report map[string]any) []fleet.DriftFinding {
	t.Helper()
	findings, ok := report["findings"].([]fleet.DriftFinding)
	if !ok {
		t.Fatal("findings missing:", report)
	}
	return findings
}

func TestDriftEndpoint(t *testing.T) {
	handler := Handler(driftState(t), driftConfig())
	req := httptest.NewRequest("GET", "/api/drift", nil)
	req.Host = "localhost"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var body struct {
		Scopes     map[string]string    `json:"scopes"`
		Drift      bool                 `json:"drift"`
		DriftCount int                  `json:"drift_count"`
		Unknown    int                  `json:"unknown_count"`
		Complete   bool                 `json:"complete"`
		Findings   []fleet.DriftFinding `json:"findings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Scopes["orgs/example"] != "checked" {
		t.Fatal("fresh scope not checked:", body.Scopes)
	}
	kinds := map[string]int{}
	for _, f := range body.Findings {
		kinds[f.Kind]++
	}
	if kinds["missing"] != 1 || kinds["labels"] != 1 || !body.Drift || body.DriftCount != 2 {
		t.Fatal("unexpected findings:", body.Findings, body.Drift, body.DriftCount)
	}
	if body.Unknown != 0 || !body.Complete {
		t.Fatal("clean report not complete:", body)
	}
	// Host access check applies like every other endpoint.
	req.Host = "evil.example"
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatal("host check bypassed:", w.Code)
	}
}

func TestDriftMakesNoGitHubRequests(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(500)
	}))
	defer server.Close()
	github := fleet.NewGitHub(func() string { return "" })
	github.Base = server.URL
	handler := Handler(driftState(t), driftConfig(), github)
	req := httptest.NewRequest("GET", "/api/drift", nil)
	req.Host = "localhost"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 200 || calls != 0 {
		t.Fatal("drift request touched GitHub:", w.Code, calls)
	}
}

func TestDriftUnknownScope(t *testing.T) {
	s := fleet.New()
	s.Update("orgs/example", nil, nil, errors.New("poll failed"))
	handler := Handler(s, driftConfig())
	req := httptest.NewRequest("GET", "/api/drift", nil)
	req.Host = "localhost"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	var body struct {
		Scopes   map[string]string    `json:"scopes"`
		Drift    bool                 `json:"drift"`
		Unknown  int                  `json:"unknown_count"`
		Complete bool                 `json:"complete"`
		Findings []fleet.DriftFinding `json:"findings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Scopes["orgs/example"] != "unknown" || len(body.Findings) != 0 {
		t.Fatal("errored scope not reported unknown:", body)
	}
	if body.Unknown != 1 || body.Complete || body.Drift {
		t.Fatal("errored scope not counted unknown:", body)
	}
}

func TestDriftReportUnknownRunnerScopes(t *testing.T) {
	config := driftConfig()
	// Never-polled scope: unknown, no findings, no drift, not complete.
	s := fleet.New()
	report := DriftReport(s, config)
	if report["scopes"].(map[string]string)["orgs/example"] != "unknown" || report["drift"] != false || report["drift_count"] != 0 {
		t.Fatal("never-polled scope not unknown:", report)
	}
	if report["unknown_count"] != 1 || report["complete"] != false {
		t.Fatal("never-polled scope not counted unknown:", report)
	}
	if findings := driftFindings(t, report); len(findings) != 0 {
		t.Fatal("never-polled scope produced findings:", findings)
	}
	// Runner source aged past the freshness window: same result.
	now := time.Now()
	s2 := fleet.New()
	s2.SetClock(func() time.Time { return now })
	s2.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "apple-build"}},
	}, nil, nil)
	now = now.Add(91 * time.Second)
	report = DriftReport(s2, config)
	if report["scopes"].(map[string]string)["orgs/example"] != "unknown" || report["drift"] != false || report["drift_count"] != 0 {
		t.Fatal("aged scope not unknown:", report)
	}
	if report["unknown_count"] != 1 || report["complete"] != false {
		t.Fatal("aged scope not counted unknown:", report)
	}
	if findings := driftFindings(t, report); len(findings) != 0 {
		t.Fatal("aged scope produced findings:", findings)
	}
}

func TestDriftFreshWindowFollowsPollSeconds(t *testing.T) {
	config := driftConfig()
	config.PollSeconds = 120
	now := time.Now()
	s := fleet.New()
	s.SetClock(func() time.Time { return now })
	s.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "apple-build"}},
	}, nil, nil)
	// 100 s old is within 3 x poll_seconds (360 s), so the scope is checked.
	now = now.Add(100 * time.Second)
	report := DriftReport(s, config)
	if report["scopes"].(map[string]string)["orgs/example"] != "checked" {
		t.Fatal("slow poll interval left scope unknown:", report)
	}
}

func TestDriftWithdrawnAndGroup(t *testing.T) {
	s := fleet.New()
	s.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "ios"}},
	}, nil, nil)
	config := driftConfig()
	config.Runners = []fleet.DeclaredRunner{
		{Scope: "orgs/example", Name: "mac-1", Host: "host-a", Labels: []string{"apple-build", "ios"}, RunnerGroup: "build"},
	}
	config.MacWorkers = []WorkerBinding{{ID: "w1", Organization: "example", RunnerID: 1, TokenHash: strings.Repeat("0", 64)}}
	// Fresh membership snapshot: the runner is in another group, which is
	// drift even though the declared group is absent from the listing.
	s.UpdateGroups("orgs/example", fleet.GroupSnapshot{
		Names:   map[int64]string{8: "other"},
		Members: map[int64]string{1: "other"},
	}, nil)
	report := DriftReport(s, config)
	findings := driftFindings(t, report)
	kinds := map[string]int{}
	for _, f := range findings {
		kinds[f.Kind]++
	}
	// No host telemetry: the missing capability label is withdrawn_unknown.
	if kinds["group"] != 1 || kinds["withdrawn_unknown"] != 1 || kinds["labels"] != 0 {
		t.Fatal("unexpected findings:", findings)
	}
	if report["drift"] != true || report["drift_count"] != 1 || report["unknown_count"] != 1 || report["complete"] != false {
		t.Fatal("informational findings miscounted:", report)
	}
	// No group snapshot: group_unknown, still not drift.
	s2 := fleet.New()
	s2.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "ios"}},
	}, nil, nil)
	report = DriftReport(s2, config)
	findings = driftFindings(t, report)
	kinds = map[string]int{}
	for _, f := range findings {
		kinds[f.Kind]++
	}
	if kinds["group_unknown"] != 1 || report["drift"] != false {
		t.Fatal("missing group snapshot not reported unknown:", report)
	}
}

func TestDriftCapabilityCases(t *testing.T) {
	config := driftConfig()
	config.Runners = []fleet.DeclaredRunner{
		{Scope: "orgs/example", Name: "mac-1", Host: "host-a", Labels: []string{"apple-build"}},
	}
	config.MacWorkers = []WorkerBinding{{ID: "w1", Organization: "example", RunnerID: 1, TokenHash: strings.Repeat("0", 64)}}
	polled := []fleet.Runner{{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted"}}}

	// No telemetry at all: withdrawn_unknown with a reason.
	s := fleet.New()
	s.Update("orgs/example", polled, nil, nil)
	report := DriftReport(s, config)
	findings := driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "withdrawn_unknown" || findings[0].Reason == "" {
		t.Fatal("no telemetry not reported unknown:", findings)
	}
	if report["drift"] != false || report["complete"] != false {
		t.Fatal("withdrawn_unknown miscounted:", report)
	}

	now := time.Now()
	past := now.Add(-10 * time.Second)

	// Fresh telemetry on battery: withdrawn.
	s2 := fleet.New()
	s2.SetClock(func() time.Time { return past })
	ingestHost(t, s2, "host-1", nil, false)
	s2.SetClock(func() time.Time { return now })
	s2.Update("orgs/example", polled, nil, nil)
	report = DriftReport(s2, config)
	findings = driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "withdrawn" || findings[0].Labels[0] != "apple-build" {
		t.Fatal("battery not withdrawn:", findings)
	}
	if report["drift"] != false || report["complete"] != true {
		t.Fatal("withdrawn miscounted:", report)
	}

	// Fresh telemetry, online since before the last poll, with a later
	// online report at least the margin after the poll: labels drift.
	s3 := fleet.New()
	early := now.Add(-30 * time.Second)
	poll := now.Add(-10 * time.Second)
	s3.SetClock(func() time.Time { return early })
	ingestHost(t, s3, "host-1", &fleet.WorkerStatus{State: "online", Eligible: true}, true)
	s3.SetClock(func() time.Time { return poll })
	s3.Update("orgs/example", polled, nil, nil)
	s3.SetClock(func() time.Time { return now })
	ingestHost(t, s3, "host-1", &fleet.WorkerStatus{State: "online", Eligible: true}, true)
	report = DriftReport(s3, config)
	findings = driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "labels" || findings[0].Labels[0] != "apple-build" {
		t.Fatal("eligible online worker not drift:", findings)
	}
	if report["drift"] != true || report["complete"] != true {
		t.Fatal("drift miscounted:", report)
	}

	// Online only after the last poll: the poll cannot prove drift.
	s4 := fleet.New()
	s4.SetClock(func() time.Time { return past })
	s4.Update("orgs/example", polled, nil, nil)
	s4.SetClock(func() time.Time { return now })
	ingestHost(t, s4, "host-1", &fleet.WorkerStatus{State: "online", Eligible: true}, true)
	report = DriftReport(s4, config)
	findings = driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "withdrawn_unknown" || findings[0].Reason != "poll older than online transition" {
		t.Fatal("late transition not unknown:", findings)
	}

	// Stale telemetry: unknown.
	s5 := fleet.New()
	s5.SetClock(func() time.Time { return past })
	ingestHost(t, s5, "host-1", &fleet.WorkerStatus{State: "online", Eligible: true}, true)
	s5.SetClock(func() time.Time { return now })
	s5.Update("orgs/example", polled, nil, nil)
	now = now.Add(46 * time.Second)
	report = DriftReport(s5, config)
	findings = driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "withdrawn_unknown" {
		t.Fatal("stale telemetry not unknown:", findings)
	}
}

func TestDriftWindowsWithdrawn(t *testing.T) {
	s := fleet.New()
	now := time.Now()
	past := now.Add(-10 * time.Second)
	s.SetClock(func() time.Time { return past })
	ac := false
	s.Ingest(fleet.Report{Schema: 1, ID: "host-w", Name: "Win", OS: "windows", Arch: "x64", Cores: 8,
		Runners: []fleet.RunnerRef{{Scope: "orgs/example", ID: 2}}, Power: &fleet.Power{AC: &ac}})
	s.SetClock(func() time.Time { return now })
	s.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 2, Name: "win-1", Labels: []string{"self-hosted", "windows"}},
	}, nil, nil)
	config := driftConfig()
	config.Runners = []fleet.DeclaredRunner{
		{Scope: "orgs/example", Name: "win-1", Host: "host-w", Labels: []string{"windows-build"}},
	}
	config.WindowsWorkers = []WorkerBinding{{ID: "w2", Organization: "example", RunnerID: 2, TokenHash: strings.Repeat("0", 64)}}
	report := DriftReport(s, config)
	findings := driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "withdrawn" || findings[0].Labels[0] != "windows-build" {
		t.Fatal("windows withdrawal not reported:", findings)
	}
	if report["drift"] != false {
		t.Fatal("withdrawn counted as drift:", report)
	}
}

func TestDriftEphemeral(t *testing.T) {
	config := driftConfig()
	config.Runners = []fleet.DeclaredRunner{
		{Scope: "orgs/example", Name: "mac-1", Host: "host-a", Labels: []string{"apple-build"}},
	}
	// An undeclared runner with no labels at all is ephemeral: it is listed
	// but affects neither counter nor completeness.
	s := fleet.New()
	s.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "apple-build"}},
		{Scope: "orgs/example", ID: 2, Name: "tmp", Labels: nil},
	}, nil, nil)
	report := DriftReport(s, config)
	findings := driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "ephemeral" || findings[0].Runner != "tmp" {
		t.Fatal("ephemeral runner not reported:", findings)
	}
	if report["drift"] != false || report["drift_count"] != 0 || report["unknown_count"] != 0 || report["complete"] != true {
		t.Fatal("ephemeral counted:", report)
	}
	// An undeclared runner with only a default label stays undeclared drift.
	s2 := fleet.New()
	s2.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "apple-build"}},
		{Scope: "orgs/example", ID: 2, Name: "tmp", Labels: []string{"self-hosted"}},
	}, nil, nil)
	report = DriftReport(s2, config)
	findings = driftFindings(t, report)
	if len(findings) != 1 || findings[0].Kind != "undeclared" {
		t.Fatal("default-only runner not undeclared:", findings)
	}
	if report["drift"] != true || report["drift_count"] != 1 || report["complete"] != true {
		t.Fatal("undeclared drift miscounted:", report)
	}
}

func TestGroupScopes(t *testing.T) {
	config := Config{Scopes: []string{"orgs/example", "repos/example/app"}, Runners: []fleet.DeclaredRunner{
		{Scope: "orgs/example", Name: "a", Host: "h", RunnerGroup: "build", Labels: []string{"x"}},
		{Scope: "orgs/example", Name: "c", Host: "h", Labels: []string{"x"}},
		{Scope: "repos/example/app", Name: "b", Host: "h", Labels: []string{"x"}},
	}}
	got := config.GroupScopes()
	if len(got) != 1 || got["example"] != "orgs/example" {
		t.Fatal("group scopes wrong:", got)
	}
}

func TestMCPDriftMatchesEndpoint(t *testing.T) {
	state := driftState(t)
	config := driftConfig()
	handler := Handler(state, config)
	req := httptest.NewRequest("GET", "/api/drift", nil)
	req.Host = "localhost"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	var endpoint map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &endpoint); err != nil {
		t.Fatal(err)
	}
	if len(endpoint["findings"].([]any)) == 0 {
		t.Fatal("endpoint produced no findings")
	}
	mcpConfig := config
	mcpConfig.AllowedHosts = []string{"127.0.0.1"}
	server := httptest.NewServer(Handler(state, mcpConfig))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "integration-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_runner_drift", Arguments: map[string]any{}})
	if err != nil || result.IsError {
		t.Fatal(result, err)
	}
	var mcpBody map[string]any
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &mcpBody); err != nil {
		t.Fatal(err)
	}
	delete(endpoint, "time")
	delete(mcpBody, "time")
	if !reflect.DeepEqual(endpoint, mcpBody) {
		t.Fatal("MCP and endpoint differ:", endpoint, mcpBody)
	}
}

func TestConfigRejectsInvalidRunners(t *testing.T) {
	base := func() Config {
		c := driftConfig()
		c.Listen = "127.0.0.1:0"
		c.PollSeconds = 30
		return c
	}
	config := base()
	config.Runners[0].Labels = []string{"self-hosted"}
	if err := config.Validate(); err == nil {
		t.Fatal("default label accepted")
	}
	config = base()
	config.Runners[0].Scope = "orgs/Example"
	if err := config.Validate(); err == nil {
		t.Fatal("scope case mismatch accepted")
	}
	config = base()
	config.Runners[0].RunnerGroup = "build team"
	config.Runners[0].Service = "x.service"
	if err := config.Validate(); err != nil {
		t.Fatal("spaced group or dotted service rejected:", err)
	}
	config = base()
	config.Runners = nil
	if err := config.Validate(); err != nil {
		t.Fatal("empty inventory rejected:", err)
	}
}
