package dispatch

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
)

type watchRig struct {
	*rig
	now time.Time
	id  int64
}

func newWatch(t *testing.T) *watchRig {
	r := hostedRig(t)
	now, err := r.pods[0].store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w := &Watch{Since: now.Add(-24 * time.Hour)}
	for _, p := range r.pods {
		p.config.Watch, p.store.watch = w, w
	}
	r.github.set(func() {
		r.github.runs, r.github.runJobs, r.github.workflowState = map[string][]fleet.Run{}, map[int64][]fleet.RunJob{}, "active"
		r.github.repos = []fleet.Repository{{Name: "example/app", Visibility: "private"}, {Name: "example/new", Visibility: "private"}, {Name: "example/open", Visibility: "public"}}
	})
	return &watchRig{rig: r, now: now, id: 1000}
}

// run adds a completed run; it began that long ago and its jobs took 90 seconds.
func (w *watchRig) run(repo, file, event string, ago time.Duration, jobs ...fleet.RunJob) fleet.Run {
	w.id++
	at := w.now.Add(-ago)
	r := fleet.Run{ID: w.id, Attempt: 1, Path: ".github/workflows/" + file, Event: event, Status: "completed", Conclusion: "success", Created: at}
	for i := range jobs {
		jobs[i].ID, jobs[i].URL = w.id*10+int64(i), fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", repo, w.id, i)
		jobs[i].Attempt = 1
		if jobs[i].RunnerID > 0 {
			jobs[i].Started, jobs[i].Completed = at, at.Add(90*time.Second)
		}
	}
	w.github.set(func() {
		w.github.runs[repo] = append([]fleet.Run{r}, w.github.runs[repo]...)
		w.github.runJobs[r.ID] = jobs
	})
	return r
}

func onGitHub(name string) fleet.RunJob {
	return fleet.RunJob{Name: name, Labels: []string{"ubuntu-latest"}, Group: "GitHub Actions", RunnerID: 1000001}
}
func onOurs(name string) fleet.RunJob {
	return fleet.RunJob{Name: name, Labels: []string{"self-hosted", "build"}, Group: "Default", RunnerID: 7}
}

// look runs one pass and returns "repository/workflow:job xRuns".
func (w *watchRig) look() string {
	w.t.Helper()
	ctx := w.t.Context()
	if _, err := w.pods[0].store.pool.Exec(ctx, `DELETE FROM polls WHERE plan IN ('watch', 'usage:github')`); err != nil {
		w.t.Fatal(err)
	}
	if err := w.pods[0].watch(ctx); err != nil {
		w.t.Fatal(err)
	}
	if err := w.pods[0].usage(ctx); err != nil {
		w.t.Fatal(err)
	}
	return w.strays()
}

