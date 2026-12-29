package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/akayami/runner-orchard/internal/fleet"
	"github.com/akayami/runner-orchard/internal/version"
)

// What the status shows the console's "Dispatch" view. It holds no token hashes
// and no claim data.

type View struct {
	Now       time.Time  `json:"now"`     // database time, for ages
	Version   string     `json:"version"` // of the dispatcher that answers
	Revision  int64      `json:"revision"`
	Tiers     []Tier     `json:"tiers"`
	PlanHosts []ViewHost `json:"plan_hosts"`
	// What the labels (in lower case) of the plan mean, where the configuration says so.
	LabelNotes map[string]string `json:"label_notes,omitempty"`
	// Queued jobs that no runner is on its way to, longest waiting first, at most
	// 100 of QueuedTotal. QueueObserved is nil before the first poll.
	QueuedJobs    []ViewQueued      `json:"queued_jobs"`
	QueuedTotal   int               `json:"queued_total"`
	QueueObserved *time.Time        `json:"queue_observed,omitempty"`
	QueueErrors   map[string]string `json:"queue_errors,omitempty"`
	History       []Entry           `json:"history"` // ended dispatches, newest first
	// Watch is nil when nobody looks for jobs on GitHub's own machines.
	Watch *WatchState `json:"watch,omitempty"`
}

type ViewHost struct {
	Name  string     `json:"name"`
	Kind  string     `json:"kind"`
	Ready bool       `json:"ready"`
	Seen  *time.Time `json:"seen,omitempty"`
	Slots []ViewSlot `json:"slots"`
	// Hosted is set for the github host.
	Hosted *HostedState `json:"hosted,omitempty"`
}

// ViewSlot states.
const (
	SlotFree        = "free"
	SlotStarting    = "starting"
	SlotBusy        = "busy"
	SlotUnavailable = "unavailable"
)

type ViewSlot struct {
	Name   string   `json:"name"`
	Labels []string `json:"labels"`
	State  string   `json:"state"`
	Reason string   `json:"reason,omitempty"` // why unavailable
	Job    *Entry   `json:"job,omitempty"`
}

type ViewQueued struct {
	ID         int64     `json:"id"`
	Repository string    `json:"repository"`
	Name       string    `json:"name"`
	Title      string    `json:"title,omitempty"`
	Labels     []string  `json:"labels"`
	Since      time.Time `json:"since"`
	Fork       bool      `json:"fork,omitempty"`
	Private    bool      `json:"private,omitempty"`
	Reason     string    `json:"reason,omitempty"` // what it waits for
}

// Entry is a dispatch with the job its runner really had. Without Confirmed, no
// poll saw that job and the fields describe the job the runner was started for.
type Entry struct {
	ID         int64      `json:"id"`
	Repository string     `json:"repository"`
	Name       string     `json:"name"`
	Title      string     `json:"title,omitempty"` // of the run; needs Confirmed
	URL        string     `json:"url,omitempty"`
	Host       string     `json:"host"`
	Slot       string     `json:"slot"`
	State      State      `json:"state"`
	Reason     string     `json:"reason,omitempty"`
	Conclusion string     `json:"conclusion,omitempty"`
	Confirmed  bool       `json:"confirmed"`
	Wait       *float64   `json:"wait_seconds,omitempty"`
	Duration   *float64   `json:"duration_seconds,omitempty"`
	Started    *time.Time `json:"started,omitempty"`
	Ended      *time.Time `json:"ended,omitempty"`
}

const maxQueued = 100

