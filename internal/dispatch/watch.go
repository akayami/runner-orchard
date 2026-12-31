package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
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
	// Allowed workflows may use GitHub's machines on purpose: "owner/repository/file.yml".
	// Only runs started by hand or by another workflow, on the branch main. Their
	// minutes count like all others.
	Allowed []string `json:"allowed,omitempty"`
}

func (w *Watch) validate() error {
	if w.Since.IsZero() {
		return fmt.Errorf("github_machines_watch needs since")
	}
	for _, a := range w.Allowed {
		repo, file := path.Split(a)
		if repo = strings.TrimSuffix(repo, "/"); !fleet.ValidScope("repos/"+repo) || !workflowRe.MatchString(file) {
			return fmt.Errorf("github_machines_watch: allowed needs owner/repository/file.yml")
		}
	}
	return nil
}

// allows says whether this run may use GitHub's machines. The branch matters: on
// another one the file may say anything.
func (w *Watch) allows(repo string, r fleet.Run) bool {
	return r.Event == "workflow_dispatch" && r.Branch == "main" &&
		slices.ContainsFunc(w.Allowed, func(a string) bool {
			in, file := path.Split(a)
			return file == r.Workflow() && strings.EqualFold(in, repo+"/")
		})
}

const (
	watchEvery = time.Minute
	watchBack  = 3 * 24 * time.Hour // runs older than this are not looked at
	watchPages = 5
	// A stray of a workflow without a file is dropped when it did not come back.
	watchForget = 14 * 24 * time.Hour
	watchRuns   = 150 // runs whose jobs one pass reads at most
	// Minutes that the usage report may have more than the jobs we know.
	watchTolerance = 2
	// A job waits so long before it is reported as not served.
	unservedAfter = 10 * time.Minute
	// A new run of the dispatcher's own workflow may not have its title yet, by
	// which it is known. So long it is read again before it counts as a stray.
	titleAfter    = 2 * time.Minute
	usageWorkflow = "(usage report)"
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
	// Jobs that wait for our runners in repositories that are not served.
	Unserved []Unserved `json:"unserved"`
}

// Unserved is a job that waits for labels of ours where we take no jobs.
type Unserved struct {
	Repository string    `json:"repository"`
	Job        string    `json:"job"`
	URL        string    `json:"url"`
	Since      time.Time `json:"since"`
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
	note("workflows", d.corrected(ctx, repos, now))
	note("repositories not served", d.unserved(ctx, now))
	if left < 0 {
		problems = append(problems, "more runs than one pass reads")
	}
	if len(problems) > 0 {
		log.Printf("watch: %s", strings.Join(problems, "; "))
	}
	return d.store.watched(ctx, strings.Join(problems, "; "), false, now)
}

// unserved looks for waiting jobs with our labels where nobody will take them.
func (d *Dispatcher) unserved(ctx context.Context, now time.Time) error {
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	if err != nil {
		return err
	}
	last, err := d.store.watchState(ctx)
	if err != nil {
		return err
	}
	var errs error
	list := []Unserved{}
	for _, repo := range d.repos.Without(d.config.Repositories) {
		var q fleet.Queue
		err := errors.New("too few requests left")
		if n := d.github.Remaining(); n < 0 || n >= 1000 {
			q, err = d.github.Queue(ctx, repo)
			err = errors.Join(err, q.Problem)
		}
		if err == nil && !q.Complete {
			err = errors.New("more runs than one pass reads")
		}
		if err != nil { // what was known before may still be so
			errs = errors.Join(errs, fmt.Errorf("%s: %w", repo, err))
			for _, u := range last.Unserved {
				if u.Repository == repo {
					list = append(list, u)
				}
			}
			continue
		}
		for _, j := range q.Jobs {
			if !j.Since.IsZero() && now.Sub(j.Since) >= unservedAfter && plan.hasLabels(j.Labels) {
				list = append(list, Unserved{Repository: repo, Job: j.Name, URL: j.URL, Since: j.Since})
			}
		}
	}
	return errors.Join(errs, d.store.saveUnserved(ctx, list))
}

