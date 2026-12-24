package hostagent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/dispatch"
)

type box struct {
	status, label      string
	commands           []string
	inspectErr, topErr error
}

type fakeDocker struct {
	mu                  sync.Mutex
	boxes               map[string]box
	createErr, startErr error
	calls               []string
}

func (f *fakeDocker) set(name string, b box) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boxes[name] = b
}
func (f *fakeDocker) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}
func (f *fakeDocker) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}
func (f *fakeDocker) get(name string) box {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.boxes[name]; ok {
		return b
	}
	return box{status: statusMissing}
}
func (f *fakeDocker) Inspect(_ context.Context, c string) (string, string, error) {
	b := f.get(c)
	return b.status, b.label, b.inspectErr
}
func (f *fakeDocker) Top(_ context.Context, c string) ([]string, error) {
	b := f.get(c)
	return b.commands, b.topErr
}
func (f *fakeDocker) Create(_ context.Context, service string, env []string) error {
	f.record("create " + service + " " + strings.Join(env, " "))
	return f.createErr
}
func (f *fakeDocker) Start(_ context.Context, c, line string) error {
	f.record("start " + c + " " + line)
	return f.startErr
}
func (f *fakeDocker) Stop(_ context.Context, c string) error {
	f.record("stop " + c)
	return nil
}

var clock = time.Unix(1_000_000, 0)

func testConfig(t *testing.T, server string) Config {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("synthetic-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return Config{Server: server, AllowHTTP: true, Host: "host-a", TokenFile: token, ComposeFile: []string{"compose.yaml"},
		Slots: []Slot{{Name: "one", Service: "runner-1", Container: "box-1"}}}
}

func testAgent(t *testing.T, server string) (*Agent, *fakeDocker) {
	f := &fakeDocker{boxes: map[string]box{}}
	return newAgent(testConfig(t, server), f, func() time.Time { return clock }), f
}

