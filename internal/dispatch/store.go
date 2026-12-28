package dispatch

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// Advisory lock keys. They are held for one short transaction, never by a leader.
const (
	lockSchema  = 0x0c4a5d01
	lockReserve = 0x0c4a5d02
)

// Store keeps all shared state. Every time comes from the database clock, so the
// two pods agree on delays.
type Store struct {
	pool   *pgxpool.Pool
	notes  map[string]string // texts for labels
	hosted *Hosted           // nil without a github host
	watch  *Watch            // nil when the watch is off
}

// ErrOldRequest marks a poll that a newer one of the same host has replaced.
var ErrOldRequest = errors.New("a newer request replaced this one")

func Open(ctx context.Context, url string) (*Store, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("invalid database URL") // the error would quote it
	}
	config.MaxConns = 8
	config.ConnConfig.ConnectTimeout = 5 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("cannot create the database pool")
	}
	s := &Store{pool: pool}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockSchema); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("cannot prepare the database: %w", err)
	}
	return s, nil
}

func (s *Store) Close()                         { s.pool.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

func (s *Store) tx(ctx context.Context, f func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, f)
}

func (s *Store) Now(ctx context.Context) (now time.Time, err error) {
	err = s.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now, err
}

// SavePlan stores the plan when its revision is newer than the stored one.
func (s *Store) SavePlan(ctx context.Context, p Plan) (bool, error) {
	data, err := json.Marshal(p)
	if err != nil {
		return false, err
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO plans VALUES ($1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET revision = excluded.revision, plan = excluded.plan
		WHERE plans.revision < excluded.revision`, p.Name, p.Revision, data)
	return tag.RowsAffected() > 0, err
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func loadPlan(ctx context.Context, q querier, name string) (p Plan, err error) {
	var data []byte
	if err = q.QueryRow(ctx, `SELECT plan FROM plans WHERE name = $1`, name).Scan(&data); err == nil {
		err = json.Unmarshal(data, &p)
	}
	return p, err
}

func (s *Store) Plan(ctx context.Context, name string) (Plan, error) {
	return loadPlan(ctx, s.pool, name)
}

const columns = `id, job_id, repository, job_name, host, slot, state, runner_id, runner_name, reason, created, claimed_at, running_at, ended`

func (s *Store) list(ctx context.Context, q querier, where string, args ...any) ([]Dispatch, error) {
	rows, err := q.Query(ctx, `SELECT `+columns+` FROM dispatches `+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Dispatch])
}

func (s *Store) Active(ctx context.Context) ([]Dispatch, error) {
	return s.list(ctx, s.pool, `WHERE ended IS NULL ORDER BY id`)
}

func (s *Store) Recent(ctx context.Context, n int) ([]Dispatch, error) {
	return s.list(ctx, s.pool, `ORDER BY id DESC LIMIT $1`, n)
}

func (s *Store) Hosts(ctx context.Context) ([]HostStatus, error) {
	rows, err := s.pool.Query(ctx, `SELECT host, ready, seen FROM hosts ORDER BY host`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[HostStatus])
}

// PollTurn keeps the pods apart: it returns 0 and starts the caller's turn when
// no pod began a poll within gap, else how long to wait. No pod owns the turn, so
// one that is alone simply keeps its own interval.
// A time well in the future means that the database clock was set back.
func (s *Store) PollTurn(ctx context.Context, plan string, gap time.Duration) (time.Duration, error) {
	tag, err := s.pool.Exec(ctx, `INSERT INTO polls VALUES ($1, clock_timestamp())
		ON CONFLICT (plan) DO UPDATE SET last = excluded.last WHERE polls.last <= excluded.last - $2::interval
		OR polls.last > excluded.last + interval '1 minute'`, plan, gap)
	if err != nil || tag.RowsAffected() == 1 {
		return 0, err
	}
	var wait time.Duration
	err = s.pool.QueryRow(ctx, `SELECT last + $2::interval - clock_timestamp() FROM polls WHERE plan = $1`, plan, gap).Scan(&wait)
	return min(max(wait, 10*time.Millisecond), gap), err
}

// Seen records when each job was first seen and fills FirstSeen.
func (s *Store) Seen(ctx context.Context, jobs []Job) error {
	for i := range jobs {
		err := s.pool.QueryRow(ctx, `INSERT INTO jobs VALUES ($1, now(), now())
			ON CONFLICT (job_id) DO UPDATE SET last_seen = now() RETURNING first_seen`, jobs[i].ID).Scan(&jobs[i].FirstSeen)
		if err != nil {
			return err
		}
	}
	return nil
}

// Reserve assigns the queued jobs to free slots. observed is the database time
// at which the poll that saw the jobs began.
func (s *Store) Reserve(ctx context.Context, plan string, jobs []Job, observed time.Time) (out []Dispatch, err error) {
	if len(jobs) == 0 {
		return nil, nil
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		// One pod assigns at a time, so host-wide rules (exclusive slots) hold too.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockReserve); err != nil {
			return err
		}
		in := Input{Hosts: map[string]HostStatus{}, Avoid: map[int64]map[string]bool{}}
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&in.Now); err != nil {
			return err
		}
		var err error
		if in.Plan, err = loadPlan(ctx, tx, plan); err != nil {
			return err
		}
		if in.Active, err = s.list(ctx, tx, `WHERE ended IS NULL`); err != nil {
			return err
		}
		if err := loadHosts(ctx, tx, &in); err != nil {
			return err
		}
		if h := in.Plan.hosted(); h != nil {
			state, err := s.hostedState(ctx, tx, h.Name, in.Now)
			if err != nil {
				return err
			}
			in.Hosted = state.room
		}
		if err := loadLastEnded(ctx, tx, &in); err != nil {
			return err
		}
		for _, job := range jobs {
			ok, avoid, err := eligible(ctx, tx, job.ID, observed, in.Now)
			if err != nil {
				return err
			}
			if ok {
				in.Jobs, in.Avoid[job.ID] = append(in.Jobs, job), avoid
			}
		}
		for _, a := range Assign(in) {
			rows, err := tx.Query(ctx, `INSERT INTO dispatches (job_id, repository, job_name, host, slot, state, created, changed)
				VALUES ($1, $2, $3, $4, $5, 'reserved', clock_timestamp(), clock_timestamp())
				ON CONFLICT DO NOTHING RETURNING `+columns, a.Job.ID, a.Job.Repository, a.Job.Name, a.Host, a.Slot)
			if err != nil {
				return err
			}
			made, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Dispatch])
			if err != nil {
				return err
			}
			out = append(out, made...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// loadLastEnded reads when each host last ended a runner.
func loadLastEnded(ctx context.Context, q querier, in *Input) error {
	rows, err := q.Query(ctx, `SELECT host, max(ended) FROM dispatches WHERE ended > now() - interval '2 hours' GROUP BY host`)
	if err != nil {
		return err
	}
	in.LastEnded = map[string]time.Time{}
	var host string
	var at time.Time
	_, err = pgx.ForEachRow(rows, []any{&host, &at}, func() error { in.LastEnded[host] = at; return nil })
	return err
}

// loadHosts reads the live state. A slot the agent does not report as free is
// taken, also when no dispatch explains it.
func loadHosts(ctx context.Context, q querier, in *Input) error {
	rows, err := q.Query(ctx, `SELECT host, ready, seen, free_slots FROM hosts`)
	if err != nil {
		return err
	}
	free := map[string]bool{}
	var h HostStatus
	var slots []string
	if _, err := pgx.ForEachRow(rows, []any{&h.Host, &h.Ready, &h.Seen, &slots}, func() error {
		in.Hosts[h.Host] = h
		for _, slot := range slots {
			free[h.Host+"/"+slot] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for _, host := range in.Plan.Hosts {
		for _, slot := range host.Slots {
			if host.Kind == KindAgent && !free[host.Name+"/"+slot.Name] {
				in.Active = append(in.Active, Dispatch{Host: host.Name, Slot: slot.Name, State: Running})
			}
		}
	}
	return nil
}

// eligible decides whether a job may get a (new) runner, and which hosts
// failed for it before.
func eligible(ctx context.Context, tx pgx.Tx, job int64, observed, now time.Time) (bool, map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT host, state, changed FROM dispatches WHERE job_id = $1`, job)
	if err != nil {
		return false, nil, err
	}
	ok, failures, last, avoid := true, 0, time.Time{}, map[string]bool{}
	var host string
	var state State
	var changed time.Time
	_, err = pgx.ForEachRow(rows, []any{&host, &state, &changed}, func() error {
		if state == Reserved || state == Claimed || !observed.After(changed.Add(RequeueWait)) {
			ok = false
		}
		if state == Failed || state == Expired {
			failures++
			avoid[host] = true
			if changed.After(last) {
				last = changed
			}
		}
		return nil
	})
	if failures > 0 && now.Before(last.Add(backoff(failures))) {
		ok = false
	}
	return ok, avoid, err
}

func backoff(failures int) time.Duration {
	return min(15*time.Second<<min(failures-1, 10), 10*time.Minute)
}

// CancelVanished ends reservations whose job left the queue. repositories are
// those whose scan was complete; queued are the job ids it found.
func (s *Store) CancelVanished(ctx context.Context, repositories []string, queued []int64, observed time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE dispatches SET state = 'cancelled', reason = 'job left the queue', changed = clock_timestamp(), ended = clock_timestamp()
		WHERE state = 'reserved' AND created < $3 AND repository = ANY($1) AND NOT job_id = ANY($2)`, repositories, queued, observed)
	return err
}

// Report stores an agent's state. A silent host may start over with a lower seq:
// its clock can have been set back. It settles its dispatches and
// returns those the agent should stop.
func (s *Store) Report(ctx context.Context, r PollRequest) (stop []int64, err error) {
	free, reported, busy, working := []string{}, []string{}, []int64{}, []int64{}
	for _, slot := range r.Slots {
		reported = append(reported, slot.Name)
		switch slot.State {
		case "free":
			free = append(free, slot.Name)
		case "busy":
			if slot.Dispatch > 0 {
				busy = append(busy, slot.Dispatch)
				if slot.Working {
					working = append(working, slot.Dispatch)
				}
			}
		}
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO hosts VALUES ($1, $2, $3, $4, clock_timestamp(), $5)
			ON CONFLICT (host) DO UPDATE SET seq = excluded.seq, ready = excluded.ready, free_slots = excluded.free_slots, seen = excluded.seen, reported = excluded.reported
			WHERE hosts.seq < excluded.seq OR hosts.seen < clock_timestamp() - interval '45 seconds'`, r.Host, r.Seq, r.Ready, free, reported)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrOldRequest
		}
		if _, err := tx.Exec(ctx, `UPDATE dispatches SET state = 'running', running_at = clock_timestamp(), changed = clock_timestamp()
			WHERE host = $1 AND state = 'claimed' AND id = ANY($2)`, r.Host, working); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE dispatches SET state = 'failed', reason = 'the host did not start it', changed = clock_timestamp(), ended = clock_timestamp()
			WHERE host = $1 AND state IN ('claimed', 'running') AND id = ANY($2)`, r.Host, r.Rejected); err != nil {
			return err
		}
		// A free slot has no runner. A job shorter than one report was never seen
		// running; when it is done, it also left the queue and is not sent again.
		if _, err := tx.Exec(ctx, `UPDATE dispatches SET
			state = CASE state WHEN 'running' THEN 'done' ELSE 'failed' END,
			reason = CASE state WHEN 'running' THEN '' ELSE $3 END,
			changed = clock_timestamp(), ended = clock_timestamp()
			WHERE host = $1 AND state IN ('claimed', 'running') AND slot = ANY($2)`, r.Host, free, unseen); err != nil {
			return err
		}
		if !r.Ready {
			if _, err := tx.Exec(ctx, `UPDATE dispatches SET state = 'cancelled', reason = 'the host is not available', changed = clock_timestamp(), ended = clock_timestamp()
				WHERE host = $1 AND state = 'reserved'`, r.Host); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT id FROM dispatches WHERE host = $1 AND id = ANY($2) AND ended IS NOT NULL AND runner_gone`, r.Host, busy)
		if err != nil {
			return err
		}
		stop, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	return stop, err
}

