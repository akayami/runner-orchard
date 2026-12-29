package dispatch

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/akayami/runner-orchard/internal/fleet"
)

// GitHub's own machines as a host of the plan. A small workflow in the job's
// repository starts one single-use runner there. See docs/dispatch.md.

// Hosted are the settings of the github host.
type Hosted struct {
	Disabled bool   `json:"disabled,omitempty"` // takes the host out without a new plan
	Workflow string `json:"workflow"`           // file name, in every repository of the host
	Ref      string `json:"ref"`                // branch the workflow is started from
	// Per repository: RSA public key, base64 DER (PKIX). Not secret.
	PublicKeys    map[string]string `json:"public_keys"`
	MonthLimitUSD float64           `json:"month_limit_usd"`
	DayLimitUSD   float64           `json:"day_limit_usd"`
}

const (
	hostedMinuteUSD = 0.006            // a standard Linux machine
	hostedTypical   = 20.0             // minutes assumed for a machine that still runs
	hostedLongest   = 65               // minutes; the workflow ends then
	hostedStart     = 5 * time.Minute  // from the request to a job on the runner
	usageEvery      = 5 * time.Minute  // between two readings of the usage report
	usageFresh      = 30 * time.Minute // an older report is no report
	usageLag        = 10 * time.Minute // a finished machine may be missing in a report this long
	hostedFailures  = 3                // so many failed starts in a row take the host out
	hostedPause     = time.Hour        // for this long
)

// States of the github host.
const (
	HostedAvailable = "available"
	HostedUsedUp    = "used up"
	HostedUnusable  = "cannot be used"
	HostedOff       = "off"
)

// HostedState says whether a machine may be started now, and why not. The amounts
// are the list price of the free minutes used, not money spent.
type HostedState struct {
	State         string     `json:"state"`
	Reason        string     `json:"reason,omitempty"`
	MonthUSD      float64    `json:"month_usd"` // with the machines that still run
	DayUSD        float64    `json:"day_usd"`
	MonthLimitUSD float64    `json:"month_limit_usd"`
	DayLimitUSD   float64    `json:"day_limit_usd"`
	Read          *time.Time `json:"usage_read,omitempty"`
	// From the usage report alone: what the month's minutes really cost, and who
	// used them.
	BilledUSD    *float64                `json:"billed_usd,omitempty"`
	Repositories []fleet.RepositoryUsage `json:"repositories,omitempty"`
	room         int                     // machines that may be started now
}

var workflowRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+\.ya?ml$`)

func (h *Hosted) validate(host Host) error {
	if !workflowRe.MatchString(h.Workflow) || h.Ref == "" {
		return fmt.Errorf("github_hosted needs workflow and ref")
	}
	if !(h.DayLimitUSD > 0 && h.DayLimitUSD <= h.MonthLimitUSD && h.MonthLimitUSD <= 1000) {
		return fmt.Errorf("github_hosted needs 0 < day_limit_usd <= month_limit_usd <= 1000")
	}
	for _, s := range host.Slots {
		for _, r := range s.Repositories {
			if _, err := publicKey(h.PublicKeys[r]); err != nil {
				return fmt.Errorf("github_hosted: public key of %s: %w", r, err)
			}
		}
	}
	return nil
}

func publicKey(text string) (*rsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(der) == 0 {
		return nil, fmt.Errorf("missing or not base64")
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("not a public key")
	}
	key, ok := parsed.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 3072 {
		return nil, fmt.Errorf("must be RSA with at least 3072 bits")
	}
	return key, nil
}

// Seal encrypts a runner configuration for one repository's workflow. Workflow
// inputs are visible in the run. The format is base64 of the RSA-OAEP (SHA-256)
// encrypted AES-256 key, the 12 byte nonce and the AES-GCM text with its tag; the
// runner's name is authenticated with it.
func Seal(public, runner, config string) (string, error) {
	key, err := publicKey(public)
	if err != nil {
		return "", err
	}
	secret, nonce := make([]byte, 32), make([]byte, 12)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, key, secret, nil)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	out = append(out, nonce...)
	return base64.StdEncoding.EncodeToString(gcm.Seal(out, nonce, []byte(config), []byte(runner))), nil
}

func (p Plan) hosted() *Host {
	for i := range p.Hosts {
		if p.Hosts[i].Kind == KindGitHub {
			return &p.Hosts[i]
		}
	}
	return nil
}

// hostedState decides from the stored usage report and our own dispatches.
func (s *Store) hostedState(ctx context.Context, q querier, host string, now time.Time) (HostedState, error) {
	c := s.hosted
	if c == nil || c.Disabled {
		return HostedState{State: HostedOff, Reason: "switched off"}, nil
	}
	v := HostedState{State: HostedUnusable, Reason: "no usage report", MonthLimitUSD: c.MonthLimitUSD, DayLimitUSD: c.DayLimitUSD}
	var read time.Time
	err := q.QueryRow(ctx, `SELECT read_at, month_usd, day_usd, billed_usd, repositories FROM github_usage`).Scan(&read, &v.MonthUSD, &v.DayUSD, &v.BilledUSD, &v.Repositories)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, nil
	} else if err != nil {
		return v, err
	}
	v.Read = &read
	if a, b := read.UTC(), now.UTC(); a.Year() != b.Year() || a.Month() != b.Month() {
		v.MonthUSD, v.DayUSD, v.BilledUSD, v.Repositories = 0, 0, nil, nil
	} else if a.Day() != b.Day() {
		v.DayUSD = 0
		for i := range v.Repositories {
			v.Repositories[i].Day = 0
		}
	}
	// Our own machines of this month. Those that run, or ended just now, are not in
	// the report yet. The others are a lower bound, in case it is late. An ended
	// dispatch whose runner is still registered may run too: a start can succeed
	// although the answer was lost. Cleanup looks at such a runner until it is gone,
	// so next_check tells how long it ran.
	rows, err := q.Query(ctx, `SELECT created, extract(epoch FROM until - created)::float8 / 60, ended IS NULL OR NOT runner_gone, until > $3
		FROM (SELECT *, CASE WHEN ended IS NULL THEN $2 ELSE greatest(ended, next_check) END AS until FROM dispatches
			WHERE host = $1 AND (ended IS NULL OR claimed_at IS NOT NULL) AND created > $2 - interval '32 days') d`, host, now, read.Add(-usageLag))
	if err != nil {
		return v, err
	}
	var created time.Time
	var minutes, pending, ownMonth, ownDay float64
	var running, recent bool
	if _, err := pgx.ForEachRow(rows, []any{&created, &minutes, &running, &recent}, func() error {
		if running {
			minutes = max(minutes, hostedTypical)
		}
		cost := math.Ceil(min(minutes, hostedLongest)) * hostedMinuteUSD
		if running || recent {
			pending += cost
		}
		if a, b := created.UTC(), now.UTC(); a.Year() == b.Year() && a.Month() == b.Month() {
			ownMonth += cost
			if a.Day() == b.Day() {
				ownDay += cost
			}
		}
		return nil
	}); err != nil {
		return v, err
	}
	// Jobs on GitHub's machines that others started, and which the report may lack.
	// One without minutes still waits or runs; GitHub ends every job after 6 hours.
	var others float64
	if err := q.QueryRow(ctx, `SELECT coalesce(sum(ceil(CASE WHEN minutes > 0 THEN minutes ELSE greatest($3, extract(epoch FROM $1 - started) / 60) END)), 0)
		FROM github_jobs WHERE NOT ours AND CASE WHEN minutes > 0 THEN started + minutes * interval '1 minute' > $2 ELSE started > $1::timestamptz - interval '6 hours' END`,
		now, read.Add(-usageLag), hostedTypical).Scan(&others); err != nil {
		return v, err
	}
	pending += others * hostedMinuteUSD
	v.MonthUSD, v.DayUSD = max(v.MonthUSD+pending, ownMonth), max(v.DayUSD+pending, ownDay)
	if now.Sub(read) > usageFresh {
		return v, nil
	}
	rows, err = q.Query(ctx, `SELECT state, ended FROM dispatches WHERE host = $1 AND ended IS NOT NULL AND state <> 'cancelled'
		ORDER BY ended DESC LIMIT $2`, host, hostedFailures)
	if err != nil {
		return v, err
	}
	failed, last := 0, time.Time{}
	var state State
	var ended time.Time
	if _, err := pgx.ForEachRow(rows, []any{&state, &ended}, func() error {
		if state == Failed || state == Expired {
			failed++
		}
		if ended.After(last) {
			last = ended
		}
		return nil
	}); err != nil {
		return v, err
	}
	next := hostedTypical * hostedMinuteUSD
	v.room = int(math.Floor(min(c.MonthLimitUSD-v.MonthUSD, c.DayLimitUSD-v.DayUSD)/next + 1e-9))
	switch {
	case failed >= hostedFailures && now.Sub(last) < hostedPause:
		v.Reason = "the last starts failed"
	case v.BilledUSD != nil && *v.BilledUSD >= 0.005: // whatever the limits say
		v.State, v.Reason = HostedUsedUp, "GitHub bills minutes this month"
	case v.room < 1 && c.MonthLimitUSD-v.MonthUSD < c.DayLimitUSD-v.DayUSD:
		v.State, v.Reason = HostedUsedUp, "month limit reached"
	case v.room < 1:
		v.State, v.Reason = HostedUsedUp, "day limit reached"
	default:
		v.State, v.Reason = HostedAvailable, ""
		return v, nil
	}
	v.room = 0
	return v, nil
}

func (s *Store) SaveUsage(ctx context.Context, u fleet.Usage, at time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO github_usage VALUES (true, $1, $2, $3, $4, $5)
		ON CONFLICT (one) DO UPDATE SET read_at = excluded.read_at, month_usd = excluded.month_usd, day_usd = excluded.day_usd,
			billed_usd = excluded.billed_usd, repositories = excluded.repositories`, at, u.Month, u.Day, u.Billed, u.Repositories)
	return err
}

