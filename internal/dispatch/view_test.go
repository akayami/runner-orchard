package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
)

func (r *rig) view() (View, string) {
	r.t.Helper()
	resp, err := http.Get(r.urls[1] + "/api/dispatch/v1/status")
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var v View
	if resp.StatusCode != 200 || json.Unmarshal(data, &v) != nil {
		r.t.Fatalf("status: %d %s", resp.StatusCode, data)
	}
	return v, string(data)
}

func slots(v View) string {
	out := []string{}
	for _, h := range v.PlanHosts {
		for _, s := range h.Slots {
			job := ""
			if s.Job != nil {
				job = " " + s.Job.Name
			}
			out = append(out, fmt.Sprintf("%s/%s:%s%s%s", h.Name, s.Name, s.State, job, map[bool]string{true: " (" + s.Reason + ")"}[s.Reason != ""]))
		}
	}
	return strings.Join(out, "; ")
}

func TestViewSlotStates(t *testing.T) {
	r := newRig(t)
	want := func(text string) {
		t.Helper()
		if v, _ := r.view(); slots(v) != text {
			t.Fatalf("got  %s\nwant %s", slots(v), text)
		}
	}
	want("fast/one:unavailable (agent not connected); fast/two:unavailable (agent not connected); cluster/pod:free")
	r.online(free("one"), SlotReport{Name: "two", State: "busy"})
	want("fast/one:free; fast/two:unavailable (slot in use by something else); cluster/pod:free")
	r.online(free("one"))
	want("fast/one:free; fast/two:unavailable (not reported by the agent); cluster/pod:free")
	r.seq++
	if _, err := r.pods[0].store.Report(t.Context(), PollRequest{Host: "fast", Seq: r.seq, Ready: false, Slots: []SlotReport{free("one"), free("two")}}); err != nil {
		t.Fatal(err)
	}
	want("fast/one:unavailable (host not accepting new jobs (desktop in use or drained)); fast/two:unavailable (host not accepting new jobs (desktop in use or drained)); cluster/pod:free")
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	want("fast/one:starting job 1; fast/two:free; cluster/pod:free")
	if _, err := r.pods[0].store.pool.Exec(t.Context(), `UPDATE hosts SET seen = seen - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	want("fast/one:starting job 1; fast/two:unavailable (agent not connected); cluster/pod:free")
}

func TestViewExclusiveSlot(t *testing.T) {
	r := newRig(t)
	store := r.pods[0].store
	plan := r.pods[0].config.Plan
	plan.Revision, plan.Hosts[0].Slots[1].Exclusive = 2, true
	plan.Hosts[0].ExclusiveIdleSeconds = 300
	defer func() { plan.Hosts[0].Slots[1].Exclusive, plan.Hosts[0].ExclusiveIdleSeconds = false, 0 }() // the slice is shared
	if _, err := store.SavePlan(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	if v, _ := r.view(); v.PlanHosts[0].Slots[1].Reason != "waits until the host is idle" {
		t.Fatal(slots(v))
	}
	// Work the dispatcher did not start keeps the host busy too.
	if _, err := store.pool.Exec(t.Context(), `UPDATE dispatches SET state = 'done', ended = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	r.online(busy("one", 0, true), free("two"))
	if v, _ := r.view(); v.PlanHosts[0].Slots[1].Reason != "waits until the host is idle" {
		t.Fatal(slots(v))
	}
	r.online(free("one"), free("two"))
	// The host has to be idle for a while first.
	for age, reason := range map[string]string{"1 minute": "waits until the host is idle", "6 minutes": ""} {
		if _, err := store.pool.Exec(t.Context(), `UPDATE dispatches SET state = 'done', ended = now() - $1::text::interval`, age); err != nil {
			t.Fatal(err)
		}
		if v, _ := r.view(); v.PlanHosts[0].Slots[1].Reason != reason {
			t.Fatal(age, slots(v))
		}
	}
}

func TestViewQueueAndSwappedJobs(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1, 2, 3, 4)
	r.github.set(func() { r.github.queue[2].Title = "change 3" })
	r.poll()
	v, body := r.view()
	if len(v.QueuedJobs) == 0 || v.QueuedJobs[0].Title != "change 3" {
		t.Fatal("title of a waiting job", body)
	}
	// Jobs 1 and 2 have runners on their way; 3 and 4 wait (the pod tier is delayed).
	if len(v.QueuedJobs) != 2 || v.QueuedTotal != 2 || v.QueuedJobs[0].ID != 3 || v.QueueObserved == nil || v.QueuedJobs[0].Repository != "example/app" {
		t.Fatalf("%s", body)
	}
	if strings.Contains(body, Hash(agentToken)) || strings.Contains(body, "token_sha256") || strings.Contains(body, "claim_sha256") || strings.Contains(body, "jit-secret") {
		t.Fatal("secrets in the status", body)
	}
	orders := r.report(0, true, free("one"), free("two")).Start
	if len(orders) != 2 {
		t.Fatal(orders)
	}
	one, two := orders[0], orders[1]
	r.online(busy("one", one.Dispatch, true), busy("two", two.Dispatch, true))
	// GitHub gave each runner the other one's job.
	start := time.Now().Add(-time.Minute)
	job := func(runner, id int64) fleet.RunningJob {
		return fleet.RunningJob{RunnerID: runner, ID: id, Repository: "example/app", Name: fmt.Sprint("job ", id), Title: fmt.Sprint("change ", id), URL: fmt.Sprint("https://github.com/example/app/runs/", id), Created: start.Add(-30 * time.Second), Started: start}
	}
	r.github.set(func() { r.github.running = []fleet.RunningJob{job(101, 2), job(102, 1)} })
	r.queue(3, 4)
	r.poll()
	v, body = r.view()
	got := map[string]string{}
	for _, s := range v.PlanHosts[0].Slots {
		if s.State != SlotBusy || !s.Job.Confirmed || *s.Job.Wait < 29 || *s.Job.Wait > 31 {
			t.Fatal(body)
		}
		got[s.Name] = s.Job.Name + " " + s.Job.URL
		if s.Job.Title != strings.Replace(s.Job.Name, "job", "change", 1) {
			t.Fatal("title", body)
		}
	}
	if got["one"] != "job 2 https://github.com/example/app/runs/2" || got["two"] != "job 1 https://github.com/example/app/runs/1" {
		t.Fatal(got)
	}

	// Both end; the result is read once for each, after a while.
	r.github.set(func() {
		r.github.running = nil
		done := fleet.JobResult{Status: "completed", Conclusion: "success", Started: start, Completed: start.Add(2 * time.Minute)}
		r.github.results = map[int64]fleet.JobResult{2: done} // GitHub has no record of job 1
	})
	r.online(free("one"), free("two"))
	r.reconcile()
	if r.github.reads != 0 {
		t.Fatal("read too early")
	}
	r.later("1 minute")
	r.reconcile()
	r.reconcile()
	r.later("1 hour")
	r.reconcile()
	if r.github.reads != 2 {
		t.Fatal("reads", r.github.reads)
	}
	v, body = r.view()
	for _, e := range v.History {
		if e.Name == "job 2" && (e.Conclusion != "success" || *e.Duration < 119 || *e.Duration > 121) || e.Name == "job 1" && e.Conclusion != "" {
			t.Fatal(body)
		}
	}
	if len(v.History) != 2 || v.History[0].State != Done {
		t.Fatal(body)
	}
}

