//go:build unix

package dispatch_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/dispatch"
	"github.com/akayami/runner-orchard/internal/hostagent"
)

// A docker that keeps each container as a "status|dispatch" file.
const dockerScript = `#!/bin/sh
d=$FAKE_DIR
for last; do :; done
put() { echo "$2" >"$d/$1.tmp" && mv "$d/$1.tmp" "$d/$1"; }
case "$1" in
inspect)
  cat "$d/$last" 2>/dev/null || { echo "Error: No such container: $last" >&2; exit 1; } ;;
top)
  echo "PID COMMAND"; echo "1 docker-init"
  [ -f "$d/$2.worker" ] && echo "9 Runner.Worker"
  exit 0 ;;
compose)
  put "box-$last" "created|$ORCHARD_DISPATCH" ;;
start)
  for a in "$@"; do case "$a" in --attach|--interactive|-a|-i) ;; -*) exit 125 ;; esac; done
  IFS= read -r line
  echo "$line" >>"$d/$last.stdin"
  IFS='|' read -r _ id <"$d/$last"
  put "$last" "running|$id"
  exec sleep 20 ;;
stop)
  IFS='|' read -r _ id <"$d/$2"
  put "$2" "exited|$id" ;;
esac
`

// eventually polls until ok holds, with a deadline.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

func TestEndToEnd(t *testing.T) {
	r := dispatch.NewRig(t)
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path+".new", []byte(content), 0o700); err != nil {
			t.Error(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Error(err)
		}
	}
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.TrimSpace(string(data))
	}
	write("docker", dockerScript)
	write("token", dispatch.AgentToken+"\n")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)

	// The host's gate, rewritten like the real one.
	var drain atomic.Bool
	gate := func() {
		write("gate.json", fmt.Sprintf(`{"time":%d,"drain":%t}`, time.Now().Unix(), drain.Load()))
	}
	gate()
	stopGate, gateStopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gateStopped)
		for {
			select {
			case <-stopGate:
				return
			case <-time.After(200 * time.Millisecond):
				gate()
			}
		}
	}()
	t.Cleanup(func() { close(stopGate); <-gateStopped })

	// Requests alternate between the two dispatchers.
	var targets []*url.URL
	for _, raw := range r.URLs() {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, u)
	}
	var next atomic.Uint64
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite:      func(p *httputil.ProxyRequest) { p.SetURL(targets[next.Add(1)%2]) },
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	})
	t.Cleanup(proxy.Close)

	config := hostagent.Config{Server: proxy.URL, AllowHTTP: true, Host: "fast", TokenFile: filepath.Join(dir, "token"),
		GateFile: filepath.Join(dir, "gate.json"), ComposeFile: []string{"compose.yaml"},
		Slots: []hostagent.Slot{{Name: "one", Service: "one", Container: "box-one"}, {Name: "two", Service: "two", Container: "box-two"}}}
	startAgent := func() (stop func()) {
		agent, err := hostagent.New(config)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- agent.Run(ctx) }()
		stopped := false
		stop = func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		t.Cleanup(stop)
		return stop
	}
	host := func() dispatch.HostStatus {
		hosts, err := r.Hosts()
		if err != nil {
			t.Fatal(err)
		}
		if len(hosts) == 0 {
			return dispatch.HostStatus{}
		}
		return hosts[0]
	}
	has := func(state string) func() bool {
		return func() bool {
			r.Poll()
			return strings.Contains(r.States(), state)
		}
	}
	// job queues one job and waits until its runner got the configuration.
	starts := 0
	job := func(id int64, slot string) {
		t.Helper()
		r.Queue(id)
		starts++
		eventually(t, fmt.Sprintf("job %d to start", id), func() bool {
			r.Poll()
			lines := strings.Split(read("box-"+slot+".stdin"), "\n")
			return strings.HasPrefix(read("box-"+slot), "running|") && strings.HasPrefix(lines[len(lines)-1], "jit-secret-fast-"+slot+"-")
		})
		write("box-"+slot+".worker", "")
		eventually(t, "the job to run", has(fmt.Sprintf("%d:fast/%s:running", id, slot)))
	}
	finish := func(id int64, slot string) {
		t.Helper()
		r.Queue()
		_, label, _ := strings.Cut(read("box-"+slot), "|")
		if err := os.Remove(filepath.Join(dir, "box-"+slot+".worker")); err != nil {
			t.Fatal(err)
		}
		write("box-"+slot, "exited|"+label)
		eventually(t, "the job to finish", has(fmt.Sprintf("%d:fast/%s:done", id, slot)))
	}

	stop := startAgent()
	eventually(t, "the agent", func() bool { return host().Ready })
	job(1, "one")
	finish(1, "one")
	job(2, "one") // the slot is used again
	if n := len(strings.Split(read("box-one.stdin"), "\n")); n != 2 {
		t.Fatal("configurations delivered:", n)
	}

	// An agent restart keeps the running dispatch.
	stop()
	running := read("box-one")
	seen := host().Seen
	startAgent()
	eventually(t, "the new agent", func() bool { return host().Seen.After(seen) })
	r.Poll()
	r.Reconcile()
	if read("box-one") != running || !strings.Contains(r.States(), "2:fast/one:running") {
		t.Fatal(running, read("box-one"), r.States())
	}

	// Closing the gate ends waiting work; the running container stays.
	drain.Store(true)
	gate()
	r.Queue(3)
	r.Poll() // may still reserve on this host, before the agent has noticed
	eventually(t, "the gate to close", func() bool { return !host().Ready })
	eventually(t, "job 3 to leave this host", func() bool {
		r.Poll()
		states := r.States()
		return !strings.Contains(states, "3:fast/one:reserved") && !strings.Contains(states, "3:fast/one:claimed") &&
			!strings.Contains(states, "3:fast/two:reserved") && !strings.Contains(states, "3:fast/two:claimed")
	})
	if read("box-two.stdin") != "" || read("box-one") != running || !strings.Contains(r.States(), "2:fast/one:running") {
		t.Fatal(read("box-two"), read("box-one"), r.States())
	}
	finish(2, "one")
}
