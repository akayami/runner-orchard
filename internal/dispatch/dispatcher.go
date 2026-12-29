package dispatch

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
)

type Config struct {
	Listen       string   `json:"listen"`
	AllowedHosts []string `json:"allowed_hosts"`
	Organization string   `json:"organization"`
	// Repositories whose queues are read.
	Repositories []string `json:"repositories,omitempty"`
	// PrivateRepositories adds every private repository of the organization, also
	// new ones.
	PrivateRepositories bool        `json:"private_repositories,omitempty"`
	PollSeconds         int         `json:"poll_seconds"`
	ClaimTimeoutSeconds int         `json:"claim_timeout_seconds"`
	App                 *App        `json:"github_app,omitempty"`
	Kubernetes          *KubeConfig `json:"kubernetes,omitempty"`
	Hosted              *Hosted     `json:"github_hosted,omitempty"`
	Watch               *Watch      `json:"github_machines_watch,omitempty"`
	// LabelNotes says in a few words what a label means, for the Dispatch view.
	LabelNotes map[string]string `json:"label_notes,omitempty"`
	Plan       Plan              `json:"plan"`
}

// App selects GitHub App credentials instead of GITHUB_TOKEN.
type App struct {
	ID             int64  `json:"app_id"`
	InstallationID int64  `json:"installation_id"`
	KeyFile        string `json:"key_file"`
}

type KubeConfig struct {
	Namespace string          `json:"namespace"`
	ClaimURL  string          `json:"claim_url"`
	Template  json.RawMessage `json:"template"`
	// StartTimeoutSeconds covers scheduling and image pulls.
	StartTimeoutSeconds int `json:"start_timeout_seconds"`
}

func (c *Config) Validate() error {
	if c.PollSeconds == 0 {
		c.PollSeconds = 30
	}
	if c.ClaimTimeoutSeconds == 0 {
		c.ClaimTimeoutSeconds = 120
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen must be host:port")
	}
	if len(c.AllowedHosts) == 0 {
		return fmt.Errorf("allowed_hosts is required")
	}
	if !fleet.ValidScope("orgs/" + c.Organization) {
		return fmt.Errorf("invalid organization")
	}
	if c.PollSeconds < 5 || c.PollSeconds > 300 || c.ClaimTimeoutSeconds < 30 || c.ClaimTimeoutSeconds > 3600 {
		return fmt.Errorf("poll_seconds must be 5-300 and claim_timeout_seconds 30-3600")
	}
	if len(c.LabelNotes) > 100 {
		return fmt.Errorf("at most 100 label_notes are allowed")
	}
	notes := map[string]string{} // labels match in any case
	for label, text := range c.LabelNotes {
		key := strings.ToLower(label)
		if _, twice := notes[key]; twice || len(text) > 200 {
			return fmt.Errorf("label_notes: %q is there twice or longer than 200 bytes", label)
		}
		notes[key] = text
	}
	c.LabelNotes = notes
	if len(c.Repositories) == 0 && !c.PrivateRepositories || len(c.Repositories) > 32 {
		return fmt.Errorf("1-32 repositories or private_repositories are required")
	}
	for _, r := range c.Repositories {
		if !fleet.ValidScope("repos/" + r) {
			return fmt.Errorf("invalid repository")
		}
	}
	if c.App != nil && (c.App.ID <= 0 || c.App.InstallationID <= 0 || c.App.KeyFile == "") {
		return fmt.Errorf("github_app needs app_id, installation_id and key_file")
	}
	if c.Plan.Name == "" {
		c.Plan.Name = "default"
	}
	if err := c.Plan.Validate(); err != nil {
		return err
	}
	if c.Watch != nil && c.Watch.Since.IsZero() {
		return fmt.Errorf("github_machines_watch needs since")
	}
	for _, h := range c.Plan.Hosts {
		for _, s := range h.Slots {
			if slices.Contains(s.Repositories, AllPrivate) && !c.PrivateRepositories {
				return fmt.Errorf("slot %s: %q needs private_repositories", s.Name, AllPrivate)
			}
		}
	}
	if h := c.Plan.hosted(); (h != nil) != (c.Hosted != nil) {
		return fmt.Errorf("github_hosted settings and a github host belong together")
	} else if h != nil {
		if err := c.Hosted.validate(*h); err != nil {
			return err
		}
	}
	kube := false
	for _, h := range c.Plan.Hosts {
		kube = kube || h.Kind == KindKubernetes
	}
	if kube != (c.Kubernetes != nil) {
		return fmt.Errorf("kubernetes settings and a kubernetes host belong together")
	}
	if kube {
		if c.Kubernetes.Namespace == "" || c.Kubernetes.ClaimURL == "" {
			return fmt.Errorf("kubernetes needs namespace and claim_url")
		}
		if c.Kubernetes.StartTimeoutSeconds == 0 {
			c.Kubernetes.StartTimeoutSeconds = 600
		}
		if c.Kubernetes.StartTimeoutSeconds < 30 || c.Kubernetes.StartTimeoutSeconds > 3600 {
			return fmt.Errorf("start_timeout_seconds must be 30-3600")
		}
		return ValidateTemplate(c.Kubernetes.Template)
	}
	return nil
}