// Only labels of the plan reach the page, and one without a text has none.
func TestLabelNotes(t *testing.T) {
	r := newRig(t)
	for _, p := range r.pods {
		p.store.notes = map[string]string{"build": "normal builds", "gone": "no longer used"}
	}
	c := r.pods[0].config
	for _, bad := range []map[string]string{{"build": "a", "Build": "b"}, {"build": strings.Repeat("x", 201)}} {
		if c.LabelNotes = bad; c.Validate() == nil {
			t.Error(bad)
		}
	}
	if c.LabelNotes = map[string]string{"Build": "a"}; c.Validate() != nil || c.LabelNotes["build"] != "a" {
		t.Error(c.LabelNotes)
	}
	v, body := r.view()
	if len(v.LabelNotes) != 1 || v.LabelNotes["build"] != "normal builds" {
		t.Fatal(body)
	}
}

// Three jobs shorter than the time between two polls: one in a run that goes on,
// one that was the last of its run, and one GitHub knows nothing about.
func TestShortJobs(t *testing.T) {
	r := newRig(t)
	now := time.Now()
	job := func(runner, id int64) fleet.RunningJob {
		return fleet.RunningJob{RunnerID: runner, ID: id, Repository: "example/app", Name: fmt.Sprint("job ", id), URL: fmt.Sprint("https://github.com/example/app/runs/", id), Created: now, Started: now}
	}
	ran := func(id int64) int64 { // a runner for the job, gone before any poll
		r.online(free("one"), free("two"))
		r.queue(id)
		r.poll()
		order := r.report(0, true, free("one"), free("two")).Start[0]
		runner := r.github.next
		r.online(busy("one", order.Dispatch, true), free("two"))
		r.github.set(func() { r.github.queue = nil; delete(r.github.names, runner) })
		r.online(free("one"), free("two"))
		return runner
	}
	result := fleet.JobResult{Status: "completed", Conclusion: "success", Started: now, Completed: now.Add(5 * time.Second)}
	first := ran(1) // got job 11
	seen := job(first, 11)
	seen.Conclusion, seen.Completed = "success", now.Add(5*time.Second)
	r.github.set(func() { r.github.running = []fleet.RunningJob{seen} })
	r.poll()
	r.github.set(func() { r.github.running = nil })
	// A read that was under way and found nothing does not erase the result.
	if err := r.pods[0].store.SetResult(t.Context(), 1, fleet.JobResult{}); err != nil {
		t.Fatal(err)
	}
	second := ran(2) // got job 12
	third := ran(3)
	r.github.set(func() {
		r.github.had = map[int64]fleet.RunningJob{second: job(second, 12)}
		r.github.results = map[int64]fleet.JobResult{12: result}
	})
	for range 10 {
		r.later("10 minutes")
		r.reconcile()
	}
	v, body := r.view()
	got := map[string]string{}
	for _, e := range v.History {
		got[e.Name] = fmt.Sprint(e.State, " ", e.Conclusion, " ", e.Confirmed, " ", e.URL != "")
	}
	if len(got) != 3 || got["job 11"] != "done success true true" || got["job 12"] != "done success true true" || got["job 3"] != "done  false false" {
		t.Fatal(third, got, body)
	}
	// Lookups: once for job 12, three times for the unknown one. The result of job 11
	// came with the poll; job 12's is read as for any other.
	if r.github.lookups != 4 || r.github.reads != 1 {
		t.Fatal("lookups", r.github.lookups, "reads", r.github.reads)
	}
}

