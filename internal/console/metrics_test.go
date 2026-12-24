package console

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
)

func TestSlotMetrics(t *testing.T) {
	state := fleet.New()
	now := time.Now()
	r := fleet.Report{Schema: 1, ID: "host-1", Name: `Host "A"\B`, OS: "linux", Arch: "x64", Cores: 4,
		Slots: &fleet.SlotsReport{
			Gate: &fleet.SlotSource{Available: true, AgeSeconds: 5, Slots: map[string]fleet.SlotState{
				"builder-1":  {State: "busy", Wanted: "online", Seconds: 120},
				"emulator-1": {State: "stopped", Wanted: "offline", Seconds: 30},
				"other-1":    {State: "unknown", Seconds: 30},
			}},
			Watchdog: &fleet.SlotSource{Available: false},
		}}
	if err := state.Ingest(r); err != nil {
		t.Fatal(err)
	}
	handler := Handler(state, Config{AllowedHosts: []string{"localhost"}})
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Host = "localhost"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	body := w.Body.String()
	for _, want := range []string{
		`orchard_slot_state{host="host-1",name="Host \"A\"\\B",slot="builder-1",state="busy"} 1`,
		`orchard_slot_wanted_online{host="host-1",name="Host \"A\"\\B",slot="builder-1"} 1`,
		`orchard_slot_wanted_online{host="host-1",name="Host \"A\"\\B",slot="emulator-1"} 0`,
		`orchard_slot_state_seconds{host="host-1",name="Host \"A\"\\B",slot="builder-1"} 120`,
		`orchard_slots_source_up{host="host-1",name="Host \"A\"\\B",source="gate"} 1`,
		`orchard_slots_source_up{host="host-1",name="Host \"A\"\\B",source="watchdog"} 0`,
		`orchard_slots_source_age_seconds{host="host-1",name="Host \"A\"\\B",source="gate"} 5`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing metric line %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, `wanted_online{host="host-1",name="Host \"A\"\\B",slot="other-1"`) || strings.Contains(body, `source_age_seconds{host="host-1",name="Host \"A\"\\B",source="watchdog"`) {
		t.Error("a missing value must not be exported")
	}
	if strings.Contains(body, "orchard_lock_") {
		t.Error("unavailable watchdog must not emit lock metrics")
	}
	// An available watchdog emits the lock metrics.
	if err := state.Ingest(fleet.Report{Schema: 1, ID: "host-2", Name: "Host2", OS: "linux", Arch: "x64", Cores: 4,
		Slots: &fleet.SlotsReport{Watchdog: &fleet.SlotSource{Available: true, AgeSeconds: 3,
			Lock: &fleet.LockStats{OldestWaitSeconds: 900, Waiting: 1, Orphans: 2, Unsure: 1}}}}); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("GET", "/metrics", nil)
	req.Host = "localhost"
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	body = w.Body.String()
	for _, want := range []string{
		`orchard_lock_oldest_wait_seconds{host="host-2",name="Host2"} 900`,
		`orchard_lock_orphans{host="host-2",name="Host2"} 2`,
		`orchard_lock_unsure{host="host-2",name="Host2"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing metric line %q", want)
		}
	}
	// Stale hosts emit only orchard_host_up, as before.
	now = now.Add(91 * time.Second)
	state.SetClock(func() time.Time { return now })
	req = httptest.NewRequest("GET", "/metrics", nil)
	req.Host = "localhost"
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	body = w.Body.String()
	if !strings.Contains(body, `orchard_host_up{host="host-1"} 0`) {
		t.Fatal("stale host_up missing")
	}
	if strings.Contains(body, "orchard_slot_") || strings.Contains(body, "orchard_slots_") {
		t.Error("stale host emitted slot metrics")
	}
}
