package dispatch

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

var (
	nameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)
	labelRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	tokenRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	repoRe  = regexp.MustCompile(`^[^/\s]+/[^/\s]+$`)
)

// Validate checks a plan against the rules in docs/dispatch.md.
func (p Plan) Validate() error {
	if !nameRe.MatchString(p.Name) {
		return fmt.Errorf("plan: bad name %q", p.Name)
	}
	if p.Revision <= 0 {
		return fmt.Errorf("plan: revision must be positive")
	}
	if len(p.Tiers) < 1 || len(p.Tiers) > 16 {
		return fmt.Errorf("plan: need 1-16 tiers, got %d", len(p.Tiers))
	}
	if len(p.Hosts) < 1 || len(p.Hosts) > 32 {
		return fmt.Errorf("plan: need 1-32 hosts, got %d", len(p.Hosts))
	}
	names := map[string]bool{}
	tokens := map[string]bool{}
	for _, h := range p.Hosts {
		if !nameRe.MatchString(h.Name) {
			return fmt.Errorf("host: bad name %q", h.Name)
		}
		if names[h.Name] {
			return fmt.Errorf("host: duplicate name %q", h.Name)
		}
		names[h.Name] = true
		if h.ExclusiveIdleSeconds < 0 || h.ExclusiveIdleSeconds > 3600 {
			return fmt.Errorf("host %s: exclusive_idle_seconds out of range", h.Name)
		}
		switch h.Kind {
		case KindAgent:
			if !tokenRe.MatchString(h.TokenSHA256) {
				return fmt.Errorf("host %s: token_sha256 must be 64 hex digits", h.Name)
			}
			if tokens[h.TokenSHA256] {
				return fmt.Errorf("host %s: token_sha256 already used", h.Name)
			}
			tokens[h.TokenSHA256] = true
		case KindKubernetes:
			if h.TokenSHA256 != "" {
				return fmt.Errorf("host %s: kubernetes host takes no token_sha256", h.Name)
			}
		case KindGitHub:
			if h.TokenSHA256 != "" {
				return fmt.Errorf("host %s: github host takes no token_sha256", h.Name)
			}
			if p.hosted().Name != h.Name {
				return fmt.Errorf("host %s: at most one github host", h.Name)
			}
		default:
			return fmt.Errorf("host %s: unknown kind %q", h.Name, h.Kind)
		}
		if err := validateSlots(h); err != nil {
			return err
		}
	}
	tierNames := map[string]bool{}
	seen := map[string]bool{}
	for _, t := range p.Tiers {
		if !nameRe.MatchString(t.Name) {
			return fmt.Errorf("tier: bad name %q", t.Name)
		}
		if tierNames[t.Name] {
			return fmt.Errorf("tier: duplicate name %q", t.Name)
		}
		tierNames[t.Name] = true
		if t.OverflowDelaySeconds < 0 || t.OverflowDelaySeconds > 3600 {
			return fmt.Errorf("tier %s: overflow_delay_seconds out of range", t.Name)
		}
		if t.OnlyWithout != "" && (p.hosted() == nil || p.hosted().Name != t.OnlyWithout) {
			return fmt.Errorf("tier %s: only_without must name the github host", t.Name)
		}
		if len(t.Hosts) < 1 {
			return fmt.Errorf("tier %s: no hosts", t.Name)
		}
		for _, hn := range t.Hosts {
			if !names[hn] {
				return fmt.Errorf("tier %s: unknown host %q", t.Name, hn)
			}
			if seen[hn] {
				return fmt.Errorf("tier %s: host %q is already in another tier", t.Name, hn)
			}
			seen[hn] = true
		}
	}
	return nil
}

func validateSlots(h Host) error {
	if len(h.Slots) < 1 || len(h.Slots) > 16 {
		return fmt.Errorf("host %s: need 1-16 slots, got %d", h.Name, len(h.Slots))
	}
	exclusive := 0
	names := map[string]bool{}
	for _, s := range h.Slots {
		if !nameRe.MatchString(s.Name) {
			return fmt.Errorf("host %s: bad slot name %q", h.Name, s.Name)
		}
		if names[s.Name] {
			return fmt.Errorf("host %s: duplicate slot name %q", h.Name, s.Name)
		}
		names[s.Name] = true
		if s.Exclusive {
			exclusive++
		}
		if len(s.Labels) < 1 || len(s.Labels) > 32 {
			return fmt.Errorf("slot %s: need 1-32 labels, got %d", s.Name, len(s.Labels))
		}
		labels := map[string]bool{}
		for _, l := range s.Labels {
			if !labelRe.MatchString(l) {
				return fmt.Errorf("slot %s: bad label %q", s.Name, l)
			}
			key := strings.ToLower(l)
			if labels[key] {
				return fmt.Errorf("slot %s: duplicate label %q", s.Name, l)
			}
			labels[key] = true
		}
		if len(s.RunnerGroup) < 1 || len(s.RunnerGroup) > 128 {
			return fmt.Errorf("slot %s: runner_group must be 1-128 characters", s.Name)
		}
		if len(s.Repositories) < 1 {
			return fmt.Errorf("slot %s: at least one repository is required", s.Name)
		}
		for _, r := range s.Repositories {
			if !repoRe.MatchString(r) && (r != AllPrivate || h.Kind == KindGitHub) {
				return fmt.Errorf("slot %s: bad repository %q", s.Name, r)
			}
		}
	}
	if exclusive > 1 {
		return fmt.Errorf("host %s: at most one exclusive slot", h.Name)
	}
	return nil
}

