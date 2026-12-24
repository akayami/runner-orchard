package dispatch

import (
	"strings"
	"testing"
	"time"
)

var testToken = strings.Repeat("a", 64)

func basePlan() Plan {
	return Plan{
		Name:     "default",
		Revision: 1,
		Hosts: []Host{{
			Name:        "h1",
			Kind:        KindAgent,
			TokenSHA256: testToken,
			Slots: []Slot{{
				Name:         "s1",
				Labels:       []string{"self-hosted", "linux"},
				RunnerGroup:  "group",
				Repositories: []string{"octo/app"},
			}},
		}},
		Tiers: []Tier{{Name: "fast", Hosts: []string{"h1"}}},
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Plan)
		wantErr bool
	}{
		{"valid", func(*Plan) {}, false},
		{"bad plan name", func(p *Plan) { p.Name = "Default" }, true},
		{"revision zero", func(p *Plan) { p.Revision = 0 }, true},
		{"no hosts", func(p *Plan) { p.Hosts = nil }, true},
		{"no tiers", func(p *Plan) { p.Tiers = nil }, true},
		{"33 hosts", func(p *Plan) {
			for i := 0; i < 33; i++ {
				h := p.Hosts[0]
				h.Name = "h" + strings.Repeat("x", i) // unique
				h.TokenSHA256 = strings.Repeat(string(rune('a'+i%26)), 64)
				p.Hosts = append(p.Hosts, h)
			}
		}, true},
		{"17 slots", func(p *Plan) {
			for i := 0; i < 17; i++ {
				s := p.Hosts[0].Slots[0]
				s.Name = "s" + string(rune('a'+i))
				p.Hosts[0].Slots = append(p.Hosts[0].Slots, s)
			}
		}, true},
		{"duplicate host", func(p *Plan) { p.Hosts = append(p.Hosts, p.Hosts[0]) }, true},
		{"bad host name", func(p *Plan) { p.Hosts[0].Name = "H_1" }, true},
		{"agent without token", func(p *Plan) { p.Hosts[0].TokenSHA256 = "" }, true},
		{"bad token", func(p *Plan) { p.Hosts[0].TokenSHA256 = strings.ToUpper(testToken) }, true},
		{"duplicate token", func(p *Plan) {
			h2 := p.Hosts[0]
			h2.Name = "h2"
			p.Hosts = append(p.Hosts, h2)
		}, true},
		{"kubernetes with token", func(p *Plan) {
			p.Hosts[0].Kind = KindKubernetes
		}, true},
		{"kubernetes valid", func(p *Plan) {
			p.Hosts[0].Kind = KindKubernetes
			p.Hosts[0].TokenSHA256 = ""
		}, false},
		{"unknown kind", func(p *Plan) { p.Hosts[0].Kind = "docker" }, true},
		{"exclusive idle range", func(p *Plan) { p.Hosts[0].ExclusiveIdleSeconds = 3601 }, true},
		{"exclusive idle ok", func(p *Plan) { p.Hosts[0].ExclusiveIdleSeconds = 3600 }, false},
		{"overflow range", func(p *Plan) { p.Tiers[0].OverflowDelaySeconds = -1 }, true},
		{"overflow ok", func(p *Plan) { p.Tiers[0].OverflowDelaySeconds = 3600 }, false},
		{"tier unknown host", func(p *Plan) { p.Tiers[0].Hosts = []string{"nope"} }, true},
		{"host in two tiers", func(p *Plan) {
			p.Tiers = append(p.Tiers, Tier{Name: "slow", Hosts: []string{"h1"}})
		}, true},
		{"duplicate tier name", func(p *Plan) { p.Tiers = append(p.Tiers, p.Tiers[0]) }, true},
		{"bad slot name", func(p *Plan) { p.Hosts[0].Slots[0].Name = "S1" }, true},
		{"no labels", func(p *Plan) { p.Hosts[0].Slots[0].Labels = nil }, true},
		{"bad label", func(p *Plan) { p.Hosts[0].Slots[0].Labels[0] = "-x" }, true},
		{"duplicate label case", func(p *Plan) {
			p.Hosts[0].Slots[0].Labels = append(p.Hosts[0].Slots[0].Labels, "LINUX")
		}, true},
		{"empty runner group", func(p *Plan) { p.Hosts[0].Slots[0].RunnerGroup = "" }, true},
		{"no repositories", func(p *Plan) { p.Hosts[0].Slots[0].Repositories = nil }, true},
		{"bad repository", func(p *Plan) { p.Hosts[0].Slots[0].Repositories[0] = "octo" }, true},
		{"duplicate slot", func(p *Plan) {
			s := p.Hosts[0].Slots[0]
			p.Hosts[0].Slots = append(p.Hosts[0].Slots, s)
		}, true},
		{"two exclusive slots", func(p *Plan) {
			e := p.Hosts[0].Slots[0]
			e.Name = "s2"
			e.Exclusive = true
			p.Hosts[0].Slots[0].Exclusive = true
			p.Hosts[0].Slots = append(p.Hosts[0].Slots, e)
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := basePlan()
			tt.mutate(&p)
			err := p.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestServes(t *testing.T) {
	slot := Slot{
		Labels:       []string{"self-hosted", "Linux", "X64"},
		RunnerGroup:  "group",
		Repositories: []string{"Octo/App"},
	}
	tests := []struct {
		name string
		job  Job
		want bool
	}{
		{"match", Job{Repository: "octo/app", Labels: []string{"self-hosted", "linux"}}, true},
		{"case insensitive", Job{Repository: "OCTO/APP", Labels: []string{"LINUX"}}, true},
		{"missing label", Job{Repository: "octo/app", Labels: []string{"linux", "mac"}}, false},
		{"other repository", Job{Repository: "octo/other", Labels: []string{"linux"}}, false},
		{"no labels", Job{Repository: "octo/app"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := slot.Serves(tt.job); got != tt.want {
				t.Fatalf("Serves() = %v, want %v", got, tt.want)
			}
		})
	}
}

// twoSlots is one host with two interchangeable normal slots.
var matchNow = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

func liveStatus(names ...string) map[string]HostStatus {
	m := map[string]HostStatus{}
	for _, n := range names {
		m[n] = HostStatus{Host: n, Ready: true, Seen: matchNow}
	}
	return m
}

func twoSlots() Plan {
	p := basePlan()
	p.Hosts[0].Slots = append(p.Hosts[0].Slots, Slot{
		Name: "s2", Labels: []string{"linux"}, RunnerGroup: "group",
		Repositories: []string{"octo/app"},
	})
	return p
}

func TestAssignBasics(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	job := Job{ID: 1, Repository: "octo/app", Labels: []string{"linux"}}

	t.Run("first free match in tier and slot order", func(t *testing.T) {
		p := twoSlots()
		got := Assign(Input{Plan: p, Jobs: []Job{job}, Hosts: liveStatus("h1"), Now: matchNow})
		if len(got) != 1 || got[0].Host != "h1" || got[0].Slot != "s1" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("second tier used when first is taken", func(t *testing.T) {
		p := basePlan()
		p.Tiers = []Tier{
			{Name: "fast", Hosts: []string{"h1"}},
			{Name: "slow", Hosts: []string{"h2"}},
		}
		h2 := p.Hosts[0]
		h2.Name = "h2"
		h2.TokenSHA256 = strings.Repeat("b", 64)
		p.Hosts = append(p.Hosts, h2)
		in := Input{Plan: p, Jobs: []Job{job}, Now: now}
		in.Hosts = map[string]HostStatus{
			"h1": {Host: "h1", Ready: true, Seen: now},
			"h2": {Host: "h2", Ready: true, Seen: matchNow},
		}
		in.Active = []Dispatch{{Host: "h1", Slot: "s1", State: Running}}
		got := Assign(in)
		if len(got) != 1 || got[0].Host != "h2" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("active dispatch takes the slot", func(t *testing.T) {
		p := twoSlots()
		in := Input{Plan: p, Jobs: []Job{job}, Hosts: liveStatus("h1"), Now: matchNow}
		in.Active = []Dispatch{{Host: "h1", Slot: "s1", State: Running}}
		got := Assign(in)
		if len(got) != 1 || got[0].Slot != "s2" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("ended dispatch frees the slot", func(t *testing.T) {
		p := twoSlots()
		in := Input{Plan: p, Jobs: []Job{job}, Hosts: liveStatus("h1"), Now: matchNow}
		in.Active = []Dispatch{{Host: "h1", Slot: "s1", State: Done}}
		got := Assign(in)
		if len(got) != 1 || got[0].Slot != "s1" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("no match", func(t *testing.T) {
		got := Assign(Input{Plan: basePlan(), Jobs: []Job{{ID: 1, Repository: "octo/other", Labels: []string{"linux"}}}, Now: now})
		if len(got) != 0 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("oldest first, two jobs for one slot", func(t *testing.T) {
		in := Input{
			Plan: basePlan(),
			Jobs: []Job{
				{ID: 2, Repository: "octo/app", Labels: []string{"linux"}, FirstSeen: now.Add(time.Minute)},
				{ID: 1, Repository: "octo/app", Labels: []string{"linux"}, FirstSeen: now},
			},
			Hosts: liveStatus("h1"), Now: now,
		}
		got := Assign(in)
		if len(got) != 1 || got[0].Job.ID != 1 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("same FirstSeen ordered by ID, input not mutated", func(t *testing.T) {
		j2 := Job{ID: 2, Repository: "octo/app", Labels: []string{"linux"}, FirstSeen: now}
		j1 := Job{ID: 1, Repository: "octo/app", Labels: []string{"linux"}, FirstSeen: now}
		in := Input{Plan: twoSlots(), Jobs: []Job{j2, j1}, Hosts: liveStatus("h1"), Now: now}
		got := Assign(in)
		if len(got) != 2 || got[0].Job.ID != 1 || got[1].Job.ID != 2 {
			t.Fatalf("got %+v", got)
		}
		if len(in.Jobs) != 2 || in.Jobs[0].ID != 2 {
			t.Fatal("input was mutated")
		}
	})
}

func TestAssignLive(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	job := Job{ID: 1, Repository: "octo/app", Labels: []string{"linux"}}
	notReady := map[string]HostStatus{"h1": {Host: "h1", Ready: false, Seen: now}}
	stale := map[string]HostStatus{"h1": {Host: "h1", Ready: true, Seen: now.Add(-HostFresh - time.Second)}}
	fresh := map[string]HostStatus{"h1": {Host: "h1", Ready: true, Seen: now.Add(-HostFresh)}}

	tests := []struct {
		name  string
		hosts map[string]HostStatus
		want  int
	}{
		{"not ready", notReady, 0},
		{"stale", stale, 0},
		{"fresh at the limit", fresh, 1},
		{"unknown agent host", nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Assign(Input{Plan: basePlan(), Jobs: []Job{job}, Hosts: tt.hosts, Now: now})
			if len(got) != tt.want {
				t.Fatalf("got %+v, want %d", got, tt.want)
			}
		})
	}

	t.Run("kubernetes host needs no status", func(t *testing.T) {
		p := basePlan()
		p.Hosts[0].Kind = KindKubernetes
		p.Hosts[0].TokenSHA256 = ""
		got := Assign(Input{Plan: p, Jobs: []Job{job}, Now: now})
		if len(got) != 1 {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestAssignOverflow(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	p := Plan{Name: "default", Revision: 1,
		Hosts: []Host{
			{Name: "h1", Kind: KindAgent, TokenSHA256: testToken, Slots: []Slot{
				{Name: "s1", Labels: []string{"linux"}, RunnerGroup: "g", Repositories: []string{"octo/app"}}}},
			{Name: "h2", Kind: KindAgent, TokenSHA256: strings.Repeat("b", 64), Slots: []Slot{
				{Name: "s1", Labels: []string{"linux"}, RunnerGroup: "g", Repositories: []string{"octo/app"}}}},
		},
		Tiers: []Tier{
			{Name: "fast", Hosts: []string{"h1"}},
			{Name: "slow", Hosts: []string{"h2"}, OverflowDelaySeconds: 600},
		},
	}
	job := func(seen time.Time) Job {
		return Job{ID: 1, Repository: "octo/app", Labels: []string{"linux"}, FirstSeen: seen}
	}

	t.Run("delayed while earlier tier serves", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{job(now)}, Hosts: liveStatus("h1"), Now: now}
		in.Active = []Dispatch{{Host: "h1", Slot: "s1", State: Running}}
		if got := Assign(in); len(got) != 0 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("delay elapsed", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{job(now.Add(-601 * time.Second))}, Hosts: liveStatus("h1", "h2"), Now: now}
		in.Active = []Dispatch{{Host: "h1", Slot: "s1", State: Running}}
		got := Assign(in)
		if len(got) != 1 || got[0].Host != "h2" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("no delay when earlier tier cannot run the job", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{job(now)}, Now: now}
		in.Hosts = map[string]HostStatus{"h1": {Host: "h1", Ready: false, Seen: now}, "h2": {Host: "h2", Ready: true, Seen: now}}
		got := Assign(in)
		if len(got) != 1 || got[0].Host != "h2" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestAssignExclusive(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	p := basePlan()
	p.Hosts[0].Slots = []Slot{
		{Name: "emu", Labels: []string{"emu"}, RunnerGroup: "g", Repositories: []string{"octo/app"}, Exclusive: true},
		{Name: "s1", Labels: []string{"linux"}, RunnerGroup: "g", Repositories: []string{"octo/app"}},
	}
	p.Hosts[0].ExclusiveIdleSeconds = 300
	emu := Job{ID: 1, Repository: "octo/app", Labels: []string{"emu"}}
	lin := Job{ID: 2, Repository: "octo/app", Labels: []string{"linux"}}

	t.Run("exclusive waits for idle seconds", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{emu}, Hosts: liveStatus("h1"), LastEnded: map[string]time.Time{"h1": now.Add(-100 * time.Second)}, Now: now}
		if got := Assign(in); len(got) != 0 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("exclusive starts after idle", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{emu}, Hosts: liveStatus("h1"), LastEnded: map[string]time.Time{"h1": now.Add(-301 * time.Second)}, Now: now}
		got := Assign(in)
		if len(got) != 1 || got[0].Slot != "emu" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("exclusive without history starts at once", func(t *testing.T) {
		got := Assign(Input{Plan: p, Jobs: []Job{emu}, Hosts: liveStatus("h1"), Now: now})
		if len(got) != 1 || got[0].Slot != "emu" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("exclusive blocked by active normal slot", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{emu}, Hosts: liveStatus("h1"), Now: now}
		in.Active = []Dispatch{{Host: "h1", Slot: "s1", State: Running}}
		if got := Assign(in); len(got) != 0 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("normal blocked by active exclusive", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{lin}, Hosts: liveStatus("h1"), Now: now}
		in.Active = []Dispatch{{Host: "h1", Slot: "emu", State: Running}}
		if got := Assign(in); len(got) != 0 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("this call: exclusive first, normal blocked", func(t *testing.T) {
		e := emu
		e.ID, e.FirstSeen = 1, now
		l := lin
		l.ID, l.FirstSeen = 2, now
		got := Assign(Input{Plan: p, Jobs: []Job{e, l}, Hosts: liveStatus("h1"), Now: now})
		if len(got) != 1 || got[0].Slot != "emu" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("this call: normal first, exclusive blocked", func(t *testing.T) {
		l := lin
		l.ID, l.FirstSeen = 2, now
		e := emu
		e.ID, e.FirstSeen = 3, now
		got := Assign(Input{Plan: p, Jobs: []Job{l, e}, Hosts: liveStatus("h1"), Now: now})
		if len(got) != 1 || got[0].Slot != "s1" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestAssignAvoid(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	p := basePlan()
	h2 := p.Hosts[0]
	h2.Name = "h2"
	h2.TokenSHA256 = strings.Repeat("b", 64)
	p.Hosts = append(p.Hosts, h2)
	p.Tiers = []Tier{{Name: "fast", Hosts: []string{"h1", "h2"}}}
	job := Job{ID: 7, Repository: "octo/app", Labels: []string{"linux"}}

	t.Run("prefer hosts that did not fail", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{job}, Hosts: liveStatus("h1", "h2"), Avoid: map[int64]map[string]bool{7: {"h1": true}}, Now: now}
		got := Assign(in)
		if len(got) != 1 || got[0].Host != "h2" {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("avoided host used when nothing else matches", func(t *testing.T) {
		in := Input{Plan: p, Jobs: []Job{job}, Hosts: liveStatus("h1", "h2"), Avoid: map[int64]map[string]bool{7: {"h1": true, "h2": true}}, Now: now}
		got := Assign(in)
		if len(got) != 1 || got[0].Host != "h1" {
			t.Fatalf("got %+v", got)
		}
	})
}