func TestResultReadsBackOff(t *testing.T) {
	r := newRig(t)
	r.online(free("one"), free("two"))
	r.queue(1)
	r.poll()
	order := r.report(0, true, free("one"), free("two")).Start[0]
	r.online(busy("one", order.Dispatch, true), free("two"))
	r.github.set(func() {
		r.github.running = []fleet.RunningJob{{RunnerID: 101, ID: 1, Repository: "example/app", Name: "job 1"}}
		r.github.jobErr = errors.New("GitHub HTTP 500")
	})
	r.queue()
	r.poll()
	r.online(free("one"), free("two"))
	r.later("1 minute")
	read := func() {
		t.Helper()
		for _, p := range r.pods {
			_ = p.results(context.Background())
		}
	}
	read()
	read()
	if r.github.reads != 1 {
		t.Fatal("no backoff", r.github.reads)
	}
	for range 30 {
		r.later("2 hours")
		read()
	}
	if r.github.reads != 8 {
		t.Fatal("not bounded", r.github.reads)
	}
}

// The tables exist in production and old pods keep writing during an update.
func TestSchemaUpgrade(t *testing.T) {
	r := newRig(t)
	store := r.pods[0].store
	exec := func(sql string) {
		t.Helper()
		if _, err := store.pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	// The tables of the previous version.
	exec(`DROP TABLE queue;
		ALTER TABLE hosts DROP COLUMN reported;
		ALTER TABLE dispatches DROP COLUMN run_job_id, DROP COLUMN run_repository, DROP COLUMN run_job_name, DROP COLUMN run_url,
			DROP COLUMN run_queued_at, DROP COLUMN run_started_at, DROP COLUMN run_completed_at, DROP COLUMN conclusion,
			DROP COLUMN result_check, DROP COLUMN result_tries;
		INSERT INTO dispatches (job_id, repository, job_name, host, slot, state, created, changed, ended)
			VALUES (9, 'example/app', 'old job', 'fast', 'one', 'done', now(), now(), now())`)
	exec(schema)
	exec(schema) // and again, at every start
	// An old pod's statement for a host.
	exec(`INSERT INTO hosts VALUES ('fast', 1, true, '{one}', clock_timestamp())
		ON CONFLICT (host) DO UPDATE SET seq = excluded.seq, ready = excluded.ready, free_slots = excluded.free_slots, seen = excluded.seen`)
	v, body := r.view()
	if len(v.History) != 1 || v.History[0].Name != "old job" || v.History[0].Confirmed || v.PlanHosts[0].Slots[0].State != SlotFree ||
		v.PlanHosts[0].Slots[1].Reason != "slot in use by something else" {
		t.Fatal(body)
	}
}