// Serves reports whether the slot can run the job: every job label is among
// the slot labels and the repository is allowed, ignoring case.
func (s Slot) Serves(j Job) bool {
	if !s.hasLabels(j.Labels) {
		return false
	}
	repo := strings.ToLower(j.Repository)
	for _, r := range s.Repositories {
		if strings.ToLower(r) == repo || r == AllPrivate && j.Private && !j.Fork {
			return true
		}
	}
	return false
}

// hasLabels says whether the slot has all the labels a job asks for.
func (s Slot) hasLabels(asked []string) bool {
	for _, l := range asked {
		if !slices.ContainsFunc(s.Labels, func(own string) bool { return strings.EqualFold(own, l) }) {
			return false
		}
	}
	return len(asked) > 0
}

// hasLabels says whether any slot has them, whatever repositories it allows.
func (p Plan) hasLabels(asked []string) bool {
	for _, h := range p.Hosts {
		if slices.ContainsFunc(h.Slots, func(s Slot) bool { return s.hasLabels(asked) }) {
			return true
		}
	}
	return false
}

// Input is one dispatch pass over the queued jobs.
type Input struct {
	Plan      Plan
	Jobs      []Job
	Hosts     map[string]HostStatus
	Active    []Dispatch
	LastEnded map[string]time.Time
	Avoid     map[int64]map[string]bool
	Now       time.Time
	Hosted    int // machines the github host may start now; 0 also when it is out
}

// Assignment pairs a queued job with the slot it should start on.
type Assignment struct {
	Job  Job
	Host string
	Slot string
}

func slotKey(host, slot string) string { return host + "/" + slot }

// Assign walks tiers, hosts and slots in order for each queued job, oldest
// first, and takes the first free match. See docs/dispatch.md.
func Assign(in Input) []Assignment {
	taken := map[string]bool{}
	exclusive := map[string]bool{}
	for _, d := range in.Active {
		if !d.State.Active() {
			continue
		}
		key := slotKey(d.Host, d.Slot)
		taken[key] = true
		if in.isExclusive(d.Host, d.Slot) {
			exclusive[key] = true
		}
	}
	jobs := make([]Job, len(in.Jobs))
	copy(jobs, in.Jobs)
	sort.Slice(jobs, func(i, j int) bool {
		if !jobs[i].FirstSeen.Equal(jobs[j].FirstSeen) {
			return jobs[i].FirstSeen.Before(jobs[j].FirstSeen)
		}
		return jobs[i].ID < jobs[j].ID
	})
	var out []Assignment
	for _, job := range jobs {
		a, ok := in.place(job, taken, exclusive, true)
		if !ok && len(in.Avoid[job.ID]) > 0 {
			a, ok = in.place(job, taken, exclusive, false)
		}
		if !ok {
			continue
		}
		out = append(out, a)
		key := slotKey(a.Host, a.Slot)
		taken[key] = true
		if h := in.host(a.Host); h.Kind == KindGitHub {
			in.Hosted--
		}
		if in.isExclusive(a.Host, a.Slot) {
			exclusive[key] = true
		}
	}
	return out
}

// place finds the first free matching slot. skipAvoid leaves out hosts the
// job failed on; Assign retries without it when nothing else matches.
func (in Input) place(job Job, taken, exclusive map[string]bool, skipAvoid bool) (Assignment, bool) {
	avoid := in.Avoid[job.ID]
	for i, tier := range in.Plan.Tiers {
		if in.Now.Sub(job.FirstSeen) < in.delay(i, job) {
			continue
		}
		if in.skipped(tier, job) {
			continue
		}
		for _, hn := range tier.Hosts {
			h := in.host(hn)
			if h == nil || !in.live(*h) || !serves(*h, job) {
				continue
			}
			if skipAvoid && avoid[hn] {
				continue
			}
			for _, slot := range h.Slots {
				key := slotKey(hn, slot.Name)
				if !slot.Serves(job) || taken[key] {
					continue
				}
				if slot.Exclusive {
					if !in.exclusiveIdle(*h, slot.Name, taken) {
						continue
					}
				} else if hostHasExclusive(hn, exclusive) {
					continue
				}
				return Assignment{Job: job, Host: hn, Slot: slot.Name}, true
			}
		}
	}
	return Assignment{}, false
}

