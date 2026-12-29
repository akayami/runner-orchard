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
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
)

var hostedKey, _ = rsa.GenerateKey(rand.Reader, 3072)

func hostedPublic() string {
	der, _ := x509.MarshalPKIXPublicKey(&hostedKey.PublicKey)
	return base64.StdEncoding.EncodeToString(der)
}

func open(t *testing.T, sealed, runner string) (string, error) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := rsa.DecryptOAEP(sha256.New(), nil, hostedKey, raw[:384], nil)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(secret)
	gcm, _ := cipher.NewGCM(block)
	text, err := gcm.Open(nil, raw[384:396], raw[396:], []byte(runner))
	return string(text), err
}

func TestSeal(t *testing.T) {
	a, err := Seal(hostedPublic(), "runner-1", "secret")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Seal(hostedPublic(), "runner-1", "secret")
	if a == b || strings.Contains(a, "secret") {
		t.Fatal("not sealed freshly")
	}
	if text, err := open(t, a, "runner-1"); err != nil || text != "secret" {
		t.Fatal(text, err)
	}
	if _, err := open(t, a, "runner-2"); err == nil {
		t.Fatal("accepted for another runner")
	}
	small, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&small.PublicKey)
	for _, key := range []string{"", "x", "AAAA", base64.StdEncoding.EncodeToString(der)} {
		if _, err := Seal(key, "r", "secret"); err == nil {
			t.Errorf("accepted key %.8q", key)
		}
	}
}

func hostedPlan() Plan {
	slot := func(name string, labels ...string) Slot {
		return Slot{Name: name, Labels: append([]string{"self-hosted"}, labels...), RunnerGroup: "builds", Repositories: []string{"example/app"}}
	}
	big := slot("big", "heavy")
	big.FreeDisk = true
	return Plan{Name: "default", Revision: 1, Hosts: []Host{
		{Name: "desk", Kind: KindAgent, TokenSHA256: Hash("a"), Slots: []Slot{slot("one", "build")}},
		{Name: "laptop", Kind: KindAgent, TokenSHA256: Hash("b"), Slots: []Slot{slot("one", "build", "heavy")}},
		{Name: "github", Kind: KindGitHub, Slots: []Slot{slot("small", "build"), big}},
		{Name: "cluster", Kind: KindKubernetes, Slots: []Slot{slot("pod", "build", "heavy", "cluster")}}},
		Tiers: []Tier{{Name: "first", Hosts: []string{"desk"}}, {Name: "second", Hosts: []string{"laptop"}},
			{Name: "github", Hosts: []string{"github"}, OverflowDelaySeconds: 600},
			{Name: "cluster", Hosts: []string{"cluster"}, OverflowDelaySeconds: 60, OnlyWithout: "github"}}}
}

func TestHostedTiers(t *testing.T) {
	now := time.Now()
	busy := func(names ...string) (out []Dispatch) {
		for _, n := range names {
			host, slot, _ := strings.Cut(n, "/")
			out = append(out, Dispatch{Host: host, Slot: slot, State: Running})
		}
		return out
	}
	own := busy("desk/one", "laptop/one")
	for _, c := range []struct {
		name   string
		labels string
		waited time.Duration
		live   string
		active []Dispatch
		hosted bool
		fork   bool
		want   string // host/slot, "" when it waits
		why    string // part of the reason
	}{
		{"own machine free", "build", 0, "desk laptop", nil, true, false, "desk/one", ""},
		{"own busy, too early", "build", 9 * time.Minute, "desk laptop", own, true, false, "", "busy; github after 10 minutes"},
		{"own busy, GitHub after 10 min", "build", 10 * time.Minute, "desk laptop", own, true, false, "github/small", ""},
		{"none connected, grace", "build", 50 * time.Second, "", nil, true, false, "", "no earlier machine can take it now; github after 1 minute"},
		{"none connected, GitHub after a minute", "build", time.Minute, "", nil, true, false, "github/small", ""},
		{"heavy: only the laptop counts", "heavy", time.Minute, "desk", nil, true, false, "github/big", ""},
		{"heavy: laptop busy", "heavy", time.Minute, "desk laptop", own, true, false, "", "busy; github after 10 minutes"},
		{"GitHub busy: k3s stays out", "build", time.Hour, "desk laptop", append(busy("github/small"), own...), true, false, "", "all machines for it are busy"},
		{"GitHub out: k3s after 10 min", "build", 10 * time.Minute, "desk laptop", own, false, false, "cluster/pod", ""},
		{"GitHub out: not before", "build", 9 * time.Minute, "desk laptop", own, false, false, "", "busy; cluster after 10 minutes"},
		{"GitHub out, none connected: grace", "build", 50 * time.Second, "", nil, false, false, "", "cluster after 1 minute"},
		{"GitHub out, none connected: no second wait", "build", time.Minute, "", nil, false, false, "cluster/pod", ""},
		{"cluster label at once", "cluster", 0, "desk laptop", own, true, false, "cluster/pod", ""},
		{"fork never on GitHub", "build", 10 * time.Minute, "desk laptop", own, true, true, "cluster/pod", ""},
		{"nothing serves it", "other", time.Hour, "desk laptop", nil, true, false, "", "no machine can take it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := Job{ID: 1, Repository: "example/app", Labels: []string{c.labels}, Fork: c.fork, FirstSeen: now.Add(-c.waited)}
			in := Input{Plan: hostedPlan(), Jobs: []Job{job}, Hosts: liveStatus(strings.Fields(c.live)...), Active: c.active, Now: now}
			if c.hosted {
				in.Hosted = 5
			}
			for n, h := range in.Hosts {
				h.Seen = now
				in.Hosts[n] = h
			}
			got := ""
			for _, a := range Assign(in) {
				got = a.Host + "/" + a.Slot
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
			if why := in.why(job); !strings.Contains(why, c.why) {
				t.Errorf("why: %q", why)
			}
		})
	}
}

