package fleet

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/akayami/runner-orchard/internal/version"
)

type RunnerRef struct {
	Scope string `json:"scope"`
	ID    int64  `json:"id"`
}
type Memory struct {
	Total     uint64 `json:"total"`
	Used      uint64 `json:"used"`
	Available uint64 `json:"available"`
}
type Swap struct {
	Used  uint64 `json:"used"`
	Total uint64 `json:"total"`
	In    uint64 `json:"in"`
	Out   uint64 `json:"out"`
}
type Disk struct {
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}
type Power struct {
	AC        *bool `json:"ac,omitempty"`
	LidClosed *bool `json:"lid_closed,omitempty"`
	Active    *bool `json:"active,omitempty"`
	Healthy   *bool `json:"healthy,omitempty"`
}
type WorkerStatus struct {
	State        string     `json:"state"`
	PauseUntil   *time.Time `json:"pause_until,omitempty"`
	Busy         bool       `json:"busy"`
	Eligible     bool       `json:"eligible"`
	PowerWarning string     `json:"power_warning,omitempty"`
}

type Report struct {
	Schema         int           `json:"schema"`
	ID             string        `json:"id"`
	Name           string        `json:"name"`
	OS             string        `json:"os"`
	OSVersion      string        `json:"os_version,omitempty"`
	Arch           string        `json:"arch"`
	Cores          int           `json:"cores"`
	CPU            *float64      `json:"cpu,omitempty"`
	CPUPeak        *float64      `json:"cpu_peak,omitempty"`
	Memory         *Memory       `json:"memory,omitempty"`
	Swap           *Swap         `json:"swap,omitempty"`
	Disk           *Disk         `json:"disk,omitempty"`
	Load           *float64      `json:"load,omitempty"`
	Uptime         uint64        `json:"uptime_seconds"`
	Power          *Power        `json:"power,omitempty"`
	Worker         *WorkerStatus `json:"worker,omitempty"`
	Runners        []RunnerRef   `json:"runners"`
	Drained        *bool         `json:"drained,omitempty"`
	ServiceHealthy *bool         `json:"service_healthy,omitempty"`
	Slots          *SlotsReport  `json:"slots,omitempty"`
}

// SlotState is one runner slot's gate state.
type SlotState struct {
	State   string  `json:"state"`
	Wanted  string  `json:"wanted,omitempty"`
	Seconds float64 `json:"seconds"`
	// Runner references the GitHub runner of this slot, when the collector
	// knows it; Exclusive marks the gate's exclusive slot.
	Runner    *RunnerRef `json:"runner,omitempty"`
	Exclusive bool       `json:"exclusive,omitempty"`
}

// LockStats summarises the host-lock watchdog.
type LockStats struct {
	OldestWaitSeconds float64 `json:"oldest_wait_seconds"`
	Waiting           int     `json:"waiting"`
	Orphans           int     `json:"orphans"`
	Unsure            int     `json:"unsure"`
}

// SlotSource is one slots state file (gate or watchdog). A missing,
// unreadable or malformed file is reported as unavailable, never healthy.
type SlotSource struct {
	Available  bool                 `json:"available"`
	AgeSeconds float64              `json:"age_seconds"`
	Slots      map[string]SlotState `json:"slots,omitempty"`
	Lock       *LockStats           `json:"lock,omitempty"`
}