// delay is how long a job waits before it may use tier i. The configured time
// counts only while a live host of an earlier tier serves the job. Without one
// there is no wait, but jobs that could go to GitHub's machines, which cost
// money, still sit out a short restart of our own. In a tier used only without
// the github host, such jobs wait as long as they would for that host; the jobs
// of other repositories keep the tier's own time.
func (in Input) delay(i int, job Job) time.Duration {
	tier := in.Plan.Tiers[i]
	seconds := tier.OverflowDelaySeconds
	if g := in.host(tier.OnlyWithout); g != nil && serves(*g, job) {
		for _, t := range in.Plan.Tiers {
			if slices.Contains(t.Hosts, g.Name) {
				seconds = max(seconds, t.OverflowDelaySeconds)
			}
		}
	}
	delay := time.Duration(seconds) * time.Second
	if in.servesInTiers(in.Plan.Tiers[:i], job) {
		return delay
	}
	if g := in.Plan.hosted(); g != nil && serves(*g, job) {
		return min(delay, time.Minute)
	}
	return 0
}

// skipped reports whether the github host keeps the job out of the tier.
func (in Input) skipped(tier Tier, job Job) bool {
	g := in.host(tier.OnlyWithout)
	return g != nil && in.live(*g) && serves(*g, job)
}

// why says in words what a queued job waits for.
func (in Input) why(job Job) string {
	for i, tier := range in.Plan.Tiers {
		if in.skipped(tier, job) || !in.servesInTiers(in.Plan.Tiers[i:i+1], job) {
			continue
		}
		delay := in.delay(i, job)
		if in.Now.Sub(job.FirstSeen) >= delay {
			continue
		}
		if in.servesInTiers(in.Plan.Tiers[:i], job) {
			return fmt.Sprintf("earlier machines are busy; %s after %s", tier.Name, inWords(delay))
		}
		return fmt.Sprintf("no earlier machine can take it now; %s after %s", tier.Name, inWords(delay))
	}
	for i, tier := range in.Plan.Tiers {
		if !in.skipped(tier, job) && in.servesInTiers(in.Plan.Tiers[i:i+1], job) {
			return "all machines for it are busy"
		}
	}
	return "no machine can take it now"
}

// servesInTiers reports whether any live host in the tiers has a slot that
// serves the job, so a later tier may hold its overflow delay.
func (in Input) servesInTiers(tiers []Tier, job Job) bool {
	for _, tier := range tiers {
		for _, hn := range tier.Hosts {
			h := in.host(hn)
			if h != nil && in.live(*h) && serves(*h, job) {
				return true
			}
		}
	}
	return false
}

// serves reports whether any slot of the host can run the job.
func serves(h Host, job Job) bool {
	if h.Kind == KindGitHub && job.Fork {
		return false
	}
	for _, s := range h.Slots {
		if s.Serves(job) {
			return true
		}
	}
	return false
}

// exclusiveIdle reports whether every other slot of the host has been free
// long enough for the exclusive slot to start.
func (in Input) exclusiveIdle(h Host, skip string, taken map[string]bool) bool {
	for _, s := range h.Slots {
		if s.Name != skip && taken[slotKey(h.Name, s.Name)] {
			return false
		}
	}
	ended, ok := in.LastEnded[h.Name]
	if !ok {
		return true
	}
	idle := time.Duration(h.ExclusiveIdleSeconds) * time.Second
	return !ended.Add(idle).After(in.Now)
}

func hostHasExclusive(host string, exclusive map[string]bool) bool {
	for key := range exclusive {
		if strings.HasPrefix(key, host+"/") {
			return true
		}
	}
	return false
}

func (in Input) host(name string) *Host {
	for i := range in.Plan.Hosts {
		if in.Plan.Hosts[i].Name == name {
			return &in.Plan.Hosts[i]
		}
	}
	return nil
}

func (in Input) isExclusive(host, slot string) bool {
	h := in.host(host)
	if h == nil {
		return false
	}
	for _, s := range h.Slots {
		if s.Name == slot {
			return s.Exclusive
		}
	}
	return false
}

// live reports whether the host can take work right now.
func (in Input) live(h Host) bool {
	if h.Kind == KindKubernetes {
		return true
	}
	if h.Kind == KindGitHub {
		return in.Hosted > 0
	}
	st, ok := in.Hosts[h.Name]
	if !ok || !st.Ready {
		return false
	}
	return in.Now.Sub(st.Seen) <= HostFresh
}

// inWords writes a delay for people: "10 minutes", "90 seconds".
func inWords(d time.Duration) string {
	n, unit := int(d/time.Second), "second"
	if n > 0 && n%60 == 0 {
		n, unit = n/60, "minute"
	}
	if n != 1 {
		unit += "s"
	}
	return fmt.Sprint(n, " ", unit)
}
