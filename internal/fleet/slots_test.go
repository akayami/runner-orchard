package fleet

import (
	"fmt"
	"math"
	"testing"
)

func validSlots() *SlotsReport {
	return &SlotsReport{
		Gate: &SlotSource{Available: true, AgeSeconds: 5, Slots: map[string]SlotState{
			"builder-1":  {State: "busy", Wanted: "online", Seconds: 120},
			"emulator-1": {State: "stopped", Seconds: 30},
		}},
		Watchdog: &SlotSource{Available: true, AgeSeconds: 7, Lock: &LockStats{
			OldestWaitSeconds: 900, Waiting: 1, Orphans: 2, Unsure: 0,
		}},
	}
}

func TestSlotsValidation(t *testing.T) {
	s := New()
	r := Report{Schema: 1, ID: "host-1", Name: "Host", OS: "linux", Arch: "x64", Cores: 4}
	// Reports without slots stay valid.
	if err := s.Ingest(r); err != nil {
		t.Fatal("report without slots rejected:", err)
	}
	r.Slots = validSlots()
	if err := s.Ingest(r); err != nil {
		t.Fatal("valid slots rejected:", err)
	}
	// Unavailable sources carry no data.
	bad := validSlots()
	bad.Gate.Available = false
	bad.Gate.Slots = map[string]SlotState{"a": {State: "idle"}}
	if err := bad.Validate(); err == nil {
		t.Fatal("unavailable source with data accepted")
	}
	cases := []struct {
		name string
		mut  func(*SlotsReport)
	}{
		{"bad state", func(s *SlotsReport) { s.Gate.Slots["builder-1"] = SlotState{State: "running"} }},
		{"bad wanted", func(s *SlotsReport) { s.Gate.Slots["builder-1"] = SlotState{State: "idle", Wanted: "maybe"} }},
		{"bad name", func(s *SlotsReport) { s.Gate.Slots["../x"] = SlotState{State: "idle"} }},
		{"negative seconds", func(s *SlotsReport) { s.Gate.Slots["builder-1"] = SlotState{State: "idle", Seconds: -1} }},
		{"nan seconds", func(s *SlotsReport) { s.Gate.Slots["builder-1"] = SlotState{State: "idle", Seconds: math.NaN()} }},
		{"negative age", func(s *SlotsReport) { s.Gate.AgeSeconds = -1 }},
		{"inf age", func(s *SlotsReport) { s.Watchdog.AgeSeconds = math.Inf(1) }},
		{"negative wait", func(s *SlotsReport) { s.Watchdog.Lock.OldestWaitSeconds = -1 }},
		{"negative count", func(s *SlotsReport) { s.Watchdog.Lock.Orphans = -1 }},
	}
	for _, c := range cases {
		s := validSlots()
		c.mut(s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	// At most 16 slots.
	many := validSlots()
	many.Gate.Slots = map[string]SlotState{}
	for i := 0; i < 16; i++ {
		many.Gate.Slots[fmt.Sprintf("slot-%02d", i)] = SlotState{State: "idle"}
	}
	if err := many.Validate(); err != nil {
		t.Fatal("16 slots rejected:", err)
	}
	many.Gate.Slots["slot-16"] = SlotState{State: "idle"}
	if err := many.Validate(); err == nil {
		t.Fatal("17 slots accepted")
	}
	// Ingest rejects malformed slots too.
	r.Slots = validSlots()
	r.Slots.Gate.Slots["builder-1"] = SlotState{State: "running"}
	if err := s.Ingest(r); err == nil {
		t.Fatal("invalid slot state ingested")
	}
}