func (w *watchRig) strays() string {
	w.t.Helper()
	v, err := w.pods[1].store.watchState(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	out := []string{}
	for _, s := range v.Strays {
		out = append(out, fmt.Sprintf("%s/%s:%s x%d", s.Repository, s.Workflow, s.Job, s.Runs))
	}
	return strings.Join(out, " ")
}

func (w *watchRig) wantStrays(want string) {
	w.t.Helper()
	if got := w.look(); got != want {
		w.t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestWatchReportsUntilCorrected(t *testing.T) {
	w := newWatch(t)
	w.run("example/open", "ci.yml", "push", time.Hour, onGitHub("public")) // not private
	w.run("example/app", "old.yml", "push", 25*time.Hour, onGitHub("old")) // before since
	w.run("example/app", "ok.yml", "push", time.Hour, onOurs("ok"))
	w.wantStrays("")
	w.run("example/new", "ci.yml", "push", 50*time.Minute, onOurs("ok"), onGitHub("lint"))
	w.wantStrays("example/new/ci.yml:lint x1")
	reads := w.github.jobReads
	w.wantStrays("example/new/ci.yml:lint x1")
	if w.github.jobReads != reads {
		t.Fatal("a finished run was read again")
	}
	w.run("example/new", "ci.yml", "push", 40*time.Minute, onGitHub("lint"))
	w.wantStrays("example/new/ci.yml:lint x2") // one line for each workflow
	w.run("example/new", "ci.yml", "pull_request", 39*time.Minute, onOurs("lint"))
	w.run("example/new", "ci.yml", "push", 38*time.Minute, fleet.RunJob{Name: "lint", Status: "completed"})
	w.wantStrays("example/new/ci.yml:lint x2") // another event, and a skipped job, prove nothing
	cancelled := w.run("example/new", "ci.yml", "push", 37*time.Minute, onOurs("ok"))
	w.github.set(func() { w.github.runs["example/new"][0].Conclusion = "cancelled" })
	_ = cancelled
	w.wantStrays("example/new/ci.yml:lint x2")
	w.run("example/new", "ci.yml", "push", 36*time.Minute, onOurs("ok"), onOurs("lint"))
	w.wantStrays("")
}

func TestWatchDeletedWorkflowAndRepository(t *testing.T) {
	w := newWatch(t)
	w.run("example/new", "ci.yml", "push", time.Hour, onGitHub("lint"))
	w.wantStrays("example/new/ci.yml:lint x1")
	w.github.set(func() { w.github.workflowState = "deleted" })
	w.wantStrays("")
	w.github.set(func() { w.github.workflowState = "active" })
	w.run("example/new", "ci.yml", "push", time.Minute, onGitHub("lint"))
	w.wantStrays("example/new/ci.yml:lint x1")
	w.github.set(func() { w.github.repos = w.github.repos[:1] })
	w.pods[0].repos = &fleet.RepositoryList{Org: "example", Read: w.github.Repositories}
	w.wantStrays("")
}

func TestWatchKnowsItsOwnRuns(t *testing.T) {
	w := newWatch(t)
	var name string
	if err := w.pods[0].store.pool.QueryRow(t.Context(), `INSERT INTO dispatches (job_id, repository, job_name, host, slot, state, created, changed, claimed_at)
		VALUES (1, 'example/app', 'x', 'github', 'a', 'running', now() - interval '5 minutes', now(), now() - interval '5 minutes') RETURNING runner_name`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	title := func(text string) { w.github.set(func() { w.github.runs["example/app"][0].Title = text }) }
	w.run("example/app", "runner.yml", "workflow_dispatch", 5*time.Minute, onGitHub("runner"))
	title("Runner " + name)
	w.wantStrays("")
	// The same name again, an unknown name, and a similar one.
	for i, text := range []string{"Runner " + name, "Runner github-a-999", "Runner " + name + "0"} {
		w.run("example/app", "runner.yml", "workflow_dispatch", 4*time.Minute-time.Duration(i)*time.Second, onGitHub("runner"))
		title(text)
		w.wantStrays(fmt.Sprintf("example/app/runner.yml:runner x%d", i+1))
	}
}

// GitHub shows a new run without its title at first. It is read again, and is a
// stray only when the title stays wrong.
func TestWatchOwnRunWithoutItsTitleYet(t *testing.T) {
	w := newWatch(t)
	var name string
	if err := w.pods[0].store.pool.QueryRow(t.Context(), `INSERT INTO dispatches (job_id, repository, job_name, host, slot, state, created, changed, claimed_at)
		VALUES (1, 'example/app', 'x', 'github', 'a', 'claimed', now(), now(), now()) RETURNING runner_name`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	r := w.run("example/app", "runner.yml", "workflow_dispatch", time.Second, onGitHub("runner"))
	title := func(text string) { w.github.set(func() { w.github.runs["example/app"][0].Title = text }) }
	counted := func(want bool) { // always counted, and at last as our own
		t.Helper()
		var ours bool
		if err := w.pods[0].store.pool.QueryRow(t.Context(), `SELECT ours FROM github_jobs WHERE job_id = $1`, r.ID*10).Scan(&ours); err != nil || ours != want {
			t.Fatal(ours, err)
		}
	}
	title("Orchard runner")
	w.wantStrays("")
	counted(false)
	title("Runner " + name)
	w.wantStrays("")
	counted(true)
	resp, err := http.Get(w.urls[0] + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	text, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(text), "\norchard_github_month_usd ") || !strings.Contains(string(text), "\norchard_github_month_limit_usd ") {
		t.Fatalf("no month metrics:\n%s", text)
	}
	// One that is not ours: quiet while it is new, then reported.
	w.run("example/app", "runner.yml", "workflow_dispatch", time.Second, onGitHub("runner"))
	title("Runner by hand")
	w.wantStrays("")
	w.github.set(func() { w.github.runs["example/app"][0].Created = w.now.Add(-titleAfter) })
	w.wantStrays("example/app/runner.yml:runner x1")
}

func TestWatchRerunOfOurRunIsAStray(t *testing.T) {
	w := newWatch(t)
	w.run("example/app", "runner.yml", "workflow_dispatch", 5*time.Minute, onGitHub("runner"))
	w.github.set(func() { w.github.runs["example/app"][0].Attempt = 2 })
	w.wantStrays("example/app/runner.yml:runner x1")
}

// One workflow may use GitHub's machines: this file, this repository, on main.
func TestWatchAllowedWorkflow(t *testing.T) {
	w := newWatch(t)
	w.pods[0].config.Watch.Allowed = []string{"example/new/deploy.yml"}
	run := func(repo, file, event, branch string) {
		w.run(repo, file, event, 5*time.Minute, onGitHub("change"))
		w.github.set(func() { w.github.runs[repo][0].Branch = branch })
	}
	run("example/new", "deploy.yml", "workflow_dispatch", "main")
	w.wantStrays("")
	// Its minutes are known, so the usage report finds nothing unexplained.
	if n, err := w.pods[0].store.knownMinutes(t.Context(), "example/new", w.now.Add(-time.Hour)); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	// One that was cancelled before it got a machine costs nothing.
	waits := onGitHub("change")
	waits.RunnerID, waits.Status = 0, "queued"
	r := w.run("example/new", "deploy.yml", "workflow_dispatch", 4*time.Minute, waits)
	count := func() (n int) {
		w.look()
		_ = w.pods[0].store.pool.QueryRow(t.Context(), `SELECT count(*) FROM github_jobs`).Scan(&n)
		return n
	}
	status := func(run, job string) {
		w.github.set(func() {
			w.github.runs["example/new"][0].Branch, w.github.runs["example/new"][0].Status = "main", run
			w.github.runJobs[r.ID][0].Status = job
		})
	}
	status("queued", "queued")
	if n := count(); n != 2 {
		t.Fatal(n)
	}
	status("completed", "completed")
	if n := count(); n != 1 {
		t.Fatal(n)
	}
	run("example/new", "deploy.yml", "workflow_dispatch", "trial")
	w.wantStrays("example/new/deploy.yml:change x1")
	run("example/new", "Deploy.yml", "workflow_dispatch", "main")
	run("example/app", "deploy.yml", "workflow_dispatch", "main")
	run("example/new", "deploy.yml", "push", "main")
	if got := w.look(); strings.Count(got, "x1") != 4 {
		t.Fatal(got)
	}
	for bad, list := range map[string][]string{"no file": {"example/new"}, "path": {"example/new/a/deploy.yml"}, "all files": {"example/new/*.yml"}, "empty": {""}} {
		if (&Watch{Since: w.now, Allowed: list}).validate() == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

// The dispatcher's own run is clean; started again by hand it is a stray, until
// the next run of the dispatcher.
func TestWatchOwnRunStartedAgain(t *testing.T) {
	w := newWatch(t)
	own := func(ago time.Duration) fleet.Run {
		var name string
		if err := w.pods[0].store.pool.QueryRow(t.Context(), `INSERT INTO dispatches (job_id, repository, job_name, host, slot, state, created, changed, claimed_at)
			VALUES ($1, 'example/app', 'x', 'github', 'a', 'completed', now(), now(), $2) RETURNING runner_name`, w.id, w.now.Add(-ago)).Scan(&name); err != nil {
			t.Fatal(err)
		}
		r := w.run("example/app", "runner.yml", "workflow_dispatch", ago, onGitHub("runner"))
		w.github.set(func() { w.github.runs["example/app"][0].Title = "Runner " + name })
		return r
	}
	r := own(30 * time.Minute)
	w.wantStrays("")
	w.github.set(func() {
		w.github.runs["example/app"][0].Attempt = 2
		again := w.github.runJobs[r.ID][0]
		again.ID, again.Attempt, again.URL, again.Started, again.Completed = again.ID+5, 2, again.URL+"5", w.now.Add(-20*time.Minute), w.now.Add(-19*time.Minute)
		w.github.runJobs[r.ID] = append(w.github.runJobs[r.ID], again)
	})
	w.wantStrays("example/app/runner.yml:runner x1")
	own(10 * time.Minute)
	w.wantStrays("")
}

// A long run whose last job asks for GitHub's machine, with many newer runs.
func TestWatchFollowsUnfinishedRuns(t *testing.T) {
	w := newWatch(t)
	long := w.run("example/new", "long.yml", "push", 100*time.Minute, onOurs("build"))
	w.github.set(func() { w.github.runs["example/new"][0].Status = "queued" })
	w.wantStrays("")
	for i := range 25 {
		w.run("example/new", "other.yml", "push", time.Duration(90-i)*time.Minute, onOurs("ok"))
	}
	w.look()
	w.github.set(func() {
		w.github.runs["example/new"][25].Status = "completed"
		job := onGitHub("report")
		job.ID, job.Attempt, job.URL, job.Started, job.Completed = 5, 1, "https://github.com/x", w.now.Add(-time.Minute), w.now
		w.github.runJobs[long.ID] = append(w.github.runJobs[long.ID], job)
	})
	w.wantStrays("example/new/long.yml:report x1")
	reads := w.github.jobReads
	w.look()
	if w.github.jobReads != reads {
		t.Fatal("still read after its end")
	}
}

func TestWatchDependabotIsLeftOut(t *testing.T) {
	w := newWatch(t)
	for i := range 45 {
		w.run("example/new", "x", "dynamic", time.Duration(90-i)*time.Minute, onGitHub("update"))
		w.github.set(func() { w.github.runs["example/new"][0].Path = "dynamic/dependabot/update-graph" })
	}
	w.wantStrays("")
	reads := w.github.listReads
	w.look()
	if n := w.github.listReads - reads; n != 4 { // two private repositories, two lists each
		t.Fatalf("%d lists read", n)
	}
	// Another one of GitHub's own workflows is reported and causes no error.
	w.run("example/new", "x", "dynamic", time.Minute, onGitHub("scan"))
	w.github.set(func() { w.github.runs["example/new"][0].Path = "dynamic/github-code-scanning/codeql" })
	w.wantStrays("example/new/dynamic/github-code-scanning/codeql:scan x1")
	if v, _ := w.pods[0].store.watchState(t.Context()); v.Error != "" {
		t.Fatal(v.Error)
	}
}

func TestWatchSkippedJobsProveNothing(t *testing.T) {
	for stray, skipped := range map[string]string{"deploy / publish": "deploy", "build (arm)": "build", "build arm": "build ${{ matrix.arch }}"} {
		w := newWatch(t)
		w.run("example/new", "ci.yml", "push", time.Hour, onGitHub(stray))
		w.look()
		w.run("example/new", "ci.yml", "push", time.Minute, onOurs("other"), fleet.RunJob{Name: skipped})
		w.wantStrays("example/new/ci.yml:" + stray + " x1")
	}
}

func TestWatchUnreadableRunDoesNotStopOthers(t *testing.T) {
	w := newWatch(t)
	bad := w.run("example/new", "bad.yml", "push", time.Hour, onGitHub("bad"))
	w.run("example/new", "ci.yml", "push", time.Minute, onGitHub("lint"))
	w.github.set(func() { w.github.badRun = bad.ID })
	w.wantStrays("example/new/ci.yml:lint x1")
	if v, _ := w.pods[0].store.watchState(t.Context()); !strings.Contains(v.Error, "502") {
		t.Fatal(v.Error)
	}
	w.github.set(func() { w.github.badRun = 0 })
	w.wantStrays("example/new/ci.yml:lint x1 example/new/bad.yml:bad x1")
}

func TestWatchFailureIsNotSilent(t *testing.T) {
	w := newWatch(t)
	w.run("example/new", "ci.yml", "push", time.Hour, onGitHub("lint"))
	w.look()
	state := func() *WatchState {
		v, err := w.pods[0].store.View(t.Context(), w.pods[0].config.Plan)
		if err != nil {
			t.Fatal(err)
		}
		return v.Watch
	}
	before := state()
	if before.OK == nil || before.Error != "" {
		t.Fatalf("%+v", before)
	}
	w.github.set(func() { w.github.runsErr = errors.New("GitHub HTTP 500") })
	w.wantStrays("example/new/ci.yml:lint x1")
	if v := state(); !strings.Contains(v.Error, "example/new: GitHub HTTP 500") || !v.OK.Equal(*before.OK) {
		t.Fatalf("%+v", v)
	}
	w.github.set(func() { w.github.runsErr = nil })
	w.look()
	if v := state(); v.Error != "" || !v.OK.After(*before.OK) {
		t.Fatalf("%+v", v)
	}
	resp, err := http.Get(w.urls[0] + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	for _, want := range []string{`orchard_stray_workflow_first_seconds{repository="example/new",workflow="ci.yml",ci_job="lint",url="https://`, "orchard_watch_last_ok_seconds "} {
		if !strings.Contains(string(text), want) {
			t.Fatalf("no %s in\n%s", want, text)
		}
	}
}

// Many runs between two passes: every page with something new is read.
func TestWatchReadsFurtherPages(t *testing.T) {
	w := newWatch(t)
	w.run("example/new", "ci.yml", "push", 100*time.Minute, onGitHub("lint"))
	for i := range 45 {
		w.run("example/new", "other.yml", "push", time.Duration(90-i)*time.Minute, onOurs("ok"))
	}
	w.wantStrays("example/new/ci.yml:lint x1")
}

func TestWatchUsageReport(t *testing.T) {
	w := newWatch(t)
	since := &Watch{Since: w.now.UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour)}
	for _, p := range w.pods {
		p.config.Watch, p.store.watch = since, since
	}
	w.run("example/app", "ci.yml", "push", time.Minute, onGitHub("lint")) // 2 minutes
	w.look()
	usage := func(app, open float64) string {
		w.github.set(func() {
			w.github.spent = fleet.Usage{Repositories: []fleet.RepositoryUsage{{Name: "app", TodayMinutes: 1, YesterdayMinutes: app - 1}, {Name: "open", TodayMinutes: open}}}
		})
		if _, err := w.pods[0].store.pool.Exec(t.Context(), `DELETE FROM polls`); err != nil {
			t.Fatal(err)
		}
		if err := w.pods[0].usage(t.Context()); err != nil {
			t.Fatal(err)
		}
		return w.strays()
	}
	if got := usage(4, 500); got != "example/app/ci.yml:lint x1" {
		t.Fatal(got)
	}
	if got := usage(9, 0); !strings.Contains(got, "example/app/(usage report):7 minutes that no known job explains x1") {
		t.Fatal(got)
	}
	if got := w.look(); !strings.Contains(got, "(usage report)") {
		t.Fatal("dropped by the next pass", got)
	}
	if got := usage(2, 0); got != "example/app/ci.yml:lint x1" {
		t.Fatal(got)
	}
}

func TestWatchUsageFailureIsNotSilent(t *testing.T) {
	w := newWatch(t)
	w.look()
	before, err := w.pods[0].store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w.github.set(func() { w.github.usageErr = errors.New("GitHub HTTP 403") })
	if _, err := w.pods[0].store.pool.Exec(t.Context(), `DELETE FROM polls`); err != nil {
		t.Fatal(err)
	}
	if err := w.pods[0].usage(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if err := w.pods[0].watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	after, _ := w.pods[0].store.watchState(t.Context())
	if !strings.Contains(after.Error, "403") || after.OK == nil || after.OK.After(before) {
		t.Fatalf("%+v", after)
	}
}

// An older run that can no longer be asked for does not hide newer ones.
func TestWatchUnreadableOldRun(t *testing.T) {
	w := newWatch(t)
	old := w.run("example/new", "old.yml", "push", 100*time.Minute, onOurs("ok"))
	w.github.set(func() { w.github.runs["example/new"][0].Status = "in_progress" })
	w.wantStrays("")
	for i := range 25 {
		w.run("example/new", "other.yml", "push", time.Duration(90-i)*time.Minute, onOurs("ok"))
	}
	w.github.set(func() { w.github.runs["example/new"][25].Status = "queued" })
	w.look()
	w.github.set(func() { w.github.badRun = old.ID })
	w.run("example/new", "ci.yml", "push", time.Minute, onGitHub("lint"))
	w.wantStrays("example/new/ci.yml:lint x1")
	if v, _ := w.pods[0].store.watchState(t.Context()); !strings.Contains(v.Error, "502") {
		t.Fatal(v.Error)
	}
}

func TestWatchSkippedMatrixWithoutAName(t *testing.T) {
	w := newWatch(t)
	w.run("example/new", "ci.yml", "push", time.Hour, onGitHub("lint"))
	w.look()
	w.run("example/new", "ci.yml", "push", time.Minute, onOurs("lint"), fleet.RunJob{Name: "${{ matrix.target }}"})
	w.wantStrays("")
}

func TestWatchJobsNobodyServes(t *testing.T) {
	w := newWatch(t)
	job := func(name string, ago time.Duration, labels ...string) fleet.QueuedJob {
		return fleet.QueuedJob{Name: name, URL: "https://github.com/example/open/" + name, Labels: labels, Since: w.now.Add(-ago)}
	}
	got := func() string {
		w.look()
		v, err := w.pods[1].store.watchState(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, u := range v.Unserved {
			out = append(out, u.Repository+":"+u.Job)
		}
		return strings.Join(out, " ")
	}
	metrics := func() string {
		resp, err := http.Get(w.urls[0] + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		text, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	// Without such a job there is one series with 0, and only that one.
	const none = "\norchard_unserved_job_since_seconds 0\n"
	wantNone := func() {
		if text := metrics(); !strings.Contains(text, none) || strings.Contains(text, "orchard_unserved_job_since_seconds{") {
			t.Fatalf("not one series with 0:\n%s", text)
		}
	}
	if s := got(); s != "" {
		t.Fatal(s)
	}
	wantNone()
	waiting := fleet.Queue{Jobs: []fleet.QueuedJob{job("young", 9*time.Minute, "build"), job("stuck", 11*time.Minute, "self-hosted", "BUILD"),
		job("older", time.Hour, "build"), job("elsewhere", time.Hour, "ubuntu-latest"), job("mac", time.Hour, "self-hosted", "mac"),
		{Name: "no date", Labels: []string{"build"}}}, Complete: true}
	w.github.set(func() { w.github.queues = map[string]fleet.Queue{"example/open": waiting} })
	if s := got(); s != "example/open:stuck example/open:older" {
		t.Fatal(s)
	}
	text := metrics()
	want := fmt.Sprintf(`orchard_unserved_job_since_seconds{repository="example/open",ci_job="older",url="https://github.com/example/open/older"} %d`, w.now.Add(-time.Hour).Unix())
	if !strings.Contains(text, want) || strings.Contains(text, `ci_job="stuck"`) || strings.Contains(text, none) {
		t.Fatalf("not one series, for the oldest job:\n%s", text)
	}
	// A repository that is served has its place in the queue, not here.
	w.github.set(func() {
		w.github.queues = map[string]fleet.Queue{"example/open": {Complete: true}, "example/new": waiting, "example/app": waiting}
	})
	if s := got(); s != "" {
		t.Fatal(s)
	}
	wantNone()
	// Not readable, or not all of it: the watch says so and keeps what it knew.
	w.github.set(func() { w.github.queues["example/open"] = waiting })
	got()
	for problem, set := range map[string]func(){
		"down":                          func() { w.github.queueErr, w.github.queues["example/open"] = errors.New("down"), fleet.Queue{} },
		"more runs than one pass reads": func() { w.github.queueErr, w.github.queues["example/open"] = nil, fleet.Queue{} },
	} {
		w.github.set(set)
		if s := got(); s != "example/open:stuck example/open:older" {
			t.Fatal(problem, s)
		}
		if v, _ := w.pods[1].store.watchState(t.Context()); !strings.Contains(v.Error, "example/open: "+problem) {
			t.Fatalf("%+v", v)
		}
	}
}
