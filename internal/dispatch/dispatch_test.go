package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
	"github.com/akayami/runner-orchard/internal/version"
)

var testDatabase string // "" when there is no local PostgreSQL

// TestMain runs a private PostgreSQL on a Unix socket from the local binaries.
func TestMain(m *testing.M) { os.Exit(withPostgres(m)) }

func withPostgres(m *testing.M) int {
	bin := ""
	if p, err := exec.LookPath("initdb"); err == nil {
		bin = filepath.Dir(p)
	} else if dirs, _ := filepath.Glob("/usr/lib/postgresql/*/bin"); len(dirs) > 0 {
		bin = dirs[len(dirs)-1]
	}
	if bin == "" {
		if os.Getenv("CI") != "" {
			fmt.Println("PostgreSQL is required in CI")
			return 1
		}
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "orchard-pg")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	run := func(name string, args ...string) error {
		out, err := exec.Command(filepath.Join(bin, name), args...).CombinedOutput()
		if err != nil {
			fmt.Printf("%s: %v\n%s", name, err, out)
		}
		return err
	}
	data := filepath.Join(dir, "data")
	if run("initdb", "-D", data, "-U", "test", "-A", "trust", "--no-sync") != nil {
		return 1
	}
	if run("pg_ctl", "-D", data, "-w", "-l", filepath.Join(dir, "log"), "-o", "-k "+dir+" -c listen_addresses='' -c fsync=off", "start") != nil {
		return 1
	}
	defer run("pg_ctl", "-D", data, "-m", "immediate", "stop")
	testDatabase = "host=" + dir + " user=test dbname=postgres"
	return m.Run()
}

// fakeGitHub is one organization: queued jobs, registered and busy runners.
type fakeGitHub struct {
	mu       sync.Mutex
	next     int64
	queue    []fleet.QueuedJob
	names    map[int64]string
	busy     map[int64]bool
	labels   map[string][]string
	queues   map[string]fleet.Queue // of single repositories, instead of queue
	queueErr error
	jitErr   error
	partial  bool
	running  []fleet.RunningJob
	results  map[int64]fleet.JobResult // by job id; missing means GitHub has no such job
	jobErr   error
	reads    int // calls of Job
	// GitHub's machines
	started    []map[string]string
	startErr   error
	spent      fleet.Usage
	usageReads int
	repos      []fleet.Repository
	reposErr   error
	// the watch
	runs          map[string][]fleet.Run // newest first
	runJobs       map[int64][]fleet.RunJob
	runsErr       error
	usageErr      error
	jobReads      int
	listReads     int
	badRun        int64
	workflowState string
	had           map[int64]fleet.RunningJob // by runner, for RunnerJob
	lookups       int
}

