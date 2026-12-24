package fleet

import (
	"errors"
	"testing"
	"time"
)

func busyRunner() Runner {
	return Runner{Scope: "orgs/example", ID: 7, Name: "mac-1", OS: "darwin", Status: "online", Busy: true,
		Labels: []string{"orchard-managed", "apple-build"}}
}

func jobSource(now time.Time, repo string, runnerID int64, status string) (string, []Job) {
	return "jobs/" + repo, []Job{{ID: 20, RunID: 10, Attempt: 1, Repo: repo, Name: "Build", Status: status,
		RunnerID: runnerID, Branch: "main", URL: "https://github.com/" + repo + "/actions/runs/10",
		Started: now.Add(-5 * time.Minute).Format(time.RFC3339)}}
}

func TestSnapshotAttachesJob(t *testing.T) {
	now := time.Now()
	s := New()
	s.SetClock(func() time.Time { return now })
	key, job := jobSource(now, "example/app", 7, "in_progress")
	s.Update("orgs/example", []Runner{busyRunner()}, nil, nil)
	s.Update(key, nil, job, nil)
	v := s.Snapshot()
	r := v.Runners[0]
	if r.Job == nil || r.Job.Repository != "example/app" || r.Job.Branch != "main" || r.JobUnknown != "" {
		t.Fatal("job not attached:", r)
	}
	// A job of another organization with the same runner id never matches.
	s2 := New()
	s2.SetClock(func() time.Time { return now })
	s2.Update("orgs/example", []Runner{busyRunner()}, nil, nil)
	otherKey, otherJob := jobSource(now, "other/app", 7, "in_progress")
	s2.Update(otherKey, nil, otherJob, nil)
	if r := s2.Snapshot().Runners[0]; r.Job != nil || r.JobUnknown != "not-watched" {
		t.Fatal("cross-org job attached:", r)
	}
	// A stale source means the job is pending, not missing.
	s3 := New()
	s3.SetClock(func() time.Time { return now })
	s3.Update("orgs/example", []Runner{busyRunner()}, nil, nil)
	s3.Update(key, nil, job, nil)
	now = now.Add(91 * time.Second)
	if r := s3.Snapshot().Runners[0]; r.Job != nil || r.JobUnknown != "pending" {
		t.Fatal("stale source not pending:", r)
	}
	// A runner that is not busy never gets a job.
	s4 := New()
	s4.SetClock(func() time.Time { return now })
	idle := busyRunner()
	idle.Busy = false
	s4.Update("orgs/example", []Runner{idle}, nil, nil)
	s4.Update(key, nil, job, nil)
	if r := s4.Snapshot().Runners[0]; r.Job != nil || r.JobUnknown != "" {
		t.Fatal("idle runner got a job:", r)
	}
	// Busy for less than 90 s without a matching job is pending; after that,
	// not watched. The organization is watched (a fresh source exists) but the
	// job belongs to another runner.
	s5 := New()
	fresh := time.Now()
	s5.SetClock(func() time.Time { return fresh })
	s5.Update("orgs/example", []Runner{busyRunner()}, nil, nil)
	_, other := jobSource(fresh, "example/app", 8, "in_progress")
	s5.Update("jobs/example/app", nil, other, nil)
	if r := s5.Snapshot().Runners[0]; r.JobUnknown != "pending" {
		t.Fatal("recently busy not pending:", r)
	}
	fresh = fresh.Add(91 * time.Second)
	s5.Update("jobs/example/app", nil, other, nil)
	if r := s5.Snapshot().Runners[0]; r.JobUnknown != "not-watched" {
		t.Fatal("long busy not not-watched:", r)
	}
}

func TestOffByGate(t *testing.T) {
	now := time.Now()
	host := Host{Report: Report{Schema: 1, ID: "h", Name: "H", OS: "linux", Arch: "x64", Cores: 4,
		Slots: &SlotsReport{Gate: &SlotSource{Available: true, AgeSeconds: 10, Slots: map[string]SlotState{
			"builder-1": {State: "stopped", Wanted: "offline", Runner: &RunnerRef{Scope: "orgs/example", ID: 7}},
		}}}}, Received: now}
	r := busyRunner()
	r.Busy = false
	source := Source{Updated: &now}
	// GitHub still shows the runner online, but the gate switched it off.
	if got := availability(r, host, source, now); got != "off-by-gate" {
		t.Fatal("gate-off runner not off-by-gate:", got)
	}
	// A busy runner is never off-by-gate.
	busy := busyRunner()
	if got := availability(busy, host, source, now); got == "off-by-gate" {
		t.Fatal("busy runner reported off-by-gate")
	}
	ref := &RunnerRef{Scope: "orgs/example", ID: 7}
	for _, c := range []struct {
		slot SlotState
		age  float64
		off  bool
	}{
		{SlotState{State: "stopped", Wanted: "offline", Runner: ref}, 10, true},
		{SlotState{State: "stopped", Runner: ref}, 10, true}, // left off until the other slots are quiet
		{SlotState{State: "unknown", Wanted: "offline", Runner: ref}, 10, true},
		{SlotState{State: "unknown", Runner: ref}, 10, false},
		{SlotState{State: "stopped", Wanted: "online", Runner: ref}, 10, false},
		{SlotState{State: "idle", Wanted: "offline", Runner: ref}, 10, false},
		{SlotState{State: "stopped", Wanted: "offline"}, 10, false},
		{SlotState{State: "stopped", Wanted: "offline", Runner: ref}, 91, false},
	} {
		host.Slots.Gate.Slots["builder-1"], host.Slots.Gate.AgeSeconds = c.slot, c.age
		if got := availability(r, host, source, now); (got == "off-by-gate") != c.off {
			t.Errorf("%+v age %v: %s", c.slot, c.age, got)
		}
	}
	host.Slots.Gate.AgeSeconds, host.Received = 1, now.Add(-time.Minute)
	host.Slots.Gate.Slots["builder-1"] = SlotState{State: "stopped", Wanted: "offline", Runner: ref}
	if got := availability(r, host, source, now); got != "unknown" {
		t.Error("stale host:", got)
	}
}

func TestJobOfARepositoryThatNeverAnswered(t *testing.T) {
	s := New()
	s.Update("orgs/example", []Runner{busyRunner()}, nil, nil)
	now := time.Now().Add(80 * time.Second)
	s.Update("jobs/Example/app", nil, nil, errors.New("unavailable"))
	s.SetClock(func() time.Time { return now })
	if r := s.Snapshot().Runners[0]; r.JobUnknown != "pending" {
		t.Error(r.JobUnknown)
	}
	// Another spelling of the organization still matches.
	s.Update("jobs/Example/app", nil, []Job{{Repo: "Example/app", Name: "test", Status: "in_progress", RunnerID: busyRunner().ID, Started: "2030-01-01T00:00:00Z"}}, nil)
	if r := s.Snapshot().Runners[0]; r.Job == nil || r.JobUnknown != "" {
		t.Error(r)
	}
}