// watchRepository reads the jobs of every run that is new or was not over at the
// last pass. One that cannot be read is tried again and does not stop the others.
func (d *Dispatcher) watchRepository(ctx context.Context, repo string, now time.Time, left *int) error {
	oldest := now.Add(-watchBack)
	if since := d.config.Watch.Since; since.After(oldest) {
		oldest = since
	}
	var errs error
	todo, listed := []fleet.Run{}, map[int64]bool{}
	add := func(runs []fleet.Run) (known int, err error) {
		seen, err := d.store.seenRuns(ctx, runs)
		for _, r := range runs {
			done, there := seen[r.ID]
			// Dependabot's own runs use no minutes.
			ignored := r.Created.Before(oldest) || strings.HasPrefix(r.Path, "dynamic/dependabot/")
			if there || ignored {
				known++
			}
			if !done && !ignored && !listed[r.ID] {
				todo = append(todo, r)
			}
			listed[r.ID] = true
		}
		return known, err
	}
	for page := 1; page <= watchPages; page++ {
		runs, err := d.github.Runs(ctx, repo, "", page)
		if err != nil {
			return err
		}
		known, err := add(runs)
		if err != nil {
			return err
		}
		if len(runs) < 20 || known == len(runs) || runs[len(runs)-1].Created.Before(oldest) {
			break
		}
	}
	// A run started again keeps its old place in the list.
	again, err := d.github.Runs(ctx, repo, "in_progress", 1)
	if err != nil {
		return err
	}
	if _, err := add(again); err != nil {
		return err
	}
	open, err := d.store.openRuns(ctx, repo)
	if err != nil {
		return err
	}
	for _, id := range open {
		if listed[id] {
			continue
		}
		r, found, err := d.github.OneRun(ctx, repo, id)
		if err != nil { // the others can still be read
			errs = errors.Join(errs, err)
			continue
		}
		if !found {
			r = fleet.Run{ID: id, Status: "completed"}
			if err := d.store.sawRun(ctx, d.store.pool, repo, r); err != nil {
				return err
			}
			continue
		}
		todo = append(todo, r)
	}
	// Oldest first: a later run may correct an earlier one.
	slices.SortFunc(todo, func(a, b fleet.Run) int { return a.Created.Compare(b.Created) })
	for _, r := range todo {
		var err error
		*left--
		if *left >= 0 {
			var jobs []fleet.RunJob
			if jobs, err = d.github.RunJobs(ctx, repo, r.ID); err == nil {
				err = d.store.saveRun(ctx, repo, r, jobs, d.config.Hosted, now)
			}
		}
		if err != nil || *left < 0 { // remember it: it may leave the first page
			r.Status = "unread"
			err = errors.Join(err, d.store.sawRun(ctx, d.store.pool, repo, r))
		}
		errs = errors.Join(errs, err)
	}
	return errs
}