// ClaimHosted takes a reservation; nil when the other pod did.
func (s *Store) ClaimHosted(ctx context.Context, id int64) (*Dispatch, error) {
	return s.one(ctx, `UPDATE dispatches SET state = 'claimed', claimed_at = clock_timestamp(), changed = clock_timestamp()
		WHERE id = $1 AND state = 'reserved' RETURNING `+columns, id)
}

// usage reads the organization's usage report, one pod at a time. When it fails,
// the stored one grows old and the host cannot be used.
func (d *Dispatcher) usage(ctx context.Context) error {
	if (d.config.Hosted == nil || d.config.Hosted.Disabled) && d.config.Watch == nil {
		return nil
	}
	wait, err := d.store.PollTurn(ctx, "usage:github", usageEvery)
	if err != nil || wait > 0 {
		return err
	}
	now, err := d.store.Now(ctx)
	if err != nil {
		return err
	}
	err = d.readUsage(ctx, now)
	if d.config.Watch != nil {
		problem := ""
		if err != nil {
			problem = err.Error()
		}
		err = errors.Join(err, d.store.watched(ctx, problem, true, now))
	}
	return err
}

func (d *Dispatcher) readUsage(ctx context.Context, now time.Time) error {
	u, err := d.github.ActionsUsage(ctx, d.config.Organization, now)
	if err != nil {
		return fmt.Errorf("usage report: %w", err)
	}
	// Without the list of repositories every minute counts, to be on the safe side.
	if err := d.repos.Refresh(ctx); err != nil {
		log.Printf("list of repositories: %v", err)
	}
	err = d.store.SaveUsage(ctx, u.Counted(func(name string) bool {
		return d.repos.Public(d.config.Organization + "/" + name)
	}), now)
	return errors.Join(err, d.checkUsage(ctx, u, now))
}

// machines moves the dispatches of the github host on.
func (d *Dispatcher) machines(ctx context.Context) error {
	if d.config.Hosted == nil {
		return nil
	}
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	if err != nil {
		return err
	}
	host := plan.hosted()
	if host == nil {
		return nil
	}
	active, err := d.store.Active(ctx)
	if err != nil {
		return err
	}
	for _, x := range active {
		if x.Host == host.Name && x.State == Reserved {
			err = errors.Join(err, d.startMachine(ctx, *host, x))
		}
	}
	late, e := d.store.check(ctx, `host = $1 AND state IN ('reserved', 'claimed') AND changed < clock_timestamp() - $2::interval`, host.Name, hostedStart)
	err = errors.Join(err, e, d.expire(ctx, late, true))
	// GitHub removes a single-use runner by itself when its job ends. One that is
	// still there without a job lost its machine.
	running, e := d.store.check(ctx, `host = $1 AND state = 'running'`, host.Name)
	err = errors.Join(err, e)
	for _, x := range running {
		exists, busy, e := d.github.RunnerExists(ctx, d.config.Organization, x.RunnerID)
		if e == nil && exists && !busy {
			busy, _, e = d.removeRunner(ctx, x)
		}
		if e == nil && !busy {
			e = d.store.End(ctx, x.ID, Running, Done, "", true)
		}
		err = errors.Join(err, e)
	}
	return err
}

func (d *Dispatcher) startMachine(ctx context.Context, host Host, x Dispatch) error {
	if d.config.Hosted.Disabled {
		return d.store.End(ctx, x.ID, Reserved, Cancelled, "switched off", false)
	}
	mine, err := d.store.ClaimHosted(ctx, x.ID)
	if err != nil || mine == nil {
		return err
	}
	order, err := d.order(ctx, *mine)
	if err != nil || order.Dispatch == 0 {
		return err
	}
	space := "false"
	for _, s := range host.Slots {
		if s.Name == x.Slot && s.FreeDisk {
			space = "true"
		}
	}
	sealed, err := Seal(d.config.Hosted.key(x.Repository), x.RunnerName, order.JITConfig)
	if err == nil {
		err = d.github.StartWorkflow(ctx, x.Repository, d.config.Hosted.Workflow, d.config.Hosted.Ref,
			map[string]string{"runner": x.RunnerName, "config": sealed, "free_disk": space})
	}
	if err != nil {
		return errors.Join(err, d.store.End(ctx, x.ID, Claimed, Failed, "GitHub did not start the machine", false))
	}
	return nil
}

// key finds a repository's public key, ignoring case as Serves does.
func (h *Hosted) key(repository string) string {
	for r, k := range h.PublicKeys {
		if strings.EqualFold(r, repository) {
			return k
		}
	}
	return ""
}
