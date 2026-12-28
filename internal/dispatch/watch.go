package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/akayami/runner-orchard/internal/fleet"
)

// The watch reports jobs of private repositories on GitHub's own machines that
// the dispatcher did not start. It never cancels anything. See docs/dispatch.md.

// Watch are its settings.
type Watch struct {
	// Since: earlier runs are ignored, and so are the minutes of earlier days.
	Since time.Time `json:"since"`
}

const (
	watchEvery = time.Minute
	watchBack  = 3 * 24 * time.Hour // runs older than this are not looked at
	watchPages = 5
	watchRuns  = 150 // runs whose jobs one pass reads at most
	// Minutes that the usage report may have more than the jobs we know.
	watchTolerance = 2
	usageWorkflow  = "(usage report)"
)

// Stray is a workflow with jobs on GitHub's machines.
type Stray struct {
	Repository string    `json:"repository"`
	Workflow   string    `json:"workflow"` // file name
	Event      string    `json:"event,omitempty"`
	Job        string    `json:"job"`     // the first one seen
	Machine    string    `json:"machine"` // the labels it asked for
	URL        string    `json:"url"`
	First      time.Time `json:"first"` // when that job was started
	LastURL    string    `json:"last_url"`
	Last       time.Time `json:"last"`
	Runs       int       `json:"runs"`
}

// WatchState is the watch as the status shows it.
type WatchState struct {
	Since time.Time  `json:"since"`
	OK    *time.Time `json:"ok,omitempty"` // the last complete pass
	Error string     `json:"error,omitempty"`
	// Strays stay until a later run of the workflow has no such job, or the
	// workflow is deleted or disabled.
	Strays []Stray `json:"strays"`
}

func (d *Dispatcher) watch(ctx context.Context) error {
	if d.config.Watch == nil {
		return nil
	}
	if n := d.github.Remaining(); n >= 0 && n < 1000 {
		return nil // finding queued jobs is more important; the age of OK tells
	}
	wait, err := d.store.PollTurn(ctx, "watch", watchEvery-5*time.Second)
	if err != nil || wait > 0 {
		return err
	}
	now, err := d.store.Now(ctx)
	if err != nil {
		return err
	}
	problems := []string{}
	note := func(what string, err error) {
		if err != nil {
			problems = append(problems, what+": "+err.Error())
		}
	}
	note("list of repositories", d.repos.Refresh(ctx))
	repos := d.repos.With(nil)
	left := watchRuns
	for _, repo := range repos {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		note(repo, d.watchRepository(ctx, repo, now, &left))
	}
	note("workflows", d.corrected(ctx, repos))
	if left <= 0 {
		problems = append(problems, "more runs than one pass reads")
	}
	if len(problems) > 0 {
		log.Printf("watch: %s", strings.Join(problems, "; "))
	}
	return d.store.watched(ctx, strings.Join(problems, "; "), now)
}

// watchRepository reads the jobs of every run that changed since the last pass.
func (d *Dispatcher) watchRepository(ctx context.Context, repo string, now time.Time, left *int) error {
	oldest := now.Add(-watchBack)
	if since := d.config.Watch.Since; since.After(oldest) {
		oldest = since
	}
	todo := []fleet.Run{}
	for page := 1; page <= watchPages; page++ {
		runs, err := d.github.Runs(ctx, repo, page)
		if err != nil {
			return err
		}
		done, err := d.store.runsDone(ctx, runs)
		if err != nil {
			return err
		}
		more := len(runs) > 0
		for _, r := range runs {
			switch {
			case r.Created.Before(oldest):
				more = false
			case !done[r.ID]:
				todo = append(todo, r)
			}
		}
		// A page with nothing new ends the search.
		if !more || len(runs) < 20 || len(done) == len(runs) {
			break
		}
	}
	slices.Reverse(todo) // oldest first: a later run may correct an earlier one
	for _, r := range todo {
		if *left--; *left < 0 {
			return nil
		}
		jobs, err := d.github.RunJobs(ctx, repo, r.ID)
		if err != nil {
			return err
		}
		if err := d.store.saveRun(ctx, repo, r, jobs, d.config.Hosted); err != nil {
			return err
		}
	}
	return nil
}