func (s *Store) entries(ctx context.Context, where string) ([]Entry, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, coalesce(run_repository, repository), coalesce(run_job_name, job_name), coalesce(run_title, ''), coalesce(run_url, ''),
		host, slot, state, reason, coalesce(conclusion, ''), run_job_id IS NOT NULL,
		extract(epoch FROM coalesce(run_started_at, running_at) - coalesce(run_queued_at,
			CASE WHEN run_job_id IS NULL THEN (SELECT first_seen FROM jobs WHERE jobs.job_id = d.job_id) END))::float8,
		CASE WHEN ended IS NOT NULL THEN extract(epoch FROM coalesce(run_completed_at, ended) - coalesce(run_started_at, running_at))::float8 END,
		coalesce(run_started_at, running_at), ended FROM dispatches d `+where)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Entry])
	// GitHub's clock and ours differ a little.
	for _, e := range out {
		for _, v := range []*float64{e.Wait, e.Duration} {
			if v != nil {
				*v = max(*v, 0)
			}
		}
	}
	return out, err
}

// Ran records which job each runner has or had, and the result of a finished one.
func (s *Store) Ran(ctx context.Context, jobs []fleet.RunningJob) error {
	at := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	for _, j := range jobs {
		if _, err := s.pool.Exec(ctx, `UPDATE dispatches SET run_job_id = $2, run_repository = $3, run_job_name = $4, run_url = $5, run_queued_at = $6, run_started_at = $7,
			conclusion = nullif($8, ''), run_completed_at = $9, run_title = nullif($10, '')
			WHERE runner_id = $1 AND runner_id > 0 AND (run_job_id IS DISTINCT FROM $2 OR coalesce(conclusion, '') = '' AND $8 <> '')`,
			j.RunnerID, j.ID, j.Repository, j.Name, j.URL, at(j.Created), at(j.Started), j.Conclusion, at(j.Completed), j.Title); err != nil {
			return err
		}
	}
	return nil
}

type unresolved struct {
	ID         int64
	Repository string
	JobID      int64
	RunnerID   int64 // set when no poll saw the job; JobID is then the one it was started for
}

// Unresolved lists ended dispatches whose job result is not known. Each look
// doubles the wait for the next, and there are at most 8; for a job that no poll
// saw at most 3, after the polls had a minute to see it.
func (s *Store) Unresolved(ctx context.Context) ([]unresolved, error) {
	rows, err := s.pool.Query(ctx, `UPDATE dispatches SET result_tries = result_tries + 1,
		result_check = clock_timestamp() + interval '30 seconds' * power(2, result_tries)
		WHERE id IN (SELECT id FROM dispatches WHERE conclusion IS NULL AND result_check <= clock_timestamp()
			AND (run_job_id IS NOT NULL AND result_tries < 8 AND ended < clock_timestamp() - interval '10 seconds'
				OR run_job_id IS NULL AND result_tries < 3 AND state = 'done' AND runner_id > 0
				AND ended BETWEEN clock_timestamp() - interval '7 days' AND clock_timestamp() - interval '1 minute')
			ORDER BY result_check, id LIMIT 5 FOR UPDATE SKIP LOCKED)
		RETURNING id, coalesce(run_repository, repository), coalesce(run_job_id, job_id), CASE WHEN run_job_id IS NULL THEN runner_id ELSE 0 END`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[unresolved])
}

// SetResult stores a completed job; an empty result means GitHub has no record.
func (s *Store) SetResult(ctx context.Context, id int64, j fleet.JobResult) error {
	var completed *time.Time
	if !j.Completed.IsZero() {
		completed = &j.Completed
	}
	_, err := s.pool.Exec(ctx, `UPDATE dispatches SET conclusion = $2, run_completed_at = $3 WHERE id = $1 AND conclusion IS NULL`, id, j.Conclusion, completed)
	return err
}

// SaveQueue stores what a poll saw. A stored time well in the future means that
// the database clock was set back.
func (s *Store) SaveQueue(ctx context.Context, plan string, jobs []Job, errs map[string]string, observed time.Time) error {
	list := make([]ViewQueued, len(jobs))
	for i, j := range jobs {
		list[i] = ViewQueued{ID: j.ID, Repository: j.Repository, Name: j.Name, Title: j.Title, Labels: j.Labels, Since: j.FirstSeen, Fork: j.Fork, Private: j.Private}
	}
	slices.SortStableFunc(list, func(a, b ViewQueued) int { return a.Since.Compare(b.Since) })
	total := len(list)
	_, err := s.pool.Exec(ctx, `INSERT INTO queue VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (plan) DO UPDATE SET observed = excluded.observed, total = excluded.total, jobs = excluded.jobs, errors = excluded.errors
		WHERE queue.observed < excluded.observed OR queue.observed > excluded.observed + interval '1 minute'`,
		plan, observed, total, list[:min(total, maxQueued)], errs)
	return err
}

// View describes the plan's hosts and slots, the queue and the history.
func (s *Store) View(ctx context.Context, plan Plan) (v View, err error) {
	v = View{Version: version.String(), Revision: plan.Revision, Tiers: plan.Tiers, PlanHosts: []ViewHost{}, QueuedJobs: []ViewQueued{}, History: []Entry{}, LabelNotes: map[string]string{}}
	if v.Now, err = s.Now(ctx); err != nil {
		return v, err
	}
	if v.Watch, err = s.watchState(ctx); err != nil {
		return v, err
	}
	var queued []ViewQueued
	var observed time.Time
	err = s.pool.QueryRow(ctx, `SELECT observed, total, jobs, errors FROM queue WHERE plan = $1`, plan.Name).Scan(&observed, &v.QueuedTotal, &queued, &v.QueueErrors)
	if err == nil {
		v.QueueObserved = &observed
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return v, err
	}
	active, err := s.entries(ctx, `WHERE ended IS NULL ORDER BY id`)
	if err != nil {
		return v, err
	}
	history, err := s.entries(ctx, `WHERE ended IS NOT NULL ORDER BY ended DESC, id DESC LIMIT 50`)
	if err != nil {
		return v, err
	}
	v.History = append(v.History, history...)
	// A job with a runner on its way no longer waits in the list.
	rows, err := s.pool.Query(ctx, `SELECT job_id FROM dispatches WHERE state IN ('reserved', 'claimed')`)
	if err != nil {
		return v, err
	}
	coming, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return v, err
	}
	in := Input{Plan: plan, Hosts: map[string]HostStatus{}, Now: v.Now}
	if err := loadHosts(ctx, s.pool, &in); err != nil {
		return v, err
	}
	if err := loadLastEnded(ctx, s.pool, &in); err != nil {
		return v, err
	}
	var hosted HostedState
	if h := plan.hosted(); h != nil {
		if hosted, err = s.hostedState(ctx, s.pool, h.Name, v.Now); err != nil {
			return v, err
		}
		in.Hosted = hosted.room
	}
	for _, q := range queued {
		q.Reason = in.why(Job{Repository: q.Repository, Labels: q.Labels, Fork: q.Fork, Private: q.Private, FirstSeen: q.Since})
		if slices.Contains(coming, q.ID) {
			v.QueuedTotal--
		} else {
			v.QueuedJobs = append(v.QueuedJobs, q)
		}
	}
	rows, err = s.pool.Query(ctx, `SELECT host, ready, seen, free_slots, coalesce(reported, '{}') FROM hosts`)
	if err != nil {
		return v, err
	}
	type report struct {
		ready          bool
		seen           time.Time
		free, reported []string
	}
	reports := map[string]report{}
	var name string
	var r report
	if _, err := pgx.ForEachRow(rows, []any{&name, &r.ready, &r.seen, &r.free, &r.reported}, func() error {
		reports[name] = r
		r = report{}
		return nil
	}); err != nil {
		return v, err
	}
	notes := s.notes // s is a slot below
	for _, h := range plan.Hosts {
		last, known := reports[h.Name]
		live := known && v.Now.Sub(last.seen) <= HostFresh
		out := ViewHost{Name: h.Name, Kind: h.Kind, Ready: h.Kind == KindKubernetes || live && last.ready, Slots: []ViewSlot{}}
		if known {
			out.Seen = &last.seen
		}
		if h.Kind == KindGitHub {
			out.Hosted, out.Ready = &hosted, in.Hosted > 0
		}
		jobs, others, exclusive := map[string]*Entry{}, false, false
		for i := range active {
			if active[i].Host == h.Name {
				jobs[active[i].Slot] = &active[i]
			}
		}
		for _, s := range h.Slots {
			// As in the scheduler, a slot the agent does not call free is taken.
			if jobs[s.Name] != nil || h.Kind == KindAgent && live && !slices.Contains(last.free, s.Name) {
				exclusive, others = exclusive || s.Exclusive, others || !s.Exclusive
			}
		}
		for _, s := range h.Slots {
			for _, label := range s.Labels {
				key := strings.ToLower(label)
				if text := notes[key]; text != "" {
					v.LabelNotes[key] = text
				}
			}
			slot := ViewSlot{Name: s.Name, Labels: s.Labels, State: SlotUnavailable, Job: jobs[s.Name]}
			switch {
			case slot.Job != nil && slot.Job.State == Running:
				slot.State = SlotBusy
			case slot.Job != nil:
				slot.State = SlotStarting
			case h.Kind == KindAgent && !live:
				slot.Reason = "agent not connected"
			case h.Kind == KindAgent && !last.ready:
				slot.Reason = "host not accepting new jobs (desktop in use or drained)"
			case h.Kind == KindAgent && !slices.Contains(last.free, s.Name) && len(last.reported) > 0 && !slices.Contains(last.reported, s.Name):
				slot.Reason = "not reported by the agent"
			case h.Kind == KindAgent && !slices.Contains(last.free, s.Name):
				slot.Reason = "slot in use by something else"
			case h.Kind == KindGitHub && !out.Ready:
				slot.Reason = out.Hosted.State + ": " + out.Hosted.Reason
			case exclusive:
				slot.Reason = "the exclusive slot is in use"
			case s.Exclusive && (others || !in.exclusiveIdle(h, s.Name, nil)):
				slot.Reason = "waits until the host is idle"
			default:
				slot.State = SlotFree
			}
			out.Slots = append(out.Slots, slot)
		}
		v.PlanHosts = append(v.PlanHosts, out)
	}
	return v, nil
}