// Claim takes the host's next reservation, but only for its newest request.
func (s *Store) Claim(ctx context.Context, host string, seq int64) (*Dispatch, error) {
	return s.one(ctx, `UPDATE dispatches SET state = 'claimed', claimed_at = clock_timestamp(), changed = clock_timestamp()
		WHERE state = 'reserved' AND id = (SELECT id FROM dispatches WHERE host = $1 AND state = 'reserved' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
		AND EXISTS (SELECT 1 FROM hosts WHERE host = $1 AND seq = $2 AND ready) RETURNING `+columns, host, seq)
}

// ClaimToken takes a reservation with its single-use token.
func (s *Store) ClaimToken(ctx context.Context, id int64, hash string) (*Dispatch, error) {
	return s.one(ctx, `UPDATE dispatches SET state = 'claimed', claimed_at = clock_timestamp(), changed = clock_timestamp()
		WHERE id = $1 AND state = 'reserved' AND claim_sha256 = $2 AND $2 <> '' RETURNING `+columns, id, hash)
}

func (s *Store) one(ctx context.Context, sql string, args ...any) (*Dispatch, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	d, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Dispatch])
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &d, err
}

// SetToken gives a reservation its claim token once; false when another pod did.
func (s *Store) SetToken(ctx context.Context, id int64, hash string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE dispatches SET claim_sha256 = $2 WHERE id = $1 AND state = 'reserved' AND claim_sha256 = ''`, id, hash)
	return tag.RowsAffected() == 1, err
}

// SetRunner records the GitHub runner, also when the dispatch has ended since:
// the runner must still be removed.
func (s *Store) SetRunner(ctx context.Context, id, runner int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE dispatches SET runner_id = $2 WHERE id = $1`, id, runner)
	return err
}