// corrected removes the strays whose workflow or repository is gone.
func (d *Dispatcher) corrected(ctx context.Context, repos []string) error {
	list, err := d.store.strays(ctx)
	if err != nil {
		return err
	}
	for _, s := range list {
		gone := d.repos.Known() && !slices.Contains(repos, s.Repository)
		if !gone && s.Workflow != usageWorkflow {
			state, e := d.github.WorkflowState(ctx, s.Repository, s.Workflow)
			err = errors.Join(err, e)
			gone = state == "deleted" || strings.HasPrefix(state, "disabled")
		}
		if gone {
			err = errors.Join(err, d.store.dropStray(ctx, s))
		}
	}
	return err
}

// checkUsage compares the usage report with the jobs the watch knows. Minutes
// that none of them explains are a stray of their own.
func (d *Dispatcher) checkUsage(ctx context.Context, u fleet.Usage, now time.Time) error {
	if d.config.Watch == nil {
		return nil
	}
	today := now.UTC().Truncate(24 * time.Hour)
	from := today.Add(-24 * time.Hour)
	if from.Before(d.config.Watch.Since) {
		from = today
	}
	var errs error
	for _, r := range u.Repositories {
		name := d.config.Organization + "/" + r.Name
		if !d.repos.Private(name) {
			continue
		}
		minutes := r.TodayMinutes
		if from.Before(today) {
			minutes += r.YesterdayMinutes
		}
		known, err := d.store.knownMinutes(ctx, name, from)
		if err != nil {
			return err
		}
		s := Stray{Repository: name, Workflow: usageWorkflow}
		if over := minutes - known; over > watchTolerance && !from.Before(d.config.Watch.Since) {
			s.Job = fmt.Sprintf("%.0f minutes that no known job explains", over)
			s.URL, s.First = "https://github.com/"+name+"/actions", now
			errs = errors.Join(errs, d.store.addStray(ctx, d.store.pool, s))
		} else {
			errs = errors.Join(errs, d.store.dropStray(ctx, s))
		}
	}
	return errs
}

// runsDone tells which runs were read after they had ended.
func (s *Store) runsDone(ctx context.Context, runs []fleet.Run) (map[int64]bool, error) {
	ids, attempts := make([]int64, len(runs)), make([]int32, len(runs))
	for i, r := range runs {
		ids[i], attempts[i] = r.ID, int32(r.Attempt)
	}
	rows, err := s.pool.Query(ctx, `SELECT w.run_id FROM watched_runs w JOIN unnest($1::bigint[], $2::int[]) AS r(id, attempt)
		ON w.run_id = r.id AND w.attempt = r.attempt`, ids, attempts)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	out := map[int64]bool{}
	for _, id := range list {
		out[id] = true
	}
	return out, err
}

// saveRun records a run's jobs on GitHub's machines, and what they mean for the
// strays.
func (s *Store) saveRun(ctx context.Context, repo string, r fleet.Run, jobs []fleet.RunJob, hosted *Hosted) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		ours, err := startedByUs(ctx, tx, repo, r, hosted)
		if err != nil {
			return err
		}
		var stray *Stray
		names := map[string]bool{} // job -> its labels are known and not GitHub's
		for _, j := range jobs {
			if !j.OnGitHub() {
				names[j.Name] = len(j.Labels) > 0
				continue
			}
			names[j.Name] = false
			at := j.Started
			if at.IsZero() {
				at = j.Created
			}
			if _, err := tx.Exec(ctx, `INSERT INTO github_jobs (job_id, repository, started, minutes, ours) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (job_id) DO UPDATE SET started = excluded.started, minutes = excluded.minutes`, j.ID, repo, at, j.Minutes(), ours); err != nil {
				return err
			}
			if !ours && stray == nil {
				stray = &Stray{Repository: repo, Workflow: r.Workflow(), Event: r.Event, Job: j.Name,
					Machine: strings.Join(j.Labels, ", "), URL: j.URL, First: at}
			}
		}
		switch {
		case stray != nil:
			err = s.addStray(ctx, tx, *stray)
		case r.Status == "completed" && (r.Conclusion == "success" || r.Conclusion == "failure"):
			// Clean, and later than the stray. A skipped job shows no labels, so it
			// proves nothing.
			unproven := []string{}
			for name, clean := range names {
				if !clean {
					unproven = append(unproven, name)
				}
			}
			_, err = tx.Exec(ctx, `DELETE FROM strays WHERE repository = $1 AND workflow = $2 AND event = $3 AND last < $4 AND NOT jobs && $5`,
				repo, r.Workflow(), r.Event, r.Created, unproven)
		}
		if err == nil && r.Status == "completed" {
			_, err = tx.Exec(ctx, `INSERT INTO watched_runs VALUES ($1, $2, clock_timestamp())
				ON CONFLICT (run_id) DO UPDATE SET attempt = excluded.attempt, at = excluded.at`, r.ID, r.Attempt)
		}
		return err
	})
}