// GitHub is the part of the GitHub client the dispatcher uses.
type GitHub interface {
	Queue(ctx context.Context, repo string) (fleet.Queue, error)
	Groups(ctx context.Context, org string) ([]fleet.Group, error)
	JITConfig(ctx context.Context, org string, group int64, name string, labels []string) (int64, string, error)
	FindRunner(ctx context.Context, org, name string) (int64, error)
	RunnerExists(ctx context.Context, org string, id int64) (exists, busy bool, err error)
	DeleteRunner(ctx context.Context, org string, id int64) error
	Job(ctx context.Context, repo string, id int64) (fleet.JobResult, bool, error)
	RunnerJob(ctx context.Context, repo string, job, runner int64) (fleet.RunningJob, bool, error)
	StartWorkflow(ctx context.Context, repo, workflow, ref string, inputs map[string]string) error
	ActionsUsage(ctx context.Context, org string, now time.Time) (fleet.Usage, error)
	Repositories(ctx context.Context, org string) ([]fleet.Repository, error)
	Runs(ctx context.Context, repo, status string, page int) ([]fleet.Run, error)
	OneRun(ctx context.Context, repo string, id int64) (fleet.Run, bool, error)
	RunJobs(ctx context.Context, repo string, run int64) ([]fleet.RunJob, error)
	WorkflowState(ctx context.Context, repo, file string) (string, error)
	Remaining() int
}

// Launcher starts runners in Kubernetes.
type Launcher interface {
	Start(ctx context.Context, dispatchID int64, runnerName, claimToken string) error
	List(ctx context.Context) (map[int64]KubeJob, error)
	Delete(ctx context.Context, name string) error
}

type Dispatcher struct {
	config Config
	store  *Store
	github GitHub
	kube   Launcher // nil without a kubernetes host
	repos  *fleet.RepositoryList
	// Stopping ends long polls when the pod shuts down; set it before serving.
	Stopping <-chan struct{}

	mu       sync.Mutex
	groups   map[string]int64
	pollErrs map[string]string // repository -> last error
	unlisted map[int64]bool    // waiting jobs that GitHub's lists lacked at the last poll
	lastPoll time.Time
	queued   int
	waiting  []Job     // from the last poll, for slots that become free before the next
	observed time.Time // database time at which that poll began
}

func New(config Config, store *Store, github GitHub, kube Launcher) *Dispatcher {
	store.hosted, store.notes, store.watch = config.Hosted, config.LabelNotes, config.Watch
	return &Dispatcher{config: config, store: store, github: github, kube: kube, repos: &fleet.RepositoryList{Org: config.Organization, Read: github.Repositories}, groups: map[string]int64{}, pollErrs: map[string]string{}}
}