func writeGate(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path+".tmp", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"plain http":   func(c *Config) { c.AllowHTTP = false },
		"userinfo":     func(c *Config) { c.Server = "https://a:b@example.test" },
		"no compose":   func(c *Config) { c.ComposeFile = nil },
		"flag as name": func(c *Config) { c.Slots[0].Container = "-x" },
		"duplicate":    func(c *Config) { c.Slots = append(c.Slots, c.Slots[0]) },
		"no slots":     func(c *Config) { c.Slots = nil },
	} {
		c := testConfig(t, "http://example.test")
		if err := c.validate(); err != nil {
			t.Fatal(err)
		}
		change(&c)
		if c.validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestReady(t *testing.T) {
	a, _ := testAgent(t, "http://example.test")
	if !a.ready() {
		t.Fatal("no gate file must be ready")
	}
	a.config.GateFile = filepath.Join(t.TempDir(), "gate.json")
	if a.ready() {
		t.Fatal("missing gate file must not be ready")
	}
	for content, want := range map[string]bool{
		`{"time":999999.5,"drain":false}`: true,
		`{"time":999990,"drain":false}`:   true,
		`{"time":999989,"drain":false}`:   false,
		`{"time":2000000,"drain":false}`:  false,
		`{"time":1000000,"drain":true}`:   false,
		`{"time":1000000}`:                false,
		`not json`:                        false,
	} {
		writeGate(t, a.config.GateFile, content)
		if a.ready() != want {
			t.Errorf("%s: ready=%v", content, !want)
		}
	}
}

func TestSlot(t *testing.T) {
	broken := errors.New("broken")
	for name, c := range map[string]struct {
		box  box
		want dispatch.SlotReport
	}{
		"missing":   {box{status: statusMissing}, dispatch.SlotReport{State: "free"}},
		"created":   {box{status: "created", label: "4"}, dispatch.SlotReport{State: "free"}},
		"exited":    {box{status: "exited", label: "4"}, dispatch.SlotReport{State: "free"}},
		"idle":      {box{status: "running", label: "4"}, dispatch.SlotReport{State: "busy", Dispatch: 4}},
		"working":   {box{status: "running", label: "4", commands: []string{"bash", workerName}}, dispatch.SlotReport{State: "busy", Dispatch: 4, Working: true}},
		"no top":    {box{status: "running", label: "4", topErr: broken}, dispatch.SlotReport{State: "unknown", Dispatch: 4}},
		"paused":    {box{status: "paused"}, dispatch.SlotReport{State: "unknown"}},
		"bad label": {box{status: "running", label: "x"}, dispatch.SlotReport{State: "unknown"}},
		"error":     {box{inspectErr: broken}, dispatch.SlotReport{State: "unknown"}},
	} {
		a, f := testAgent(t, "http://example.test")
		f.set("box-1", c.box)
		c.want.Name = "one"
		if got := a.slot(context.Background(), a.config.Slots[0]); got != c.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestStart(t *testing.T) {
	order := dispatch.StartOrder{Dispatch: 7, Slot: "one", RunnerName: "orchard-7", JITConfig: "synthetic-jit"}
	for name, c := range map[string]struct {
		change   func(*Agent, *fakeDocker, *dispatch.StartOrder)
		rejected bool
		calls    int
	}{
		"ok": {func(*Agent, *fakeDocker, *dispatch.StartOrder) {}, false, 2},
		"occupied": {func(_ *Agent, f *fakeDocker, _ *dispatch.StartOrder) {
			f.set("box-1", box{status: "running", label: "3"})
		}, true, 0},
		"same": {func(_ *Agent, f *fakeDocker, _ *dispatch.StartOrder) {
			f.set("box-1", box{status: "running", label: "7"})
		}, false, 0},
		"gate":        {func(a *Agent, _ *fakeDocker, _ *dispatch.StartOrder) { a.config.GateFile = "/nonexistent/gate" }, true, 0},
		"slot":        {func(_ *Agent, _ *fakeDocker, o *dispatch.StartOrder) { o.Slot = "two" }, true, 0},
		"newline":     {func(_ *Agent, _ *fakeDocker, o *dispatch.StartOrder) { o.JITConfig = "a\nb" }, true, 0},
		"create fail": {func(_ *Agent, f *fakeDocker, _ *dispatch.StartOrder) { f.createErr = errors.New("no") }, true, 1},
		"start fail":  {func(_ *Agent, f *fakeDocker, _ *dispatch.StartOrder) { f.startErr = errors.New("no") }, true, 2},
	} {
		a, f := testAgent(t, "http://example.test")
		o := order
		c.change(a, f, &o)
		a.apply(context.Background(), dispatch.PollResponse{Start: []dispatch.StartOrder{o}})
		if (len(a.rejected) == 1) != c.rejected || len(f.log()) != c.calls {
			t.Errorf("%s: rejected %v, calls %v", name, a.rejected, f.log())
		}
		if name == "ok" && !slices.Equal(f.log(), []string{"create runner-1 ORCHARD_DISPATCH=7 ORCHARD_RUNNER_NAME=orchard-7", "start box-1 synthetic-jit"}) {
			t.Errorf("calls %v", f.log())
		}
	}
}

func TestStop(t *testing.T) {
	for name, c := range map[string]struct {
		box  box
		stop bool
	}{
		"idle":    {box{status: "running", label: "7"}, true},
		"working": {box{status: "running", label: "7", commands: []string{workerName}}, false},
		"unknown": {box{status: "running", label: "7", topErr: errors.New("no")}, false},
		"other":   {box{status: "running", label: "8"}, false},
		"exited":  {box{status: "exited", label: "7"}, false},
	} {
		a, f := testAgent(t, "http://example.test")
		f.set("box-1", c.box)
		a.apply(context.Background(), dispatch.PollResponse{Stop: []int64{7}})
		if (len(f.log()) == 1) != c.stop {
			t.Errorf("%s: %v", name, f.log())
		}
	}
}

func TestBackoffAndRetryAfter(t *testing.T) {
	for n := 1; n < 100; n++ {
		if d := backoff(n); d < time.Second || d > maxBackoff {
			t.Fatalf("backoff(%d) = %s", n, d)
		}
	}
	for value, want := range map[string]time.Duration{
		"": 0, "7": 7 * time.Second, "-1": 0, "99999999999": maxRetryWait, "soon": 0,
		clock.Add(time.Minute).UTC().Format(http.TimeFormat): time.Minute,
	} {
		if got := retryAfter(value, clock); got != want {
			t.Errorf("%q: %s", value, got)
		}
	}
}

func TestPollFailures(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		},
		"status": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", strconv.Itoa(5))
			w.WriteHeader(http.StatusTooManyRequests)
		},
		"oversized": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("{" + strings.Repeat(" ", maxResponse) + "}"))
		},
		"garbage": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("synthetic-jit")) },
	} {
		server := httptest.NewServer(handler)
		a, _ := testAgent(t, server.URL)
		r := a.poll(context.Background(), dispatch.PollRequest{})
		server.Close()
		if r.err == nil || strings.Contains(r.err.Error(), "synthetic-jit") {
			t.Errorf("%s: %v", name, r.err)
		}
		if name == "status" && r.retryAfter != 5*time.Second {
			t.Errorf("retry after %s", r.retryAfter)
		}
	}
}