// A repository that is not set up for GitHub keeps the last tier as before.
func TestHostedOtherRepository(t *testing.T) {
	now := time.Now()
	plan := hostedPlan()
	for i, h := range plan.Hosts {
		if h.Kind != KindGitHub {
			for j := range h.Slots {
				plan.Hosts[i].Slots[j].Repositories = []string{"example/app", "example/other"}
			}
		}
	}
	busy := []Dispatch{{Host: "desk", Slot: "one", State: Running}, {Host: "laptop", Slot: "one", State: Running}}
	for _, c := range []struct {
		live   string
		label  string
		waited time.Duration
		want   int
	}{
		{"desk laptop", "build", 59 * time.Second, 0},
		{"desk laptop", "build", time.Minute, 1},
		{"desk laptop", "heavy", time.Minute, 1},
		{"", "build", 0, 1},
		{"desk", "heavy", 0, 1},
	} {
		for _, room := range []int{0, 5} {
			in := Input{Plan: plan, Hosts: liveStatus(strings.Fields(c.live)...), Active: busy, Hosted: room, Now: now,
				Jobs: []Job{{ID: 1, Repository: "example/other", Labels: []string{c.label}, FirstSeen: now.Add(-c.waited)}}}
			for n, h := range in.Hosts {
				h.Seen = now
				in.Hosts[n] = h
			}
			got := Assign(in)
			if len(got) != c.want || len(got) == 1 && got[0].Host != "cluster" {
				t.Errorf("%+v, room %d: %+v", c, room, got)
			}
		}
	}
}