func newFake() *fakeGitHub {
	return &fakeGitHub{next: 100, names: map[int64]string{}, busy: map[int64]bool{}, labels: map[string][]string{}}
}
func (g *fakeGitHub) set(f func()) { g.mu.Lock(); defer g.mu.Unlock(); f() }
func (g *fakeGitHub) Queue(_ context.Context, repo string) (fleet.Queue, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if q, there := g.queues[repo]; there {
		return q, g.queueErr
	}
	q := fleet.Queue{Jobs: slices.Clone(g.queue), Running: slices.Clone(g.running), Complete: !g.partial}
	for id, busy := range g.busy {
		if busy {
			q.Busy = append(q.Busy, id)
		}
	}
	return q, nil
}
func (g *fakeGitHub) Groups(context.Context, string) ([]fleet.Group, error) {
	return []fleet.Group{{ID: 7, Name: "builds"}}, nil
}
func (g *fakeGitHub) JITConfig(_ context.Context, _ string, group int64, name string, labels []string) (int64, string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.jitErr != nil {
		return 0, "", g.jitErr
	}
	if group != 7 {
		return 0, "", fmt.Errorf("wrong group")
	}
	g.next++
	g.names[g.next], g.labels[name] = name, labels
	return g.next, "jit-secret-" + name, nil
}
func (g *fakeGitHub) FindRunner(_ context.Context, _, name string) (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, n := range g.names {
		if n == name {
			return id, nil
		}
	}
	return 0, nil
}
func (g *fakeGitHub) RunnerExists(_ context.Context, _ string, id int64) (bool, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.names[id] != "", g.busy[id], nil
}
func (g *fakeGitHub) DeleteRunner(_ context.Context, _ string, id int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy[id] {
		return fleet.ErrRunnerBusy
	}
	delete(g.names, id)
	return nil
}
func (g *fakeGitHub) Job(_ context.Context, _ string, id int64) (fleet.JobResult, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reads++
	job, ok := g.results[id]
	return job, ok, g.jobErr
}
func (g *fakeGitHub) RunnerJob(_ context.Context, _ string, _, runner int64) (fleet.RunningJob, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lookups++
	job, ok := g.had[runner]
	return job, ok, nil
}
func (g *fakeGitHub) Remaining() int { return 5000 }
func (g *fakeGitHub) StartWorkflow(_ context.Context, repo, workflow, ref string, inputs map[string]string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.startErr != nil {
		return g.startErr
	}
	if repo != "example/app" || workflow != "runner.yml" || ref != "main" {
		return fmt.Errorf("wrong workflow")
	}
	g.started = append(g.started, inputs)
	return nil
}
func (g *fakeGitHub) Repositories(context.Context, string) ([]fleet.Repository, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.repos), g.reposErr
}
func (g *fakeGitHub) ActionsUsage(context.Context, string, time.Time) (fleet.Usage, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.usageErr != nil {
		return fleet.Usage{}, g.usageErr
	}
	g.usageReads++
	return g.spent, nil
}

type fakeKube struct {
	mu     sync.Mutex
	jobs   map[int64]KubeJob
	tokens map[int64]string
}

func (k *fakeKube) Start(_ context.Context, id int64, name, token string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.jobs[id]; ok {
		return fmt.Errorf("started twice")
	}
	k.jobs[id], k.tokens[id] = KubeJob{Name: name}, token
	return nil
}
func (k *fakeKube) List(context.Context) (map[int64]KubeJob, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := map[int64]KubeJob{}
	for id, j := range k.jobs {
		out[id] = j
	}
	return out, nil
}
func (k *fakeKube) Delete(_ context.Context, name string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	for id, j := range k.jobs {
		if j.Name == name {
			delete(k.jobs, id)
		}
	}
	return nil
}

type rig struct {
	t      *testing.T
	github *fakeGitHub
	kube   *fakeKube
	pods   [2]*Dispatcher
	urls   [2]string
	seq    int64
}

const agentToken = "agent-token-for-tests"