// The loop: an order is carried out, a failed start is reported once, a closing
// gate drops the open poll, and seq only grows.
func TestRun(t *testing.T) {
	polls := make(chan dispatch.PollRequest, 16)
	answers := make(chan dispatch.PollResponse, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p dispatch.PollRequest
		if r.URL.Path != "/api/dispatch/v1/poll" || r.Header.Get("Authorization") != "Bearer synthetic-token" || json.NewDecoder(r.Body).Decode(&p) != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		polls <- p
		select {
		case answer := <-answers:
			_ = json.NewEncoder(w).Encode(answer)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	a, f := testAgent(t, server.URL)
	a.tick = 10 * time.Millisecond
	a.config.GateFile = filepath.Join(t.TempDir(), "gate.json")
	writeGate(t, a.config.GateFile, `{"time":1000000,"drain":false}`)
	f.startErr = errors.New("no")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	next := func() dispatch.PollRequest {
		select {
		case p := <-polls:
			return p
		case <-time.After(5 * time.Second):
			t.Fatal("no poll")
			return dispatch.PollRequest{}
		}
	}
	first := next()
	if !first.Ready || first.Host != "host-a" || first.Seq <= clock.UnixNano() {
		t.Fatalf("first %+v", first)
	}
	answers <- dispatch.PollResponse{Start: []dispatch.StartOrder{{Dispatch: 7, Slot: "one", RunnerName: "orchard-7", JITConfig: "synthetic-jit"}}}
	second := next()
	if second.Seq != first.Seq+1 || !slices.Equal(second.Rejected, []int64{7}) {
		t.Fatalf("second %+v", second)
	}
	writeGate(t, a.config.GateFile, `{"time":1000000,"drain":true}`)
	third := next()
	if third.Ready || third.Seq != second.Seq+1 || !slices.Equal(third.Rejected, []int64{7}) {
		t.Fatalf("third %+v", third)
	}
	answers <- dispatch.PollResponse{}
	if fourth := next(); len(fourth.Rejected) != 0 {
		t.Fatalf("fourth %+v", fourth)
	}
	f.set("box-1", box{status: "running", label: "9"})
	if p := next(); p.Slots[0].State != "busy" || p.Slots[0].Dispatch != 9 {
		t.Fatalf("slot change %+v", p)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(f.log(), func(s string) bool { return strings.HasPrefix(s, "stop") }) {
		t.Fatal("exit must not stop containers")
	}
}
