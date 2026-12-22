package console

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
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
		Findings []fleet.DriftFinding `json:"findings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Scopes["orgs/example"] != "unknown" || len(body.Findings) != 0 {
		t.Fatal("errored scope not reported unknown:", body)
	}
}

func TestDriftWithdrawnAndGroup(t *testing.T) {
	s := fleet.New()
	s.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "ios"}, RunnerGroupID: 8},
	}, nil, nil)
	config := driftConfig()
	config.Runners = []fleet.DeclaredRunner{
		{Scope: "orgs/example", Name: "mac-1", Host: "host-a", Labels: []string{"apple-build", "ios"}, RunnerGroup: "build"},
	}
	config.MacWorkers = []WorkerBinding{{ID: "w1", Organization: "example", RunnerID: 1, TokenHash: "0000000000000000000000000000000000000000000000000000000000000000"}}
	// Fresh group snapshot: the withdrawn label is informational and the
	// group mismatch is drift.
	s.UpdateGroups("orgs/example", map[int64]string{7: "build", 8: "other"}, nil)
	report := DriftReport(s, config)
	findings := report["findings"].([]fleet.DriftFinding)
	kinds := map[string]int{}
	for _, f := range findings {
		kinds[f.Kind]++
		if f.Kind == "withdrawn" && (len(f.Labels) != 1 || f.Labels[0] != "apple-build") {
			t.Fatal("withdrawn finding detail wrong:", findings)
		}
	}
	if kinds["labels"] != 0 || kinds["withdrawn"] != 1 || kinds["group"] != 1 {
		t.Fatal("unexpected findings:", findings)
	}
	if report["drift"] != true || report["drift_count"] != 1 {
		t.Fatal("withdrawn finding counted as drift:", report)
	}
	// No group snapshot: group_unknown, still not drift.
	s2 := fleet.New()
	s2.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 1, Name: "mac-1", Labels: []string{"self-hosted", "ios"}, RunnerGroupID: 8},
	}, nil, nil)
	report = DriftReport(s2, config)
	findings = report["findings"].([]fleet.DriftFinding)
	kinds = map[string]int{}
	for _, f := range findings {
		kinds[f.Kind]++
	}
	if kinds["group_unknown"] != 1 || report["drift"] != false {
		t.Fatal("missing group snapshot not reported unknown:", report)
	}
}

func TestDriftWindowsWithdrawn(t *testing.T) {
	s := fleet.New()
	s.Update("orgs/example", []fleet.Runner{
		{Scope: "orgs/example", ID: 2, Name: "win-1", Labels: []string{"self-hosted", "windows"}},
	}, nil, nil)
	config := driftConfig()
	config.Runners = []fleet.DeclaredRunner{
		{Scope: "orgs/example", Name: "win-1", Host: "host-w", Labels: []string{"windows-build"}},
	}
	config.WindowsWorkers = []WorkerBinding{{ID: "w2", Organization: "example", RunnerID: 2, TokenHash: "0000000000000000000000000000000000000000000000000000000000000000"}}
	report := DriftReport(s, config)
	findings := report["findings"].([]fleet.DriftFinding)
	if len(findings) != 1 || findings[0].Kind != "withdrawn" || findings[0].Labels[0] != "windows-build" {
		t.Fatal("windows withdrawal not reported:", findings)
	}
	if report["drift"] != false {
		t.Fatal("withdrawn counted as drift:", report)
	}
}

func TestDriftReportUnknownRunnerScopes(t *testing.T) {
	config := driftConfig()
	// Never-polled scope: unknown, no findings, no drift.
	s := fleet.New()
	report := DriftReport(s, config)
	if report["scopes"].(map[string]string)["orgs/example"] != "unknown" || report["drift"] != false || report["drift_count"] != 0 {
		t.Fatal("never-polled scope not unknown:", report)
	}
	if findings := report["findings"].([]fleet.DriftFinding); len(findings) != 0 {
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
	if findings := report["findings"].([]fleet.DriftFinding); len(findings) != 0 {
		t.Fatal("aged scope produced findings:", findings)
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