func TestHostedConfig(t *testing.T) {
	good := func() Config {
		return Config{Listen: ":0", AllowedHosts: []string{"h"}, Organization: "example", Repositories: []string{"example/app"}, Plan: hostedPlan(),
			Kubernetes: &KubeConfig{Namespace: "n", ClaimURL: "http://d", Template: []byte(`{"spec":{"containers":[{"name":"runner"}]}}`)},
			Hosted:     &Hosted{Workflow: "runner.yml", Ref: "main", PublicKeys: map[string]string{"example/app": hostedPublic()}, MonthLimitUSD: 9, DayLimitUSD: 2}}
	}
	c := good()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"no settings":     func(c *Config) { c.Hosted = nil },
		"no key":          func(c *Config) { c.Hosted.PublicKeys = nil },
		"no limit":        func(c *Config) { c.Hosted.MonthLimitUSD = 0 },
		"day above month": func(c *Config) { c.Hosted.DayLimitUSD = 10 },
		"workflow path":   func(c *Config) { c.Hosted.Workflow = "../x.yml" },
		"only_without":    func(c *Config) { c.Plan.Tiers[3].OnlyWithout = "laptop" },
		"two hosts":       func(c *Config) { c.Plan.Hosts[0].Kind, c.Plan.Hosts[0].TokenSHA256 = KindGitHub, "" },
	} {
		c := good()
		change(&c)
		if c.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// hostedRig is a rig whose own host is offline, so jobs go to GitHub.
func hostedRig(t *testing.T) *rig {
	r := newRig(t)
	settings := &Hosted{Workflow: "runner.yml", Ref: "main", PublicKeys: map[string]string{"example/app": hostedPublic()}, MonthLimitUSD: 9, DayLimitUSD: 2}
	labels := []string{"self-hosted", "build"}
	slot := func(name string) Slot {
		return Slot{Name: name, Labels: labels, RunnerGroup: "builds", Repositories: []string{"example/app"}, FreeDisk: name == "b"}
	}
	plan := r.pods[0].config.Plan
	plan.Revision = 2
	plan.Hosts = append(slices.Clone(plan.Hosts), Host{Name: "github", Kind: KindGitHub, Slots: []Slot{slot("a"), slot("b")}})
	plan.Tiers = []Tier{plan.Tiers[0], {Name: "github", Hosts: []string{"github"}, OverflowDelaySeconds: 600},
		{Name: "last", Hosts: []string{"cluster"}, OverflowDelaySeconds: 600, OnlyWithout: "github"}}
	for _, p := range r.pods {
		p.config.Plan, p.config.Hosted, p.store.hosted = plan, settings, settings
		if err := p.config.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := p.store.SavePlan(t.Context(), plan); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *rig) hostedState() HostedState {
	r.t.Helper()
	s := r.pods[0].store
	now, _ := s.Now(context.Background())
	v, err := s.hostedState(context.Background(), s.pool, "github", now)
	if err != nil {
		r.t.Fatal(err)
	}
	return v
}

func (r *rig) spent(month, day float64, age time.Duration) {
	r.t.Helper()
	s := r.pods[0].store
	now, _ := s.Now(context.Background())
	if err := s.SaveUsage(context.Background(), fleet.Usage{Month: month, Day: day}, now.Add(-age)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) waited(ids ...int64) {
	r.t.Helper()
	r.queue(ids...)
	r.poll()
	r.later("61 seconds")
	r.poll()
}

func TestHostedRunsOneJob(t *testing.T) {
	r := hostedRig(t)
	r.spent(1, 0, 0)
	r.queue(1)
	r.poll()
	r.want("")
	r.waited(1)
	r.want("1:github/a:reserved")
	r.reconcile()
	r.want("1:github/a:claimed")
	if len(r.github.started) != 1 {
		t.Fatalf("started %d machines", len(r.github.started))
	}
	in := r.github.started[0]
	config, err := open(t, in["config"], in["runner"])
	if err != nil || config != "jit-secret-"+in["runner"] || in["free_disk"] != "false" {
		t.Fatal(config, err, in["free_disk"])
	}
	id := r.github.next
	r.github.set(func() { r.github.busy[id] = true; r.github.queue = nil })
	r.poll()
	r.want("1:github/a:running")
	r.later("40 seconds")
	r.reconcile()
	r.want("1:github/a:running")
	r.github.set(func() { delete(r.github.busy, id); delete(r.github.names, id) })
	r.later("40 seconds")
	r.reconcile()
	r.want("1:github/a:done")
}

func TestHostedLostMachine(t *testing.T) {
	r := hostedRig(t)
	r.spent(0, 0, 0)
	r.waited(1)
	r.reconcile()
	id := r.github.next
	r.github.set(func() { r.github.busy[id] = true; r.github.queue = nil })
	r.poll()
	r.github.set(func() { r.github.busy[id] = false })
	r.later("40 seconds")
	r.reconcile()
	r.want("1:github/a:done")
	if len(r.github.names) != 0 {
		t.Fatal("registration left behind")
	}
}

func TestHostedFailuresOpenTheLastTier(t *testing.T) {
	r := hostedRig(t)
	r.spent(0, 0, 0)
	r.github.set(func() { r.github.startErr = errors.New("HTTP 422") })
	r.waited(1)
	for range 3 {
		for _, p := range r.pods {
			_ = p.Reconcile(context.Background())
		}
		r.later("11 minutes")
		r.spent(0, 0, 0)
		r.poll()
	}
	if got := r.states(); !strings.HasSuffix(got, "github/a:failed 1:cluster/pod:reserved") || strings.Count(got, "failed") != 3 {
		t.Fatal(got)
	}
	if v := r.hostedState(); v.State != HostedUnusable || v.Reason != "the last starts failed" {
		t.Fatal(v)
	}
	r.later("61 minutes")
	if v := r.hostedState(); v.State != HostedAvailable {
		t.Fatal(v)
	}
}

func TestHostedCancelledJobIsNoFailure(t *testing.T) {
	r := hostedRig(t)
	r.spent(0, 0, 0)
	r.waited(1)
	r.reconcile()
	r.github.set(func() { r.github.queue = nil; r.github.results = map[int64]fleet.JobResult{1: {Status: "completed"}} })
	r.later("6 minutes")
	r.reconcile()
	r.want("1:github/a:cancelled")
	if len(r.github.names) != 0 {
		t.Fatal("registration left behind")
	}
}

func TestHostedNeverStarted(t *testing.T) {
	r := hostedRig(t)
	r.spent(0, 0, 0)
	r.waited(1)
	r.reconcile()
	r.github.set(func() { r.github.results = map[int64]fleet.JobResult{1: {Status: "queued"}} })
	r.later("4 minutes")
	r.reconcile()
	r.want("1:github/a:claimed")
	r.later("2 minutes")
	r.reconcile()
	r.want("1:github/a:expired")
	if len(r.github.names) != 0 {
		t.Fatal("registration left behind")
	}
}

func TestHostedAllowance(t *testing.T) {
	r := hostedRig(t)
	if v := r.hostedState(); v.State != HostedUnusable || v.Reason != "no usage report" {
		t.Fatal(v)
	}
	for _, c := range []struct {
		month, day float64
		age        time.Duration
		want       string
	}{
		{0, 0, 0, HostedAvailable},
		{8.87, 0, 0, HostedAvailable},
		{8.89, 0, 0, HostedUsedUp},
		{5, 1.87, 0, HostedAvailable},
		{5, 1.89, 0, HostedUsedUp},
		{0, 0, 31 * time.Minute, HostedUnusable},
	} {
		r.spent(c.month, c.day, c.age)
		if v := r.hostedState(); v.State != c.want {
			t.Errorf("%+v: %+v", c, v)
		}
	}
	// A machine that runs counts before the report shows it.
	r.spent(5, 1.7, 0)
	// Two of them commit the rest of the day, so the third job goes on.
	r.waited(1, 2, 3)
	r.want("1:github/a:reserved 2:github/b:reserved 3:cluster/pod:reserved")
	if v := r.hostedState(); v.State != HostedUsedUp || v.DayUSD < 1.93 || v.DayUSD > 1.95 {
		t.Fatal(v)
	}
	// A report that stays behind does not hide them once they ended.
	for _, id := range []int64{1, 2} {
		_, _ = r.pods[0].store.ClaimHosted(t.Context(), id)
		_ = r.pods[0].store.End(t.Context(), id, Claimed, Done, "", true)
	}
	if _, err := r.pods[0].store.pool.Exec(t.Context(), `UPDATE dispatches SET ended = created + interval '160 minutes' WHERE host = 'github'`); err != nil {
		t.Fatal(err)
	}
	r.spent(0, 0, -3*time.Hour)
	if v := r.hostedState(); v.DayUSD < 0.77 || v.DayUSD > 0.79 { // two machines, 65 minutes each at most
		t.Fatal(v)
	}
	for _, p := range r.pods {
		p.config.Hosted.Disabled = true
	}
	if v := r.hostedState(); v.State != HostedOff {
		t.Fatal(v)
	}
}

// Jobs that others started on GitHub's machines count before the report has them.
func TestHostedCountsTheJobsOfOthers(t *testing.T) {
	r := hostedRig(t)
	job := func(id int, ago string, minutes float64, ours bool) {
		if _, err := r.pods[0].store.pool.Exec(t.Context(), `INSERT INTO github_jobs VALUES ($1, 'example/new', now() - $2::interval, $3, $4)`, id, ago, minutes, ours); err != nil {
			t.Fatal(err)
		}
	}
	want := func(usd float64) {
		t.Helper()
		r.spent(0, 0, 0)
		if v := r.hostedState(); math.Abs(v.DayUSD-usd) > 0.001 || math.Abs(v.MonthUSD-usd) > 0.001 {
			t.Fatalf("%+v, want %f", v, usd)
		}
	}
	job(1, "3 hours", 30, false) // in the report by now
	job(2, "5 minutes", 4, true) // the dispatcher counts its own ones itself
	job(3, "7 hours", 0, false)  // its end was never seen
	want(0)
	job(4, "8 minutes", 5, false)
	want(5 * hostedMinuteUSD)
	job(5, "1 minute", 0, false) // runs
	want(25 * hostedMinuteUSD)
	job(6, "30 minutes", 0, false)
	r.spent(0, 0, 0)
	if v := r.hostedState(); v.DayUSD < 55*hostedMinuteUSD || v.DayUSD > 56.1*hostedMinuteUSD {
		t.Fatal(v)
	}
}

func TestHostedStartsNoMoreThanItCanPay(t *testing.T) {
	r := hostedRig(t)
	r.spent(0, 1.80, 0) // room for one machine, two slots free
	r.waited(1, 2)
	r.want("1:github/a:reserved 2:cluster/pod:reserved")
}

// The answer to a start was lost, but the machine runs a job.
func TestHostedUnnoticedMachineCounts(t *testing.T) {
	r := hostedRig(t)
	r.spent(0, 0, 0)
	r.github.set(func() { r.github.startErr = errors.New("timeout") })
	r.waited(1)
	for _, p := range r.pods {
		_ = p.Reconcile(t.Context())
	}
	r.want("1:github/a:failed")
	if v := r.hostedState(); v.DayUSD < 0.11 {
		t.Fatal(v)
	}
	// It runs for 45 minutes. That still counts right after it is gone.
	id := r.github.next
	r.github.set(func() { r.github.busy[id] = true })
	for range 3 {
		r.later("15 minutes")
		_ = r.pods[0].Reconcile(t.Context())
	}
	r.github.set(func() { delete(r.github.busy, id); delete(r.github.names, id) })
	r.later("1 minute")
	_ = r.pods[0].Reconcile(t.Context())
	r.spent(0, 0, 0)
	if v := r.hostedState(); v.DayUSD < 0.27 || v.DayUSD > 0.32 {
		t.Fatal(v)
	}
}

func TestHostedSwitchedOffBeforeTheStart(t *testing.T) {
	r := hostedRig(t)
	r.spent(0, 0, 0)
	r.waited(1)
	r.pods[0].config.Hosted.Disabled = true // shared by both pods
	r.reconcile()
	r.want("1:github/a:cancelled")
	if len(r.github.names)+len(r.github.started) != 0 {
		t.Fatal("started")
	}
}

func TestHostedUsageReport(t *testing.T) {
	r := hostedRig(t)
	r.github.set(func() {
		r.github.repos = []fleet.Repository{{Name: "example/app", Visibility: "private"}, {Name: "example/Open", Visibility: "public"}}
		r.github.spent = fleet.Usage{Month: 5, Day: 3, Billed: 0.5, Repositories: []fleet.RepositoryUsage{
			{Name: "app", Month: 3, Day: 1}, {Name: "open", Month: 2, Day: 2}}}
	})
	for _, p := range r.pods {
		if err := p.usage(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if v := r.hostedState(); v.State != HostedUsedUp || !strings.Contains(v.Reason, "bills") || v.MonthUSD != 3 || v.DayUSD != 1 || r.github.usageReads != 1 {
		t.Fatal(v, r.github.usageReads)
	}
	if v := r.hostedState(); *v.BilledUSD != 0.5 || len(v.Repositories) != 2 || v.Repositories[0].Public || !v.Repositories[1].Public {
		t.Fatalf("%+v", v)
	}
	r.spent(3, 1, 0)
	view, err := r.pods[0].store.View(t.Context(), r.pods[0].config.Plan)
	if err != nil || view.PlanHosts[2].Hosted == nil || !view.PlanHosts[2].Ready {
		t.Fatal(view.PlanHosts, err)
	}
}

// Without the list of repositories, public ones count too.
func TestHostedUsageWithoutRepositories(t *testing.T) {
	r := hostedRig(t)
	r.github.set(func() {
		r.github.reposErr = errors.New("GitHub HTTP 500")
		r.github.spent = fleet.Usage{Repositories: []fleet.RepositoryUsage{{Name: "app", Month: 3, Day: 1}, {Name: "open", Month: 2}}}
	})
	if err := r.pods[0].usage(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v := r.hostedState(); v.MonthUSD != 5 {
		t.Fatalf("%+v", v)
	}
}