// Run polls and reconciles until ctx ends. Every pod runs it.
func (d *Dispatcher) Run(ctx context.Context) {
	go d.every(ctx, 5*time.Second, d.Reconcile)
	go d.every(ctx, time.Hour, d.store.Prune)
	go d.every(ctx, time.Minute, d.usage)
	go d.every(ctx, 30*time.Second, d.watch)
	interval := time.Duration(d.config.PollSeconds) * time.Second
	for {
		wait, err := d.store.PollTurn(ctx, d.config.Plan.Name, interval/2)
		if err == nil && wait == 0 {
			began := time.Now()
			err = d.Poll(ctx)
			wait = max(d.pace(interval)-time.Since(began), time.Second)
		} else if err != nil {
			wait = interval / 2
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("poll: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// pace slows polling down to leave some of the request budget for registering
// and removing runners.
func (d *Dispatcher) pace(interval time.Duration) time.Duration {
	switch n := d.github.Remaining(); {
	case n >= 0 && n < 500:
		return max(interval, 2*time.Minute)
	case n >= 0 && n < 1500:
		return max(interval, time.Minute)
	}
	return interval
}

func (d *Dispatcher) every(ctx context.Context, interval time.Duration, f func(context.Context) error) {
	for {
		if err := f(ctx); err != nil && ctx.Err() == nil {
			log.Printf("reconcile: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// Poll reads the queues once and reserves slots.
func (d *Dispatcher) Poll(ctx context.Context) error {
	observed, err := d.store.Now(ctx)
	if err != nil {
		return err
	}
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	if err != nil {
		return err
	}
	jobs, ids, busy, complete := []Job{}, []int64{}, []int64{}, []string{}
	errs, running, unlisted := map[string]string{}, []fleet.RunningJob{}, map[int64]bool{}
	repos := d.config.Repositories
	if d.config.PrivateRepositories {
		if err := d.repos.Refresh(ctx); err != nil {
			errs["list of repositories"] = err.Error()
		}
		repos = d.repos.With(repos)
	}
	for _, repo := range repos {
		q, err := d.github.Queue(ctx, repo)
		if err != nil {
			errs[repo] = err.Error()
			continue
		}
		if q.Problem != nil {
			errs[repo] = q.Problem.Error()
		}
		busy = append(busy, q.Busy...)
		running = append(running, q.Running...)
		if q.Complete {
			complete = append(complete, repo)
		}
		for _, j := range q.Jobs {
			ids = append(ids, j.ID)
			if j.Unlisted {
				unlisted[j.ID] = true
				// Once can be a run that started during this poll.
				if d.unlisted[j.ID] {
					log.Printf("job %d (%s): missing in GitHub's lists, found among the newest runs", j.ID, repo)
				}
			}
			job := Job{ID: j.ID, Repository: repo, Name: j.Name, Title: j.Title, Labels: j.Labels, Fork: j.Fork, Private: d.config.PrivateRepositories && d.repos.Private(repo)}
			if plan.serves(job) {
				jobs = append(jobs, job)
			}
		}
	}
	d.mu.Lock()
	for repo, text := range errs {
		if d.pollErrs[repo] != text {
			log.Printf("queue of %s: %s", repo, text)
		}
	}
	d.pollErrs, d.lastPoll, d.queued = errs, time.Now(), len(jobs)
	d.mu.Unlock()
	if err := d.store.RunnersBusy(ctx, busy); err != nil {
		return err
	}
	if err := d.store.CancelVanished(ctx, complete, ids, observed); err != nil {
		return err
	}
	if err := d.store.Seen(ctx, jobs); err != nil {
		return err
	}
	d.mu.Lock()
	d.waiting, d.observed, d.unlisted = jobs, observed, unlisted
	d.mu.Unlock()
	// What the status shows is recorded last: its failure must not stop dispatching.
	return errors.Join(d.reserve(ctx, jobs, observed), d.store.Ran(ctx, running),
		d.store.SaveQueue(ctx, d.config.Plan.Name, jobs, errs, observed))
}

func (d *Dispatcher) reserve(ctx context.Context, jobs []Job, observed time.Time) error {
	made, err := d.store.Reserve(ctx, d.config.Plan.Name, jobs, observed)
	for _, m := range made {
		log.Printf("dispatch %d: job %d (%s) to %s/%s", m.ID, m.JobID, m.Repository, m.Host, m.Slot)
	}
	return err
}

// refill gives a slot that just became free its next job without waiting for
// GitHub. The list may be a little old: a job that has started since then costs
// at worst one spare runner, which takes the next job or is removed.
func (d *Dispatcher) refill(ctx context.Context) error {
	now, err := d.store.Now(ctx)
	if err != nil {
		return err
	}
	d.mu.Lock()
	jobs, observed := d.waiting, d.observed
	d.mu.Unlock()
	if len(jobs) == 0 || now.Sub(observed) > time.Duration(d.config.PollSeconds)*time.Second+15*time.Second {
		return nil
	}
	return d.reserve(ctx, jobs, observed)
}

// serves reports whether any slot of the plan can run the job.
func (p Plan) serves(j Job) bool {
	for _, h := range p.Hosts {
		for _, s := range h.Slots {
			if s.Serves(j) {
				return true
			}
		}
	}
	return false
}

// Reconcile moves dispatches on. Both pods may do the same step twice: GitHub
// and Kubernetes calls are repeatable and each update checks the old state.
func (d *Dispatcher) Reconcile(ctx context.Context) error {
	return errors.Join(d.overdue(ctx), d.lost(ctx), d.leftover(ctx), d.kubernetes(ctx), d.machines(ctx), d.results(ctx))
}

// results reads how the jobs of ended dispatches went. It is only for display, so
// it waits when the request budget is low.
func (d *Dispatcher) results(ctx context.Context) error {
	if n := d.github.Remaining(); n >= 0 && n < 1500 {
		return nil
	}
	list, err := d.store.Unresolved(ctx)
	for _, x := range list {
		if x.RunnerID > 0 { // no poll saw its job
			ran, found, e := d.github.RunnerJob(ctx, x.Repository, x.JobID, x.RunnerID)
			if e == nil && found {
				e = d.store.Ran(ctx, []fleet.RunningJob{ran})
			}
			err = errors.Join(err, e)
			continue
		}
		job, found, e := d.github.Job(ctx, x.Repository, x.JobID)
		switch {
		case e != nil:
		case !found:
			e = d.store.SetResult(ctx, x.ID, fleet.JobResult{})
		case job.Status == "completed":
			e = d.store.SetResult(ctx, x.ID, job)
		}
		err = errors.Join(err, e)
	}
	return err
}

func (d *Dispatcher) overdue(ctx context.Context) error {
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	if err != nil {
		return err
	}
	slow, slowTimeout := []string{}, time.Duration(0)
	if k := d.config.Kubernetes; k != nil {
		slowTimeout = time.Duration(k.StartTimeoutSeconds) * time.Second
		for _, h := range plan.Hosts {
			if h.Kind == KindKubernetes {
				slow = append(slow, h.Name)
			}
		}
	}
	github := ""
	if h := plan.hosted(); h != nil && d.config.Hosted != nil {
		github = h.Name
	}
	list, err := d.store.Overdue(ctx, time.Duration(d.config.ClaimTimeoutSeconds)*time.Second, slowTimeout, slow, github)
	return errors.Join(err, d.expire(ctx, list, false))
}

// expire gives up on dispatches whose runner took no job in time. ask looks at
// the job first: one that no longer waits (cancelled, or taken by another
// runner) is no failure of the host.
func (d *Dispatcher) expire(ctx context.Context, list []Dispatch, ask bool) (err error) {
	for _, x := range list {
		if x.State == Reserved {
			err = errors.Join(err, d.store.End(ctx, x.ID, Reserved, Expired, "nobody collected it", false))
			continue
		}
		busy, gone, e := d.removeRunner(ctx, x)
		switch {
		case e != nil:
			err = errors.Join(err, e)
		case busy:
			err = errors.Join(err, d.store.RunnersBusy(ctx, []int64{x.RunnerID}))
		case gone:
			state, reason := Expired, "the runner took no job in time"
			if ask {
				if job, found, e := d.github.Job(ctx, x.Repository, x.JobID); e == nil && (!found || job.Status != "queued") {
					state, reason = Cancelled, "the job no longer waited"
				}
			}
			err = errors.Join(err, d.store.End(ctx, x.ID, Claimed, state, reason, true))
		}
	}
	return err
}

// removeRunner deletes a runner unless it has a job. A pod that died between
// registering the runner and storing its id leaves only the name.
func (d *Dispatcher) removeRunner(ctx context.Context, x Dispatch) (busy, gone bool, err error) {
	id := x.RunnerID
	if id == 0 {
		if id, err = d.github.FindRunner(ctx, d.config.Organization, x.RunnerName); err != nil {
			return false, false, err
		}
		if id == 0 {
			return false, true, nil
		}
		if err = d.store.SetRunner(ctx, x.ID, id); err != nil {
			return false, false, err
		}
	}
	// Deleting a runner that is already gone also succeeds, so look first: GitHub
	// removes a single-use runner by itself only after it ran a job.
	exists, _, err := d.github.RunnerExists(ctx, d.config.Organization, id)
	if err != nil {
		return false, false, err
	}
	if !exists {
		return false, true, d.store.RanUnseen(ctx, x.ID)
	}
	err = d.github.DeleteRunner(ctx, d.config.Organization, id)
	if errors.Is(err, fleet.ErrRunnerBusy) {
		return true, false, nil
	}
	return false, err == nil, err
}

// lost settles runners of hosts that no longer report. GitHub removes a
// single-use runner by itself when its job ends.
func (d *Dispatcher) lost(ctx context.Context) error {
	list, err := d.store.Lost(ctx)
	for _, x := range list {
		exists, _, e := d.github.RunnerExists(ctx, d.config.Organization, x.RunnerID)
		if e == nil && !exists {
			e = d.store.End(ctx, x.ID, Running, Done, "the host stopped reporting", true)
		}
		err = errors.Join(err, e)
	}
	return err
}

func (d *Dispatcher) leftover(ctx context.Context) error {
	list, err := d.store.Leftover(ctx)
	for _, x := range list {
		_, gone, e := d.removeRunner(ctx, x)
		if e == nil && gone {
			e = d.store.RunnerGone(ctx, x.ID)
		}
		err = errors.Join(err, e)
	}
	return err
}

func (d *Dispatcher) kubernetes(ctx context.Context) error {
	if d.kube == nil {
		return nil
	}
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for _, h := range plan.Hosts {
		ours[h.Name] = h.Kind == KindKubernetes
	}
	// The list of jobs is read after the dispatches: a dispatch that was claimed
	// then has its Job in the list, unless the Job is really gone.
	active, err := d.store.Active(ctx)
	if err != nil {
		return err
	}
	jobs, err := d.kube.List(ctx)
	if err != nil {
		return err
	}
	live := map[int64]bool{}
	for _, x := range active {
		live[x.ID] = true
		if !ours[x.Host] {
			continue
		}
		job, found := jobs[x.ID]
		switch {
		case x.State == Reserved && !found:
			err = errors.Join(err, d.launch(ctx, x))
		case x.State == Running && (!found || job.Finished):
			err = errors.Join(err, d.store.End(ctx, x.ID, Running, Done, "", false))
		case x.State != Running && found && job.Finished:
			err = errors.Join(err, d.store.End(ctx, x.ID, x.State, Failed, unseen, false))
		}
	}
	ended := []int64{}
	for id, job := range jobs {
		if !live[id] && !job.Finished {
			ended = append(ended, id)
		}
	}
	names, e := d.store.Removable(ctx, ended)
	err = errors.Join(err, e)
	for _, name := range names {
		err = errors.Join(err, d.kube.Delete(ctx, name))
	}
	return err
}

func (d *Dispatcher) launch(ctx context.Context, x Dispatch) error {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	token := hex.EncodeToString(raw[:])
	mine, err := d.store.SetToken(ctx, x.ID, Hash(token))
	if err != nil || !mine {
		return err
	}
	if err := d.kube.Start(ctx, x.ID, x.RunnerName, token); err != nil {
		return errors.Join(err, d.store.End(ctx, x.ID, Reserved, Failed, "Kubernetes refused the job", false))
	}
	return nil
}

// Hash is how tokens are stored.
func Hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// order registers the runner of a claimed dispatch.
func (d *Dispatcher) order(ctx context.Context, x Dispatch) (StartOrder, error) {
	fail := func(reason string, err error) (StartOrder, error) {
		return StartOrder{}, errors.Join(err, d.store.End(ctx, x.ID, Claimed, Failed, reason, false))
	}
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	if err != nil {
		return fail("no plan", err)
	}
	var slot *Slot
	for _, h := range plan.Hosts {
		for i := range h.Slots {
			if h.Name == x.Host && h.Slots[i].Name == x.Slot {
				slot = &h.Slots[i]
			}
		}
	}
	if slot == nil {
		return fail("the slot left the plan", nil)
	}
	group, err := d.group(ctx, slot.RunnerGroup)
	if err != nil {
		return fail("runner group not available", err)
	}
	id, config, err := d.github.JITConfig(ctx, d.config.Organization, group, x.RunnerName, slot.Labels)
	if err != nil {
		// The group may have been recreated with another id.
		d.mu.Lock()
		delete(d.groups, slot.RunnerGroup)
		d.mu.Unlock()
		return fail("GitHub did not register the runner", err)
	}
	if err := d.store.SetRunner(ctx, x.ID, id); err != nil {
		return fail("could not store the runner", err)
	}
	return StartOrder{Dispatch: x.ID, Slot: x.Slot, RunnerName: x.RunnerName, JITConfig: config}, nil
}

func (d *Dispatcher) group(ctx context.Context, name string) (int64, error) {
	d.mu.Lock()
	id, ok := d.groups[name]
	d.mu.Unlock()
	if ok {
		return id, nil
	}
	groups, err := d.github.Groups(ctx, d.config.Organization)
	if err != nil {
		return 0, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, g := range groups {
		d.groups[g.Name] = g.ID
	}
	if id, ok = d.groups[name]; !ok {
		return 0, fmt.Errorf("unknown runner group %q", name)
	}
	return id, nil
}
