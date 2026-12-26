package hostagent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func statusAgent(t *testing.T, status string) (*Agent, *fakeDocker, string) {
	t.Helper()
	dir := t.TempDir()
	c := testConfig(t, "http://example.test")
	if status != "" {
		c.StatusFile = filepath.Join(dir, status)
	}
	f := &fakeDocker{boxes: map[string]box{}}
	return newAgent(c, f, func() time.Time { return clock }), f, c.StatusFile
}

func readStatus(t *testing.T, path string) statusFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out statusFile
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStatusContent(t *testing.T) {
	a, f, path := statusAgent(t, "status.json")
	f.set("box-1", box{status: "running", label: "9"})
	_, slots := a.observe(context.Background())
	a.updateStatus(slots)
	out := readStatus(t, path)
	if out.Time != 1_000_000 || out.Accepting == nil || !*out.Accepting {
		t.Fatalf("%+v", out)
	}
	if len(out.Slots) != 1 || out.Slots[0].Name != "one" || out.Slots[0].State != "busy" || out.Slots[0].Since != 1_000_000 {
		t.Fatalf("%+v", out.Slots)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", info.Mode())
	}
	if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temp file left behind")
	}
}

func TestStatusGate(t *testing.T) {
	a, f, path := statusAgent(t, "status.json")
	a.config.GateFile = filepath.Join(t.TempDir(), "gate.json")
	writeGate(t, a.config.GateFile, `{"time":1000000,"drain":false,"slots":{"one":{"state":"busy","since":999999.5},"extra":{"state":"busy","since":1.5},"idle":{"state":"free"}}}`)
	f.set("box-1", box{status: "running", label: "9"})
	_, slots := a.observe(context.Background())
	a.updateStatus(slots)
	out := readStatus(t, path)
	if out.Accepting == nil || !*out.Accepting {
		t.Fatalf("%+v", out)
	}
	var extra *statusSlot
	for i := range out.Slots {
		if out.Slots[i].Name == "extra" {
			extra = &out.Slots[i]
		}
	}
	if extra == nil || extra.State != "busy" || extra.Since != 1.5 {
		t.Fatalf("gate slot %+v", out.Slots)
	}
	// The agent's own slot keeps its own since, not the gate's.
	var own statusSlot
	for _, s := range out.Slots {
		if s.Name == "one" {
			own = s
		}
	}
	if own.State != "busy" || own.Since != 1_000_000 {
		t.Fatalf("own slot %+v", own)
	}

	// Unreadable gate: accepting is left out and no gate slots are added.
	writeGate(t, a.config.GateFile, "not json")
	_, slots = a.observe(context.Background())
	a.updateStatus(slots)
	out = readStatus(t, path)
	if out.Accepting != nil {
		t.Fatalf("accepting present: %+v", out)
	}
	for _, s := range out.Slots {
		if s.Name == "extra" {
			t.Fatalf("gate slot kept: %+v", out.Slots)
		}
	}
}

func TestStatusSinceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	prev := `{"time":1000000,"slots":[{"name":"one","state":"busy","since":999900}]}`
	if err := os.WriteFile(path, []byte(prev), 0o644); err != nil {
		t.Fatal(err)
	}
	c := testConfig(t, "http://example.test")
	c.StatusFile = path
	f := &fakeDocker{boxes: map[string]box{}}
	later := clock.Add(2 * time.Minute)
	a := newAgent(c, f, func() time.Time { return later })
	f.set("box-1", box{status: "running", label: "9"})
	_, slots := a.observe(context.Background())
	a.updateStatus(slots)
	if out := readStatus(t, path); out.Slots[0].Since != 999900 {
		t.Fatalf("since not kept: %+v", out.Slots)
	}
	// A different state starts a new since.
	f.set("box-1", box{status: statusMissing})
	_, slots = a.observe(context.Background())
	a.updateStatus(slots)
	if out := readStatus(t, path); out.Slots[0].Since != float64(later.Unix()) {
		t.Fatalf("since not reset: %+v", out.Slots)
	}
	// An old or invalid previous file is ignored.
	os.WriteFile(path, []byte(prev), 0o644)
	a = newAgent(c, f, func() time.Time { return clock.Add(time.Hour) })
	f.set("box-1", box{status: "running", label: "9"})
	_, slots = a.observe(context.Background())
	a.updateStatus(slots)
	if out := readStatus(t, path); out.Slots[0].Since != float64(clock.Add(time.Hour).Unix()) {
		t.Fatalf("old file used: %+v", out.Slots)
	}
}

func TestStatusWhileUnreachable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.Close() // unreachable
	a, _, path := statusAgent(t, "status.json")
	a.config.Server = server.URL
	a.tick = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no status file while the server is unreachable")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStatusWriteErrorHarmless(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := testConfig(t, "http://example.test")
	c.StatusFile = filepath.Join(blocker, "status.json") // a file as directory
	f := &fakeDocker{boxes: map[string]box{}}
	a := newAgent(c, f, func() time.Time { return clock })
	for i := 0; i < 2; i++ {
		_, slots := a.observe(context.Background())
		a.updateStatus(slots)
	}
	if !a.statusLogged {
		t.Fatal("error not recorded as logged")
	}
}

// A gate of another kind may put anything into slots; its drain still counts.
func TestStatusOtherGate(t *testing.T) {
	a, _, path := statusAgent(t, "status.json")
	a.config.GateFile = filepath.Join(t.TempDir(), "gate.json")
	for _, slots := range []string{`["one"]`, `{"one":5}`, `null`} {
		writeGate(t, a.config.GateFile, `{"time":1000000,"drain":false,"slots":`+slots+`}`)
		ready, reports := a.observe(t.Context())
		a.updateStatus(reports)
		if out := readStatus(t, path); !ready || out.Accepting == nil || !*out.Accepting || len(out.Slots) != 1 {
			t.Fatal(slots, ready, out)
		}
	}
}

func TestStatusKeepsSinceOverUnknown(t *testing.T) {
	a, f, path := statusAgent(t, "status.json")
	now := clock
	a.now = func() time.Time { return now }
	for i, b := range []box{{status: "running", label: "9"}, {inspectErr: errors.New("timeout")}, {status: "running", label: "9"}} {
		f.set("box-1", b)
		_, slots := a.observe(t.Context())
		a.updateStatus(slots)
		want := []string{"busy", "unknown", "busy"}[i]
		if out := readStatus(t, path); out.Slots[0].State != want || want == "busy" && out.Slots[0].Since != float64(clock.Unix()) {
			t.Fatal(i, out)
		}
		now = now.Add(time.Minute)
	}
}