// corrected removes the strays whose workflow or repository is gone.
func (d *Dispatcher) corrected(ctx context.Context, repos []string, now time.Time) error {
	list, err := d.store.strays(ctx)
	if err != nil {
		return err
	}
	for _, s := range list {
		gone := d.repos.Known() && !slices.Contains(repos, s.Repository)
		if strings.HasPrefix(s.Workflow, "dynamic/") { // it has no file and no state
			gone = gone || now.Sub(s.Last) > watchForget
		} else if !gone && s.Workflow != usageWorkflow {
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
	if from.Before(d.config.Watch.Since) {
		return nil // the watch did not see the whole day
	}
	if !d.repos.Known() {
		return errors.New("the list of repositories is not known")
	}
	still := []string{}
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
		if over := minutes - known; over > watchTolerance {
			still = append(still, name)
			if err := d.store.addStray(ctx, d.store.pool, Stray{Repository: name, Workflow: usageWorkflow, First: now,
				Job: fmt.Sprintf("%.0f minutes that no known job explains", over), URL: "https://github.com/" + name + "/actions"}); err != nil {
				return err
			}
		}
	}
	_, err := d.store.pool.Exec(ctx, `DELETE FROM strays WHERE workflow = $1 AND NOT repository = ANY($2)`, usageWorkflow, still)
	return err
}

// seenRuns returns the runs seen before in the same attempt, and whether they
// were read after they had ended.
func (s *Store) seenRuns(ctx context.Context, runs []fleet.Run) (map[int64]bool, error) {
	ids, attempts := make([]int64, len(runs)), make([]int32, len(runs))
	for i, r := range runs {
		ids[i], attempts[i] = r.ID, int32(r.Attempt)
	}
	rows, err := s.pool.Query(ctx, `SELECT w.run_id, w.done FROM watched_runs w JOIN unnest($1::bigint[], $2::int[]) AS r(id, attempt)
		ON w.run_id = r.id AND w.attempt = r.attempt`, ids, attempts)
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	var id int64
	var done bool
	_, err = pgx.ForEachRow(rows, []any{&id, &done}, func() error { out[id] = done; return nil })
	return out, err
}

// openRuns returns the runs that were not over, or not readable, when last seen.
// After two weeks a run is given up; the usage report still shows its minutes.
func (s *Store) openRuns(ctx context.Context, repo string) ([]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT run_id FROM watched_runs WHERE repository = $1 AND NOT done AND first > now() - interval '14 days' ORDER BY run_id`, repo)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

func (s *Store) sawRun(ctx context.Context, q execer, repo string, r fleet.Run) error {
	_, err := q.Exec(ctx, `INSERT INTO watched_runs (run_id, repository, attempt, done, at) VALUES ($1, $2, $3, $4, clock_timestamp())
		ON CONFLICT (run_id) DO UPDATE SET attempt = excluded.attempt, done = excluded.done, at = excluded.at`, r.ID, repo, r.Attempt, r.Status == "completed")
	return err
}

// saveRun records a run's jobs on GitHub's machines, and what they mean for the
// strays.
func (s *Store) saveRun(ctx context.Context, repo string, r fleet.Run, jobs []fleet.RunJob, hosted *Hosted, now time.Time) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		ours, err := startedByUs(ctx, tx, repo, r, hosted)
		if err != nil {
			return err
		}
		// Its jobs count in the limits at once, only the verdict waits.
		untitled := !ours && r.Attempt <= 1 && hosted != nil && r.Event == "workflow_dispatch" &&
			r.Workflow() == hosted.Workflow && now.Sub(r.Created) < titleAfter
		allowed := s.watch != nil && s.watch.allows(repo, r)
		var stray *Stray
		unproven := []string{} // skipped jobs show no labels
		for _, j := range jobs {
			if !j.OnGitHub() {
				if len(j.Labels) == 0 {
					unproven = append(unproven, j.Name)
				}
				continue
			}
			at := j.Started
			if at.IsZero() {
				at = j.Created
			}
			own := ours && j.Attempt == 1
			// Allowed ones are not "ours": hostedState must count them.
			if j.Status == "completed" && j.Minutes() == 0 { // it never got a machine
				_, err = tx.Exec(ctx, `DELETE FROM github_jobs WHERE job_id = $1`, j.ID)
			} else {
				_, err = tx.Exec(ctx, `INSERT INTO github_jobs (job_id, repository, started, minutes, ours) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (job_id) DO UPDATE SET started = excluded.started, minutes = excluded.minutes,
					ours = github_jobs.ours OR excluded.ours`, j.ID, repo, at, j.Minutes(), own)
			}
			if err != nil {
				return err
			}
			// Of any attempt: starting a run again does not correct its workflow.
			if !own && !allowed && stray == nil {
				stray = &Stray{Repository: repo, Workflow: r.Workflow(), Event: r.Event, Job: j.Name,
					Machine: strings.Join(j.Labels, ", "), URL: j.URL, First: at}
			}
		}
		switch {
		case untitled:
			r.Status = "untitled" // not done: the next pass reads it again
		case stray != nil:
			err = s.addStray(ctx, tx, *stray)
		case r.Status == "completed" && (r.Conclusion == "success" || r.Conclusion == "failure"):
			// Clean, and later than the stray. A skipped job proves nothing about a
			// stray of its name, nor "build" about "build (arm)" or "build / image".
			_, err = tx.Exec(ctx, `DELETE FROM strays WHERE repository = $1 AND workflow = $2 AND event = $3 AND last < $4
				AND NOT EXISTS (SELECT 1 FROM unnest(jobs) j, unnest($5::text[]) n
					WHERE j = n OR starts_with(j, n || ' / ') OR starts_with(j, n || ' (') OR position('${{' IN n) > 1 AND starts_with(j, split_part(n, '${{', 1)))`,
				repo, r.Workflow(), r.Event, r.Created, unproven)
		}
		if err != nil {
			return err
		}
		return s.sawRun(ctx, tx, repo, r)
	})
}

// startedByUs says whether the dispatcher started this run of its own workflow.
// The run's title must contain the runner's name. Each dispatch counts for one
// run, and saveRun lets only its first attempt pass, so a copy or a re-run by hand is
// a stray.
func startedByUs(ctx context.Context, tx pgx.Tx, repo string, r fleet.Run, hosted *Hosted) (bool, error) {
	if hosted == nil || r.Event != "workflow_dispatch" || r.Workflow() != hosted.Workflow {
		return false, nil
	}
	tag, err := tx.Exec(ctx, `UPDATE dispatches SET github_run = $1 WHERE id = (SELECT id FROM dispatches
		WHERE runner_name = ANY($2) AND lower(repository) = lower($3) AND (github_run = $1 OR github_run IS NULL
				AND claimed_at BETWEEN $4::timestamptz - interval '10 minutes' AND $4::timestamptz + interval '2 minutes') LIMIT 1)`, r.ID, strings.Fields(r.Title), repo, r.Created)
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
	err = s.pool.QueryRow(ctx, `SELECT coalesce(sum(minutes), 0) FROM github_jobs WHERE repository = $1 AND started + minutes * interval '1 minute' >= $2`, repo, from).Scan(&minutes)
	return minutes, err
}

// watched records a pass; usage is the check of the usage report.
func (s *Store) watched(ctx context.Context, problem string, usage bool, at time.Time) error {
	ok, text := "ok", "problem"
	if usage {
		ok, text = "usage_ok", "usage_problem"
	}
	_, err := s.pool.Exec(ctx, fmt.Sprintf(`INSERT INTO watch_state (one, %[1]s, %[2]s) VALUES (true, CASE WHEN $1 = '' THEN $2::timestamptz END, $1)
		ON CONFLICT (one) DO UPDATE SET %[1]s = coalesce(excluded.%[1]s, watch_state.%[1]s), %[2]s = excluded.%[2]s`, ok, text), problem, at)
	return err
}

func (s *Store) saveUnserved(ctx context.Context, list []Unserved) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO watch_state (one, unserved) VALUES (true, $1) ON CONFLICT (one) DO UPDATE SET unserved = excluded.unserved`, list)
	return err
}

// watchState is nil when the watch is off. OK is the older of the two checks.
func (s *Store) watchState(ctx context.Context) (*WatchState, error) {
	if s.watch == nil {
		return nil, nil
	}
	v := &WatchState{Since: s.watch.Since, Unserved: []Unserved{}}
	err := s.pool.QueryRow(ctx, `SELECT CASE WHEN ok IS NOT NULL AND usage_ok IS NOT NULL THEN least(ok, usage_ok) END,
		concat_ws('; ', nullif(problem, ''), nullif(usage_problem, '')), coalesce(unserved, '[]') FROM watch_state`).Scan(&v.OK, &v.Error, &v.Unserved)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	v.Strays, err = s.strays(ctx)
	return v, err
}