// SlotsReport carries the optional slot state of a host.
type SlotsReport struct {
	Gate     *SlotSource `json:"gate,omitempty"`
	Watchdog *SlotSource `json:"watchdog,omitempty"`
}
type Host struct {
	Report
	// Version is the collector build, taken from its User-Agent; empty for
	// collectors that predate version reporting.
	Version  string    `json:"version,omitempty"`
	Received time.Time `json:"received"`
	Stale    bool      `json:"stale"`
	// onlineSince records when the worker last transitioned to online; it is
	// internal and used to decide whether a runner poll can prove a label
	// was present.
	onlineSince time.Time
}
type Point struct {
	Time   time.Time `json:"time"`
	CPU    *float64  `json:"cpu,omitempty"`
	Peak   *float64  `json:"cpu_peak,omitempty"`
	Memory *Memory   `json:"memory,omitempty"`
	Swap   *Swap     `json:"swap,omitempty"`
	Disk   *Disk     `json:"disk,omitempty"`
}
type Runner struct {
	Availability string     `json:"availability,omitempty"`
	Scope        string     `json:"scope"`
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	OS           string     `json:"os"`
	Status       string     `json:"status"`
	Busy         bool       `json:"busy"`
	Labels       []string   `json:"labels"`
	SingleUse    bool       `json:"single_use,omitempty"` // registered for one job (JIT)
	HostID       string     `json:"host_id,omitempty"`
	Job          *RunnerJob `json:"job,omitempty"`
	JobUnknown   string     `json:"job_unknown,omitempty"`
	// Platform and SetHost are display-only hints from the console's
	// runner_sets config for runners without labels.
	Platform string `json:"platform,omitempty"`
	SetHost  string `json:"set_host,omitempty"`
}

