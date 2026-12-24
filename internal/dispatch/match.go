package dispatch

import (
	"fmt"
	"regexp"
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
			if !repoRe.MatchString(r) {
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
	if len(j.Labels) == 0 {
		return false
	}
	labels := make(map[string]bool, len(s.Labels))
	for _, l := range s.Labels {
		labels[strings.ToLower(l)] = true
	}
	for _, l := range j.Labels {
		if !labels[strings.ToLower(l)] {
			return false
		}
	}
	repo := strings.ToLower(j.Repository)
	for _, r := range s.Repositories {
		if strings.ToLower(r) == repo {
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
		delay := time.Duration(tier.OverflowDelaySeconds) * time.Second
		if tier.OverflowDelaySeconds > 0 && in.Now.Sub(job.FirstSeen) < delay && in.servesInTiers(in.Plan.Tiers[:i], job) {
			continue
		}
		for _, hn := range tier.Hosts {
			h := in.host(hn)
			if h == nil || !in.live(*h) {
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

// servesInTiers reports whether any live host in the tiers has a slot that
// serves the job, so a later tier may hold its overflow delay.
func (in Input) servesInTiers(tiers []Tier, job Job) bool {
	for _, tier := range tiers {
		for _, hn := range tier.Hosts {
			h := in.host(hn)
			if h == nil || !in.live(*h) {
				continue
			}
			for _, s := range h.Slots {
				if s.Serves(job) {
					return true
				}
			}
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
	st, ok := in.Hosts[h.Name]
	if !ok || !st.Ready {
		return false
	}
	return in.Now.Sub(st.Seen) <= HostFresh
}