func newRig(t *testing.T) *rig {
	t.Helper()
	if testDatabase == "" {
		t.Skip("no local PostgreSQL")
	}
	ctx := t.Context()
	schemaName := strings.ToLower(strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()))
	admin, err := Open(ctx, testDatabase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.pool.Exec(ctx, `DROP SCHEMA IF EXISTS "`+schemaName+`" CASCADE; CREATE SCHEMA "`+schemaName+`"`); err != nil {
		t.Fatal(err)
	}
	admin.Close()
	labels := []string{"self-hosted", "linux", "x64", "build"}
	slot := func(name string) Slot {
		return Slot{Name: name, Labels: labels, RunnerGroup: "builds", Repositories: []string{"example/app"}}
	}
	c := Config{Listen: ":0", AllowedHosts: []string{"127.0.0.1"}, Organization: "example", Repositories: []string{"example/app"},
		Kubernetes: &KubeConfig{Namespace: "runners", ClaimURL: "http://dispatch", Template: json.RawMessage(`{"spec":{"containers":[{"name":"runner"}]}}`)},
		Plan: Plan{Revision: 1, Hosts: []Host{
			{Name: "fast", Kind: KindAgent, TokenSHA256: Hash(agentToken), Slots: []Slot{slot("one"), slot("two")}},
			{Name: "cluster", Kind: KindKubernetes, Slots: []Slot{slot("pod")}}},
			Tiers: []Tier{{Name: "first", Hosts: []string{"fast"}}, {Name: "last", Hosts: []string{"cluster"}, OverflowDelaySeconds: 60}}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, github: newFake(), kube: &fakeKube{jobs: map[int64]KubeJob{}, tokens: map[int64]string{}}}
	for i := range r.pods {
		store, err := Open(ctx, testDatabase+" search_path="+schemaName)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(store.Close)
		if _, err := store.SavePlan(ctx, c.Plan); err != nil {
			t.Fatal(err)
		}
		r.pods[i] = New(c, store, r.github, r.kube)
		server := httptest.NewServer(r.pods[i].Handler())
		t.Cleanup(server.Close)
		r.urls[i] = server.URL
	}
	return r
}

func (r *rig) queue(ids ...int64) {
	r.github.set(func() {
		r.github.queue = nil
		for _, id := range ids {
			r.github.queue = append(r.github.queue, fleet.QueuedJob{ID: id, Name: fmt.Sprint("job ", id), Labels: []string{"build"}})
		}
	})
}

// poll runs both pods at the same time, as in production.
func (r *rig) poll() {
	r.t.Helper()
	var wg sync.WaitGroup
	for _, p := range r.pods {
		wg.Go(func() {
			if err := p.Poll(context.Background()); err != nil {
				r.t.Error(err)
			}
		})
	}
	wg.Wait()
}

func (r *rig) reconcile() {
	r.t.Helper()
	var wg sync.WaitGroup
	for _, p := range r.pods {
		wg.Go(func() {
			if err := p.Reconcile(context.Background()); err != nil {
				r.t.Error(err)
			}
		})
	}
	wg.Wait()
}

// later moves everything stored into the past.
func (r *rig) later(d string) {
	r.t.Helper()
	for _, sql := range []string{
		`UPDATE dispatches SET created = created - $1::interval, changed = changed - $1::interval, ended = ended - $1::interval, next_check = next_check - $1::interval, result_check = result_check - $1::interval`,
		`UPDATE jobs SET first_seen = first_seen - $1::interval`} {
		if _, err := r.pods[0].store.pool.Exec(context.Background(), sql, d); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *rig) post(pod int, path, token string, body any) (int, string) {
	r.t.Helper()
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", r.urls[pod]+path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var text bytes.Buffer
	_, _ = text.ReadFrom(resp.Body)
	return resp.StatusCode, text.String()
}

func (r *rig) report(pod int, ready bool, slots ...SlotReport) PollResponse {
	r.t.Helper()
	r.seq++
	code, body := r.post(pod, "/api/dispatch/v1/poll", agentToken, PollRequest{Host: "fast", Seq: r.seq, Ready: ready, Slots: slots})
	var out PollResponse
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil {
		r.t.Fatalf("poll: %d %s", code, body)
	}
	return out
}

func free(name string) SlotReport { return SlotReport{Name: name, State: "free"} }
func busy(name string, id int64, working bool) SlotReport {
	return SlotReport{Name: name, State: "busy", Dispatch: id, Working: working}
}

// online makes the host known without waiting for the long poll.
func (r *rig) online(slots ...SlotReport) {
	r.t.Helper()
	r.seq++
	if _, err := r.pods[0].store.Report(context.Background(), PollRequest{Host: "fast", Seq: r.seq, Ready: true, Slots: slots}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) states() string {
	r.t.Helper()
	list, err := r.pods[0].store.list(context.Background(), r.pods[0].store.pool, `ORDER BY id`)
	if err != nil {
		r.t.Fatal(err)
	}
	out := []string{}
	for _, x := range list {
		out = append(out, fmt.Sprintf("%d:%s/%s:%s", x.JobID, x.Host, x.Slot, x.State))
	}
	return strings.Join(out, " ")
}

func (r *rig) want(states string) {
	r.t.Helper()
	if got := r.states(); got != states {
		r.t.Fatalf("got  %s\nwant %s", got, states)
	}
}

func TestJobRunsOnceOnTheFirstTier(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	for range 3 {
		r.poll()
	}
	r.want("1:fast/one:reserved")
	// Delivered by the pod that did not have to be the one that reserved it.
	start := r.report(1, true, free("one"), free("two")).Start
	if len(start) != 1 || start[0].Slot != "one" || start[0].JITConfig != "jit-secret-"+start[0].RunnerName {
		t.Fatal(start)
	}
	if got := r.github.labels[start[0].RunnerName]; !slices.Contains(got, "self-hosted") {
		t.Fatal(got)
	}
	id := start[0].Dispatch
	r.want("1:fast/one:claimed")
	r.online(busy("one", id, true), free("two"))
	r.want("1:fast/one:running")
	r.queue()
	r.online(free("one"), free("two"))
	r.want("1:fast/one:done")
	// A pod that still shows the job from before must not start it again.
	r.queue(1)
	r.poll()
	r.want("1:fast/one:done")
	r.later("30 seconds")
	r.reconcile()
	if len(r.github.names) != 0 {
		t.Fatal("runner still registered:", r.github.names)
	}
}

func TestTwoPodsNeverShareASlotOrJob(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1, 2, 3, 4, 5)
	for range 5 {
		r.poll()
	}
	r.want("1:fast/one:reserved 2:fast/two:reserved")
	// The last tier waits for its delay while the first is only busy.
	r.later("61 seconds")
	r.online(busy("one", 0, true), busy("two", 0, true))
	r.poll()
	r.want("1:fast/one:reserved 2:fast/two:reserved 3:cluster/pod:reserved")
}

func TestLastTierServesAtOnceWithoutTheFirst(t *testing.T) {
	r := newRig(t)
	r.queue(1)
	r.poll()
	r.want("1:cluster/pod:reserved")
	r.reconcile()
	if len(r.kube.jobs) != 1 {
		t.Fatal(r.kube.jobs)
	}
	list, _ := r.pods[0].store.Active(t.Context())
	id := list[0].ID
	if code, _ := r.post(0, "/api/dispatch/v1/claim", "wrong", ClaimRequest{Dispatch: id}); code != 403 {
		t.Fatal(code)
	}
	code, body := r.post(1, "/api/dispatch/v1/claim", r.kube.tokens[id], ClaimRequest{Dispatch: id})
	if code != 200 || body != "jit-secret-"+list[0].RunnerName {
		t.Fatal(code, body)
	}
	if code, _ := r.post(0, "/api/dispatch/v1/claim", r.kube.tokens[id], ClaimRequest{Dispatch: id}); code != 403 {
		t.Fatal("token worked twice:", code)
	}
	r.github.set(func() { r.github.busy[101] = true })
	r.queue()
	r.poll()
	r.want("1:cluster/pod:running")
	r.kube.mu.Lock()
	r.kube.jobs[id] = KubeJob{Name: list[0].RunnerName, Finished: true}
	r.kube.mu.Unlock()
	r.reconcile()
	r.want("1:cluster/pod:done")
}

func TestUnclaimedRunnerIsRemovedAndRetriedElsewhere(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	id := r.report(0, true, free("one"), free("two")).Start[0].Dispatch
	r.later("121 seconds")
	r.reconcile()
	r.want("1:fast/one:expired")
	if len(r.github.names) != 0 {
		t.Fatal("the runner must be deleted first")
	}
	// The agent still has the container and is told to stop it.
	if out := r.report(0, true, busy("one", id, false), free("two")); !slices.Equal(out.Stop, []int64{id}) {
		t.Fatal(out)
	}
	r.poll()
	r.want("1:fast/one:expired") // waits before the retry
	r.later("30 seconds")
	r.poll()
	r.want("1:fast/one:expired 1:cluster/pod:reserved")
}

func TestBusyRunnerSurvivesTheTimeout(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	r.report(0, true, free("one"), free("two"))
	r.github.set(func() { r.github.busy[101] = true })
	r.later("121 seconds")
	r.reconcile()
	r.want("1:fast/one:running")
}

func TestRunnerThatTookAnotherJob(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	id := r.report(0, true, free("one"), free("two")).Start[0].Dispatch
	r.online(busy("one", id, true), free("two"))
	r.later("30 seconds") // job 1 is still queued: the runner took something else
	r.poll()
	r.want("1:fast/one:running 1:fast/two:reserved")
}

func TestHostNotReady(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	if out := r.report(0, false, free("one"), free("two")); len(out.Start) != 0 {
		t.Fatal(out)
	}
	r.want("1:fast/one:cancelled")
	r.later("11 seconds")
	r.poll()
	r.want("1:fast/one:cancelled 1:cluster/pod:reserved")
}

func TestVanishedJob(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	r.queue()
	r.github.set(func() { r.github.partial = true })
	r.poll()
	r.want("1:fast/one:reserved") // an incomplete scan proves nothing
	r.github.set(func() { r.github.partial = false })
	r.poll()
	r.want("1:fast/one:cancelled")
}

func TestFailedRegistrationAndLostRunner(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	r.github.set(func() { r.github.jitErr = fmt.Errorf("GitHub HTTP 500") })
	x, err := r.pods[0].store.Claim(t.Context(), "fast", r.seq)
	if err != nil || x == nil {
		t.Fatal(x, err)
	}
	if _, err := r.pods[0].order(t.Context(), *x); err == nil {
		t.Fatal("no error")
	}
	r.want("1:fast/one:failed")
	// A pod that died after registering leaves a runner known only by name.
	r.github.set(func() { r.github.names[555] = x.RunnerName })
	r.later("30 seconds")
	r.reconcile()
	if len(r.github.names) != 0 {
		t.Fatal(r.github.names)
	}
}

func TestAgentRequests(t *testing.T) {
	r := newRig(t)
	in := PollRequest{Host: "fast", Seq: 5, Ready: false}
	if code, _ := r.post(0, "/api/dispatch/v1/poll", "wrong", in); code != 401 {
		t.Fatal(code)
	}
	if code, _ := r.post(0, "/api/dispatch/v1/poll", agentToken, in); code != 200 {
		t.Fatal(code)
	}
	if code, _ := r.post(1, "/api/dispatch/v1/poll", agentToken, in); code != 409 {
		t.Fatal("an old request was accepted:", code)
	}
	in.Host, in.Seq = "cluster", 6
	if code, _ := r.post(0, "/api/dispatch/v1/poll", agentToken, in); code != 401 {
		t.Fatal(code)
	}
	for _, path := range []string{"/api/dispatch/v1/status", "/metrics"} {
		resp, err := http.Get(r.urls[0] + path)
		if err != nil || resp.StatusCode != 200 {
			t.Fatal(path, resp, err)
		}
		resp.Body.Close()
	}
}

func TestPlanRevision(t *testing.T) {
	r := newRig(t)
	s := r.pods[0].store
	plan, _ := s.Plan(t.Context(), "default")
	plan.Tiers = plan.Tiers[:1]
	if saved, err := s.SavePlan(t.Context(), plan); saved || err != nil {
		t.Fatal("same revision replaced the plan", err)
	}
	plan.Revision = 2
	if saved, err := s.SavePlan(t.Context(), plan); !saved || err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Plan(t.Context(), "default"); len(got.Tiers) != 1 {
		t.Fatal(got)
	}
}

func TestNoSecretInTheDatabase(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	r.report(0, true, free("one"), free("two"))
	var text string
	if err := r.pods[0].store.pool.QueryRow(t.Context(), `SELECT string_agg(d::text, ' ') || (SELECT string_agg(h::text, ' ') FROM hosts h) FROM dispatches d`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "jit-secret") || strings.Contains(text, agentToken) {
		t.Fatal(text)
	}
}

func TestCleanupDoesNotHammerOrStall(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	s, ctx := r.pods[0].store, t.Context()
	// 25 ended dispatches whose runner stays busy, then one that can go.
	if _, err := s.pool.Exec(ctx, `INSERT INTO dispatches (job_id, repository, job_name, host, slot, state, runner_id, created, claimed_at, changed, ended)
		SELECT n, 'example/app', 'x', 'fast', 'one', 'failed', n, now(), now(), now(), now() - interval '1 minute' FROM generate_series(1, 26) n`); err != nil {
		t.Fatal(err)
	}
	r.github.set(func() {
		for n := int64(1); n <= 26; n++ {
			r.github.names[n], r.github.busy[n] = "x", n <= 25
		}
	})
	r.reconcile() // both pods together look at each row once
	if len(r.github.names) != 25 {
		t.Fatal("the last runner was not reached:", len(r.github.names))
	}
	if list, err := s.Leftover(ctx); err != nil || len(list) != 0 {
		t.Fatal("looked again at once:", len(list), err)
	}
}

func TestSlowPodKeepsItsReservation(t *testing.T) {
	r := newRig(t)
	r.queue(1)
	r.poll()
	r.reconcile()
	r.later("200 seconds")
	r.reconcile()
	r.want("1:cluster/pod:reserved")
	r.later("401 seconds")
	r.reconcile()
	r.want("1:cluster/pod:expired")
	r.reconcile()
	if len(r.kube.jobs) != 0 {
		t.Fatal("the pod must be removed:", r.kube.jobs)
	}
}

func TestHostStartsOverWithALowerSeq(t *testing.T) {
	r := newRig(t)
	s := r.pods[0].store
	r.seq = 1000
	r.online()
	if _, err := s.Report(t.Context(), PollRequest{Host: "fast", Seq: 5}); err != ErrOldRequest {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE hosts SET seen = seen - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Report(t.Context(), PollRequest{Host: "fast", Seq: 5}); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownEndsTheLongPoll(t *testing.T) {
	r := newRig(t)
	stop := make(chan struct{})
	r.pods[0].Stopping = stop
	close(stop)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	if out := r.report(0, true, free("one"), free("two")); len(out.Start) != 0 {
		t.Fatal(out)
	}
	r.want("1:fast/one:reserved") // left for the other pod
}

func TestPodsTakeTurns(t *testing.T) {
	r := newRig(t)
	a, b, ctx := r.pods[0].store, r.pods[1].store, t.Context()
	turn := func(s *Store) time.Duration {
		t.Helper()
		wait, err := s.PollTurn(ctx, "default", 15*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return wait
	}
	if turn(a) != 0 {
		t.Fatal("the first turn must be free")
	}
	if wait := turn(b); wait < 14*time.Second || wait > 15*time.Second {
		t.Fatal(wait)
	}
	if _, err := a.pool.Exec(ctx, `UPDATE polls SET last = last - interval '15 seconds'`); err != nil {
		t.Fatal(err)
	}
	// Both wake up together: exactly one goes.
	var wg sync.WaitGroup
	var got [2]time.Duration
	for i, s := range []*Store{a, b} {
		wg.Go(func() { got[i], _ = s.PollTurn(ctx, "default", 15*time.Second) })
	}
	wg.Wait()
	if (got[0] == 0) == (got[1] == 0) {
		t.Fatal(got)
	}
	if _, err := a.pool.Exec(ctx, `UPDATE polls SET last = last + interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if turn(b) != 0 {
		t.Fatal("stuck after the clock was set back")
	}
}

func TestShortJobIsNotAFailure(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	r.report(0, true, free("one"), free("two"))
	r.github.set(func() { delete(r.github.names, 101) }) // GitHub: it ran a job
	r.online(free("one"), free("two"))
	r.want("1:fast/one:failed")
	r.later("30 seconds")
	r.reconcile()
	r.want("1:fast/one:done")
	// One that is still registered really had no job.
	r.queue(2)
	r.poll()
	r.report(0, true, free("one"), free("two"))
	r.online(free("one"), free("two"))
	r.later("30 seconds")
	r.reconcile()
	r.want("1:fast/one:done 2:fast/one:failed")
	// The same when the host never reported back.
	r.queue(3)
	r.poll()
	r.report(0, true, free("one"), free("two"))
	r.github.set(func() { clear(r.github.names) })
	r.later("121 seconds")
	r.reconcile()
	r.want("1:fast/one:done 2:fast/one:failed 3:fast/one:done")
}

func TestFreedSlotGetsTheNextJobAtOnce(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), busy("two", 0, true))
	r.queue(1, 2)
	r.poll()
	r.want("1:fast/one:reserved")
	first := r.report(0, true, free("one"), busy("two", 0, true)).Start[0].Dispatch
	r.online(busy("one", first, true), busy("two", 0, true))
	// The slot is free again and no pod has polled GitHub since.
	next := r.report(1, true, free("one"), busy("two", 0, true)).Start
	if len(next) != 1 || next[0].Slot != "one" {
		t.Fatal(next)
	}
	r.want("1:fast/one:done 2:fast/one:claimed")
	// An old list is not used.
	r.online(busy("one", next[0].Dispatch, true), free("two"))
	r.queue(3)
	r.poll()
	r.want("1:fast/one:done 2:fast/one:running 3:fast/two:reserved")
	for _, p := range r.pods {
		p.waiting, p.observed = []Job{{ID: 9, Repository: "example/app", Labels: []string{"build"}, FirstSeen: time.Now()}}, time.Now().Add(-time.Hour)
		if err := p.refill(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(r.states(), "9:") {
		t.Fatal(r.states())
	}
}

// Every private repository is served, a new one without a change; one that is not
// private any more is not.
func TestPrivateRepositories(t *testing.T) {
	r := newRig(t)
	plan := r.pods[0].config.Plan
	plan.Revision = 2
	for i := range plan.Hosts {
		for j := range plan.Hosts[i].Slots {
			plan.Hosts[i].Slots[j].Repositories = []string{AllPrivate}
		}
	}
	for _, p := range r.pods {
		p.config.Plan, p.config.Repositories, p.config.PrivateRepositories = plan, nil, true
		if err := p.config.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := p.store.SavePlan(t.Context(), plan); err != nil {
			t.Fatal(err)
		}
	}
	bad := r.pods[0].config
	bad.Repositories, bad.PrivateRepositories = []string{"example/app"}, false
	if bad.Validate() == nil {
		t.Fatal("private slots accepted without private_repositories")
	}
	slot := plan.Hosts[0].Slots[0]
	job := Job{Repository: "example/new", Labels: []string{"build"}, Private: true}
	if !slot.Serves(job) {
		t.Fatal("private repository not served")
	}
	if job.Fork = true; slot.Serves(job) {
		t.Fatal("fork served")
	}
	r.online(free("one"), free("two"))
	r.queue(1)
	r.github.set(func() { r.github.repos = []fleet.Repository{{Name: "example/open", Visibility: "public"}} })
	r.poll()
	r.want("")
	r.github.set(func() { r.github.repos = []fleet.Repository{{Name: "example/new", Visibility: "private"}} })
	for _, p := range r.pods {
		p.repos = &fleet.RepositoryList{Org: "example", Read: r.github.Repositories}
	}
	r.poll()
	r.want("1:fast/one:reserved")
	view, err := r.pods[0].store.View(t.Context(), plan)
	if view.Version != version.String() {
		t.Fatal(view.Version)
	}
	if err != nil || len(view.QueueErrors) != 0 {
		t.Fatal(view.QueueErrors, err)
	}
	r.github.set(func() { r.github.reposErr = errors.New("down") })
	for _, p := range r.pods {
		p.repos = &fleet.RepositoryList{Org: "example", Read: r.github.Repositories}
	}
	r.poll()
	if view, err = r.pods[0].store.View(t.Context(), plan); err != nil || view.QueueErrors["list of repositories"] != "down" {
		t.Fatal(view.QueueErrors, err)
	}
}

func (g *fakeGitHub) Runs(_ context.Context, repo, status string, page int) ([]fleet.Run, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runsErr != nil {
		return nil, g.runsErr
	}
	var all []fleet.Run
	for _, r := range g.runs[repo] {
		if status == "" || r.Status == status {
			all = append(all, r)
		}
	}
	g.listReads++
	from := min((page-1)*20, len(all))
	return slices.Clone(all[from:min(from+20, len(all))]), nil
}
func (g *fakeGitHub) OneRun(_ context.Context, repo string, id int64) (fleet.Run, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range g.runs[repo] {
		if g.badRun == id {
			return fleet.Run{}, false, errors.New("GitHub HTTP 502")
		}
		if r.ID == id {
			return r, true, nil
		}
	}
	return fleet.Run{}, false, nil
}
func (g *fakeGitHub) RunJobs(_ context.Context, _ string, run int64) ([]fleet.RunJob, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.jobReads++
	if g.badRun == run {
		return nil, errors.New("GitHub HTTP 502")
	}
	return slices.Clone(g.runJobs[run]), nil
}
func (g *fakeGitHub) WorkflowState(context.Context, string, string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.workflowState, nil
}