// RunnersBusy marks dispatches whose runner has a job.
func (s *Store) RunnersBusy(ctx context.Context, runners []int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE dispatches SET state = 'running', running_at = clock_timestamp(), changed = clock_timestamp()
		WHERE state = 'claimed' AND runner_id > 0 AND runner_id = ANY($1)`, runners)
	return err
}

// End finishes a dispatch that is still in state from.
func (s *Store) End(ctx context.Context, id int64, from, to State, reason string, runnerGone bool) error {
	_, err := s.pool.Exec(ctx, `UPDATE dispatches SET state = $3, reason = $4, runner_gone = runner_gone OR $5, changed = clock_timestamp(), ended = clock_timestamp()
		WHERE id = $1 AND state = $2`, id, from, to, reason, runnerGone)
	return err
}

// check returns up to 20 matching dispatches, those waiting longest first, and
// leaves them alone for the next 30 s: for this pod and the other one.
func (s *Store) check(ctx context.Context, where string, args ...any) ([]Dispatch, error) {
	rows, err := s.pool.Query(ctx, `UPDATE dispatches SET next_check = clock_timestamp() + interval '30 seconds'
		WHERE id IN (SELECT id FROM dispatches d WHERE next_check <= clock_timestamp() AND `+where+`
			ORDER BY next_check, id LIMIT 20 FOR UPDATE SKIP LOCKED) RETURNING `+columns, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Dispatch])
}

// Overdue lists dispatches that wait for their runner longer than timeout. A
// reservation of a slow host may take longer: a pod may have to pull its image.
// The github host has its own timeout (machines).
func (s *Store) Overdue(ctx context.Context, timeout, slowTimeout time.Duration, slow []string, github string) ([]Dispatch, error) {
	return s.check(ctx, `state IN ('reserved', 'claimed') AND host <> $4 AND changed < clock_timestamp() -
		CASE WHEN state = 'reserved' AND host = ANY($3) THEN $2::interval ELSE $1::interval END`, timeout, slowTimeout, slow, github)
}

// Lost lists running dispatches of agent hosts that stopped reporting.
func (s *Store) Lost(ctx context.Context) ([]Dispatch, error) {
	return s.check(ctx, `state = 'running' AND EXISTS (SELECT 1 FROM hosts h WHERE h.host = d.host AND h.seen < now() - interval '5 minutes')`)
}

// Leftover lists ended dispatches whose GitHub runner may still be registered.
func (s *Store) Leftover(ctx context.Context) ([]Dispatch, error) {
	return s.check(ctx, `ended < clock_timestamp() - interval '20 seconds' AND claimed_at IS NOT NULL AND NOT runner_gone`)
}

func (s *Store) RunnerGone(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE dispatches SET runner_gone = true WHERE id = $1`, id)
	return err
}

