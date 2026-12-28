package fleet

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRunJobOnGitHub(t *testing.T) {
	for _, c := range []struct {
		job  RunJob
		want bool
	}{
		{RunJob{RunnerID: 5, Group: "GitHub Actions", Labels: []string{"ubuntu-24.04"}}, true},
		{RunJob{RunnerID: 5, Group: "Default", Labels: []string{"ubuntu-latest"}}, false}, // a runner of ours with that label
		{RunJob{Labels: []string{"macos-15"}}, true},
		{RunJob{Labels: []string{"Windows-latest"}}, true},
		{RunJob{Labels: []string{"self-hosted", "ubuntu-box"}}, false},
		{RunJob{Labels: []string{"build-set"}}, false},
		{RunJob{}, false}, // skipped
	} {
		if got := c.job.OnGitHub(); got != c.want {
			t.Errorf("%+v: %v", c.job, got)
		}
	}
	at := time.Now()
	for d, want := range map[time.Duration]float64{0: 1, time.Second: 1, 60 * time.Second: 1, 61 * time.Second: 2} {
		if got := (RunJob{RunnerID: 1, Started: at, Completed: at.Add(d)}).Minutes(); got != want {
			t.Errorf("%v: %v", d, got)
		}
	}
	if (Run{Path: ".github/workflows/ci.yml@refs/heads/main"}).Workflow() != "ci.yml" {
		t.Error("workflow")
	}
}

// The watch asks again every minute: an unchanged answer must be free, and its
// large answers must not push out those of the queue.
func TestRunAnswersAreCachedApart(t *testing.T) {
	free := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/gone.yml") {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("If-None-Match") != "" {
			free++
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"x"`)
		fmt.Fprint(w, `{"state":"active","workflow_runs":[],"jobs":[{"id":7}]}`)
	}))
	defer s.Close()
	g := NewGitHub(func() string { return "t" })
	g.Base = s.URL
	for range 2 {
		if _, err := g.Runs(t.Context(), "example/app", "", 1); err != nil {
			t.Fatal(err)
		}
		if jobs, err := g.RunJobs(t.Context(), "example/app", 5); err != nil || len(jobs) != 1 {
			t.Fatal(jobs, err)
		}
		if _, found, err := g.OneRun(t.Context(), "example/app", 5); err != nil || !found {
			t.Fatal(found, err)
		}
		if state, err := g.WorkflowState(t.Context(), "example/app", "ci.yml"); err != nil || state != "active" {
			t.Fatal(state, err)
		}
	}
	if free != 4 || len(g.answers.data) != 0 {
		t.Fatalf("%d unchanged answers, %d in the cache of the queue", free, len(g.answers.data))
	}
	if state, err := g.WorkflowState(t.Context(), "example/app", "gone.yml"); err != nil || state != "deleted" {
		t.Fatal(state, err)
	}
}