// GroupSnapshot is one scope's runner-group state from a single refresh:
// group names by id, and runner membership by runner id. Membership comes
// from the group-runners endpoints because the runner list carries no group.
type GroupSnapshot struct {
	Names   map[int64]string
	Members map[int64]string
}
type Job struct {
	ID         int64  `json:"id"`
	RunID      int64  `json:"run_id"`
	Attempt    int    `json:"attempt"`
	Repo       string `json:"repository"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	RunnerID   int64  `json:"runner_id"`
	RunnerName string `json:"runner_name"`
	Branch     string `json:"branch,omitempty"`
	URL        string `json:"url"`
	Started    string `json:"started"`
}

// RunnerJob is the job a busy runner is currently running, attached by the
// console from the watched repositories.
type RunnerJob struct {
	Repository string `json:"repository"`
	Name       string `json:"name"`
	Branch     string `json:"branch,omitempty"`
	Started    string `json:"started"`
	URL        string `json:"url"`
}
type Source struct {
	Updated *time.Time `json:"updated,omitempty"`
	Error   string     `json:"error,omitempty"`
	Stale   bool       `json:"stale"`
}
type View struct {
	Time           time.Time         `json:"time"`
	ConsoleVersion string            `json:"console_version"`
	Hosts          []Host            `json:"hosts"`
	Runners        []Runner          `json:"runners"`
	Jobs           []Job             `json:"jobs"`
	Sources        map[string]Source `json:"sources"`
}
type State struct {
	mu           sync.RWMutex
	hosts        map[string]Host
	history      map[string][]Point
	runners      map[string][]Runner
	jobs         map[string][]Job
	sources      map[string]Source
	groups       map[string]GroupSnapshot
	groupSources map[string]Source
	busySince    map[string]map[int64]time.Time // scope -> runner id
	now          func() time.Time
	maxHosts     int
}

func New() *State {
	return &State{hosts: map[string]Host{}, history: map[string][]Point{}, runners: map[string][]Runner{}, jobs: map[string][]Job{}, sources: map[string]Source{}, groups: map[string]GroupSnapshot{}, groupSources: map[string]Source{}, busySince: map[string]map[int64]time.Time{}, now: time.Now, maxHosts: 128}
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var scope = regexp.MustCompile(`^(orgs/[a-zA-Z0-9_-]+|repos/[a-zA-Z0-9_-]+/[a-zA-Z0-9_.-]+)$`)

func ValidScope(s string) bool { return len(s) <= 256 && scope.MatchString(s) }
func finite(p *float64) bool {
	return p == nil || (!math.IsNaN(*p) && !math.IsInf(*p, 0) && *p >= 0 && *p <= 100)
}

var slotName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// Validate strictly checks the optional slots object. Reports without it stay
// valid; a malformed one is rejected.
func (s *SlotsReport) Validate() error {
	if s == nil {
		return nil
	}
	for _, src := range []*SlotSource{s.Gate, s.Watchdog} {
		if src == nil {
			continue
		}
		if math.IsNaN(src.AgeSeconds) || math.IsInf(src.AgeSeconds, 0) || src.AgeSeconds < 0 || src.AgeSeconds > 1e9 {
			return errors.New("invalid slot source age")
		}
		if !src.Available {
			// Unavailable sources carry no data and are never healthy.
			if len(src.Slots) > 0 || src.Lock != nil {
				return errors.New("unavailable slot source carries data")
			}
			continue
		}
		if len(src.Slots) > 16 {
			return errors.New("too many slots")
		}
		for name, slot := range src.Slots {
			if !slotName.MatchString(name) {
				return errors.New("invalid slot name")
			}
			switch slot.State {
			case "idle", "busy", "stopped", "unknown":
			default:
				return errors.New("invalid slot state")
			}
			switch slot.Wanted {
			case "", "online", "offline":
			default:
				return errors.New("invalid slot wanted")
			}
			if math.IsNaN(slot.Seconds) || math.IsInf(slot.Seconds, 0) || slot.Seconds < 0 || slot.Seconds > 1e9 {
				return errors.New("invalid slot seconds")
			}
			if slot.Runner != nil && (!ValidScope(slot.Runner.Scope) || slot.Runner.ID <= 0) {
				return errors.New("invalid slot runner reference")
			}
		}
		if src.Lock != nil {
			l := src.Lock
			if math.IsNaN(l.OldestWaitSeconds) || math.IsInf(l.OldestWaitSeconds, 0) || l.OldestWaitSeconds < 0 || l.OldestWaitSeconds > 1e9 {
				return errors.New("invalid lock wait")
			}
			for _, n := range []int{l.Waiting, l.Orphans, l.Unsure} {
				if n < 0 || n > 1e6 {
					return errors.New("invalid lock count")
				}
			}
		}
	}
	return nil
}
func (s *State) Ingest(r Report) error { return s.IngestVersion(r, "") }

// IngestVersion records a report together with the reporting collector's
// version, which must already be validated (see version.FromUserAgent).
func (s *State) IngestVersion(r Report, collectorVersion string) error {
	if r.Schema != 1 || !identifier.MatchString(r.ID) || len(r.Name) < 1 || len(r.Name) > 128 || len(r.OS) > 32 || len(r.OSVersion) > 128 || len(r.Arch) > 32 || r.Cores < 1 || r.Cores > 4096 || len(r.Runners) > 32 || !finite(r.CPU) || !finite(r.CPUPeak) {
		return errors.New("invalid host report")
	}
	if r.Worker != nil {
		if len(r.Worker.PowerWarning) > 128 {
			return errors.New("invalid worker power warning")
		}
		switch r.Worker.State {
		case "starting", "online", "eligible", "paused", "pause-requested", "checking-eligibility",
			"draining-paused", "draining-battery", "unknown-power", "offline-error":
		default:
			return errors.New("invalid worker status")
		}
	}
	if r.Load != nil && (math.IsNaN(*r.Load) || math.IsInf(*r.Load, 0) || *r.Load < 0 || *r.Load > 1e6) {
		return errors.New("invalid load")
	}
	if r.Memory != nil && (r.Memory.Used > r.Memory.Total || r.Memory.Available > r.Memory.Total) {
		return errors.New("invalid memory counters")
	}
	if r.Disk != nil && r.Disk.Free > r.Disk.Total {
		return errors.New("invalid disk counters")
	}
	if r.Swap != nil && r.Swap.Used > r.Swap.Total {
		return errors.New("invalid swap counters")
	}
	for _, ref := range r.Runners {
		if !ValidScope(ref.Scope) || ref.ID <= 0 {
			return errors.New("invalid runner reference")
		}
	}
	if err := r.Slots.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.hosts[r.ID]; !ok && len(s.hosts) >= s.maxHosts {
		return errors.New("host limit reached")
	}
	now := s.now().UTC()
	onlineSince := s.hosts[r.ID].onlineSince
	if r.Worker != nil && r.Worker.State == "online" {
		prev := s.hosts[r.ID]
		// A transition is only continuous while reports keep arriving within
		// the freshness window; a gap restarts it.
		if onlineSince.IsZero() || prev.Worker == nil || prev.Worker.State != "online" || now.Sub(prev.Received) > hostFreshWindow {
			onlineSince = now
		}
	}
	s.hosts[r.ID] = Host{Report: r, Version: collectorVersion, Received: now, onlineSince: onlineSince}
	points := s.history[r.ID]
	cutoff := now.Add(-2 * time.Hour)
	i := 0
	for i < len(points) && points[i].Time.Before(cutoff) {
		i++
	}
	points = points[i:]
	// Bound points even if a collector sends faster than the expected 15 seconds.
	if len(points) >= 480 {
		points = points[len(points)-479:]
	}
	points = append(points, Point{Time: now, CPU: r.CPU, Peak: r.CPUPeak, Memory: r.Memory, Swap: r.Swap, Disk: r.Disk})
	s.history[r.ID] = points
	return nil
}
func (s *State) Update(key string, runners []Runner, jobs []Job, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.sources[key]
	if err != nil {
		old.Error = err.Error()
		old.Stale = true
		s.sources[key] = old
		return
	}
	now := s.now().UTC()
	s.sources[key] = Source{Updated: &now}
	if runners != nil {
		// Track since when each runner is busy, so the console can tell "job not
		// known yet" from "no job watched". Rebuilt on every poll: short-lived
		// runners must not accumulate.
		since := map[int64]time.Time{}
		for _, r := range runners {
			if r.Busy {
				since[r.ID] = now
				if known, ok := s.busySince[key][r.ID]; ok {
					since[r.ID] = known
				}
			}
		}
		s.busySince[key] = since
		s.runners[key] = runners
	}
	if jobs != nil {
		s.jobs[key] = jobs
	}
}

// KeepJobs forgets the jobs of repositories that are no longer watched.
func (s *State) KeepJobs(repos []string) {
	keep := map[string]bool{}
	for _, r := range repos {
		keep["jobs/"+r] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.sources {
		if strings.HasPrefix(key, "jobs/") && !keep[key] {
			delete(s.sources, key)
			delete(s.jobs, key)
		}
	}
}

// UpdateGroups records a background runner-group snapshot for a scope. Any
// error marks the snapshot not fresh at once; the last names are kept.
func (s *State) UpdateGroups(scope string, snapshot GroupSnapshot, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.groupSources[scope]
	if err != nil {
		old.Error = err.Error()
		old.Stale = true
		s.groupSources[scope] = old
		return
	}
	now := s.now().UTC()
	s.groupSources[scope] = Source{Updated: &now}
	s.groups[scope] = snapshot
}

// GroupSource returns the last group snapshot for a scope and its freshness.
func (s *State) GroupSource(scope string) (GroupSnapshot, Source) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snapshot := s.groups[scope]
	source := s.groupSources[scope]
	source.Stale = source.Error != "" || source.Updated == nil || s.now().Sub(*source.Updated) > GroupMaxAge
	return snapshot, source
}

// HostOnlineSince reports when the host's worker last transitioned to
// online; zero when it never did.
func (s *State) HostOnlineSince(id string) time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hosts[id].onlineSince
}

// SetClock replaces the state clock. Intended for tests that need to age
// snapshots without waiting.
func (s *State) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// availability describes admission separately from the runner's GitHub connection and job state.
func availability(r Runner, host Host, source Source, now time.Time) string {
	has := func(label string) bool {
		return slices.ContainsFunc(r.Labels, func(s string) bool { return strings.EqualFold(s, label) })
	}
	if !has("orchard-managed") {
		return ""
	}
	// A slot the gate switched off is off-by-gate even while GitHub still
	// shows the runner online; a busy runner is never off-by-gate.
	if !r.Busy && offByGate(r, host, now) {
		return "off-by-gate"
	}
	if source.Error != "" || source.Updated == nil || now.Sub(*source.Updated) > 90*time.Second || host.Power == nil || host.Power.AC == nil || now.Sub(host.Received) > 45*time.Second {
		return "unknown"
	}
	busy := r.Busy || host.Worker != nil && host.Worker.Busy
	if !*host.Power.AC {
		if busy {
			return "finishing-on-battery"
		}
		return "battery"
	}
	if host.Drained != nil && *host.Drained || host.Worker != nil && host.Worker.PauseUntil != nil && host.Worker.PauseUntil.After(now) {
		return "paused"
	}
	if r.Status != "online" {
		return "offline"
	}
	if busy {
		return "busy"
	}
	if (has("apple-build") || has("windows-build")) && (host.Worker == nil || host.Worker.Eligible) {
		return "ready"
	}
	// Linux workers have no Orchard admission control of their own: plugged
	// in, online and idle means they can take the next job.
	if strings.EqualFold(r.OS, "linux") && host.Worker == nil {
		return "ready"
	}
	return "waiting"
}

// offByGate reports whether the host's gate has switched this runner's slot off.
func offByGate(r Runner, host Host, now time.Time) bool {
	age := now.Sub(host.Received)
	if host.Slots == nil || host.Slots.Gate == nil || !host.Slots.Gate.Available || age > hostFreshWindow ||
		age.Seconds()+host.Slots.Gate.AgeSeconds > 90 {
		return false
	}
	for _, slot := range host.Slots.Gate.Slots {
		if slot.Runner != nil && slot.Runner.ID == r.ID && strings.EqualFold(slot.Runner.Scope, r.Scope) {
			return slot.State == "stopped" && slot.Wanted != "online" || slot.State == "unknown" && slot.Wanted == "offline"
		}
	}
	return false
}

// CapabilityDriftMargin is the minimum gap between the last successful
// runner poll of a scope and the latest online report from the host before a
// missing capability label counts as drift: the poll must have seen the label
// missing, and a later report must still show the worker online.
const CapabilityDriftMargin = 5 * time.Second

// hostFreshWindow is the telemetry freshness window used for availability
// and for deciding whether an online report continues a known transition.
const hostFreshWindow = 45 * time.Second

// CapabilityLabelReason decides whether a missing capability label on a
// bound worker is genuinely withdrawn, provable drift, or unknown. hostStale
// applies the 45 s telemetry freshness rule; onlineSince is when the worker
// last transitioned to online; lastPoll is the last successful runner poll
// of the scope (zero when never polled).
func CapabilityLabelReason(host Host, hostStale bool, onlineSince, lastPoll, now time.Time) string {
	if hostStale || host.Received.IsZero() || host.Power == nil || host.Power.AC == nil {
		return "host telemetry stale or missing"
	}
	if host.Drained != nil && *host.Drained {
		return "withdrawn"
	}
	if host.Worker != nil && host.Worker.PauseUntil != nil && host.Worker.PauseUntil.After(now) {
		return "withdrawn"
	}
	if !*host.Power.AC {
		return "withdrawn"
	}
	if host.Worker == nil {
		return "no worker telemetry"
	}
	switch host.Worker.State {
	case "paused", "draining-paused", "draining-battery":
		return "withdrawn"
	case "online":
		if onlineSince.IsZero() {
			return "online transition untracked"
		}
		if !lastPoll.IsZero() && onlineSince.After(lastPoll) {
			return "poll older than online transition"
		}
		if !lastPoll.IsZero() && host.Received.Before(lastPoll.Add(CapabilityDriftMargin)) {
			return "telemetry older than runner poll"
		}
		return "drift"
	case "starting", "checking-eligibility", "offline-error", "unknown-power":
		return "worker state " + host.Worker.State
	case "eligible":
		return "listener not started"
	}
	return "worker state " + host.Worker.State
}

func (s *State) Snapshot() View {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now().UTC()
	v := View{Time: now, ConsoleVersion: version.String(), Hosts: []Host{}, Runners: []Runner{}, Jobs: []Job{}, Sources: map[string]Source{}}
	refs := map[RunnerRef][]string{}
	for _, host := range s.hosts {
		host.Stale = now.Sub(host.Received) > 45*time.Second
		v.Hosts = append(v.Hosts, host)
		for _, ref := range host.Runners {
			refs[ref] = append(refs[ref], host.ID)
		}
	}
	fresh := map[string]bool{}
	for key, source := range s.sources {
		source.Stale = source.Error != "" || source.Updated == nil || now.Sub(*source.Updated) > 90*time.Second
		v.Sources[key] = source
		fresh[key] = !source.Stale
	}
	for key, list := range s.runners {
		for _, r := range list {
			matches := refs[RunnerRef{r.Scope, r.ID}]
			if len(matches) == 1 {
				r.HostID = matches[0]
			}
			r.Availability = availability(r, s.hosts[r.HostID], s.sources[key], now)
			if r.Busy {
				s.attachJob(&r, key, fresh, now)
			}
			v.Runners = append(v.Runners, r)
		}
	}
	for _, list := range s.jobs {
		v.Jobs = append(v.Jobs, list...)
	}
	sort.Slice(v.Hosts, func(i, j int) bool { return v.Hosts[i].Name < v.Hosts[j].Name })
	sort.Slice(v.Runners, func(i, j int) bool {
		return v.Runners[i].Scope+v.Runners[i].Name < v.Runners[j].Scope+v.Runners[j].Name
	})
	return v
}

// attachJob fills the job of a busy runner from the watched repositories of its
// organization, or says why it is not known. The caller holds the lock.
func (s *State) attachJob(r *Runner, runnerKey string, fresh map[string]bool, now time.Time) {
	r.JobUnknown = "not-watched"
	org, ok := strings.CutPrefix(r.Scope, "orgs/")
	if !ok {
		return
	}
	prefix := strings.ToLower("jobs/" + org + "/")
	watched, pending := false, false
	var best *Job
	for key := range s.sources { // also repositories whose first poll failed
		if !strings.HasPrefix(strings.ToLower(key), prefix) {
			continue
		}
		watched = true
		if !fresh[key] {
			pending = true
			continue
		}
		for i := range s.jobs[key] {
			j := &s.jobs[key][i]
			if j.Status == "in_progress" && j.RunnerID == r.ID && (best == nil || j.Started > best.Started) {
				best = j
			}
		}
	}
	if best != nil {
		r.JobUnknown = ""
		r.Job = &RunnerJob{Repository: best.Repo, Name: best.Name, Branch: best.Branch, Started: best.Started, URL: best.URL}
		return
	}
	since, seen := s.busySince[runnerKey][r.ID]
	if watched && (pending || seen && now.Sub(since) < 90*time.Second) {
		r.JobUnknown = "pending"
	}
}

func (s *State) History(id string, minutes int) ([]Point, error) {
	if minutes < 1 || minutes > 120 {
		return nil, errors.New("minutes must be between 1 and 120")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.hosts[id]; !ok {
		return nil, errors.New("host not found")
	}
	out := []Point{}
	cutoff := s.now().Add(-time.Duration(minutes) * time.Minute)
	for _, p := range s.history[id] {
		if !p.Time.Before(cutoff) {
			out = append(out, p)
		}
	}
	return out, nil
}