const unseen = "ended before a job was seen"

// RanUnseen settles a dispatch whose runner is no longer registered: it had a job
// that nobody saw. (If the answer to our own delete was lost, this is wrong; only
// the history shows it.)
func (s *Store) RanUnseen(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE dispatches SET state = 'done', reason = '', runner_gone = true, changed = clock_timestamp(), ended = coalesce(ended, clock_timestamp())
		WHERE id = $1 AND (state = 'claimed' OR state = 'failed' AND reason = $2)`, id, unseen)
	return err
}

// Prune drops old history.
func (s *Store) Prune(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM dispatches WHERE ended < now() - interval '90 days' AND (runner_gone OR claimed_at IS NULL)`)
	if err == nil {
		_, err = s.pool.Exec(ctx, `DELETE FROM jobs WHERE last_seen < now() - interval '7 days'`)
	}
	if err == nil { // the watch looks back 3 days
		_, err = s.pool.Exec(ctx, `DELETE FROM watched_runs WHERE done AND at < now() - interval '14 days'; DELETE FROM github_jobs WHERE started < now() - interval '14 days'`)
	}
	return err
}

// Removable returns the runner names of those dispatches whose GitHub runner is
// gone, so their Kubernetes Job may be deleted.
func (s *Store) Removable(ctx context.Context, ids []int64) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT runner_name FROM dispatches WHERE id = ANY($1) AND ended IS NOT NULL AND (runner_gone OR claimed_at IS NULL)`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

type Count struct {
	Host  string
	State State
	Count int64
}

// Counts summarises the dispatches of the last day.
func (s *Store) Counts(ctx context.Context) ([]Count, error) {
	rows, err := s.pool.Query(ctx, `SELECT host, state, count(*) FROM dispatches WHERE ended IS NULL OR ended > now() - interval '1 day' GROUP BY host, state ORDER BY host, state`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Count])
}