// startedByUs says whether the dispatcher started this run of its own workflow.
// The run's title must contain the runner's name. Each dispatch counts for one
// run, and only for its first attempt, so a copy or a re-run by hand is a stray.
func startedByUs(ctx context.Context, tx pgx.Tx, repo string, r fleet.Run, hosted *Hosted) (bool, error) {
	if hosted == nil || r.Attempt != 1 || r.Event != "workflow_dispatch" || r.Workflow() != hosted.Workflow {
		return false, nil
	}
	tag, err := tx.Exec(ctx, `UPDATE dispatches SET github_run = $1 WHERE id = (SELECT id FROM dispatches
		WHERE runner_name = ANY($2) AND lower(repository) = lower($3) AND claimed_at BETWEEN $4::timestamptz - interval '10 minutes' AND $4::timestamptz + interval '2 minutes'
			AND (github_run IS NULL OR github_run = $1) LIMIT 1)`, r.ID, strings.Fields(r.Title), repo, r.Created)
	return tag.RowsAffected() == 1, err
}

// execer is the pool or a transaction.
type execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func (s *Store) addStray(ctx context.Context, q execer, x Stray) error {
	_, err := q.Exec(ctx, `INSERT INTO strays (repository, workflow, event, job, machine, url, first, last_url, last, runs, jobs)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $6, $7, 1, ARRAY[$4])
		ON CONFLICT (repository, workflow, event) DO UPDATE SET last_url = excluded.last_url, last = excluded.last,
			runs = strays.runs + (strays.last_url <> excluded.last_url)::int,
			jobs = CASE WHEN excluded.job = ANY(strays.jobs) OR cardinality(strays.jobs) >= 50 OR strays.workflow = $8 THEN strays.jobs ELSE strays.jobs || excluded.jobs END
		WHERE strays.last <= excluded.last`,
		x.Repository, x.Workflow, x.Event, x.Job, x.Machine, x.URL, x.First, usageWorkflow)
	return err
}

func (s *Store) dropStray(ctx context.Context, x Stray) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM strays WHERE repository = $1 AND workflow = $2 AND event = $3`, x.Repository, x.Workflow, x.Event)
	return err
}

func (s *Store) strays(ctx context.Context) ([]Stray, error) {
	rows, err := s.pool.Query(ctx, `SELECT repository, workflow, event, job, machine, url, first, last_url, last, runs FROM strays ORDER BY last DESC, repository, workflow`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Stray])
}

func (s *Store) knownMinutes(ctx context.Context, repo string, from time.Time) (minutes float64, err error) {
	// A job that began before midnight may be counted for the next day.
	err = s.pool.QueryRow(ctx, `SELECT coalesce(sum(minutes), 0) FROM github_jobs WHERE repository = $1 AND started >= $2::timestamptz - interval '6 hours'`, repo, from).Scan(&minutes)
	return minutes, err
}

func (s *Store) watched(ctx context.Context, problem string, at time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO watch_state VALUES (true, CASE WHEN $1 = '' THEN $2::timestamptz END, $1)
		ON CONFLICT (one) DO UPDATE SET ok = coalesce(excluded.ok, watch_state.ok), problem = excluded.problem`, problem, at)
	return err
}

// watchState is nil when the watch is off.
func (s *Store) watchState(ctx context.Context) (*WatchState, error) {
	if s.watch == nil {
		return nil, nil
	}
	v := &WatchState{Since: s.watch.Since}
	err := s.pool.QueryRow(ctx, `SELECT ok, problem FROM watch_state`).Scan(&v.OK, &v.Error)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	v.Strays, err = s.strays(ctx)
	return v, err
}
