package fleet

import (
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
