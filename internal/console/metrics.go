package console

import (
	"fmt"
	"io"
	"strings"

	"github.com/akayami/runner-orchard/internal/fleet"
)

// escapeLabel escapes a Prometheus label value: backslash, double quote,
// newline and carriage return.
func escapeLabel(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`)
	return r.Replace(s)
}

// writeSlotMetrics emits the slot and host-lock metrics of one fresh host.
// Stale hosts are skipped by the caller, as for the other metrics.
func writeSlotMetrics(w io.Writer, h fleet.Host) {
	if h.Slots == nil {
		return
	}
	base := fmt.Sprintf(`host="%s"`, escapeLabel(h.ID))
	named := base + fmt.Sprintf(`,name="%s"`, escapeLabel(h.Name))
	for _, src := range []struct {
		name string
		s    *fleet.SlotSource
	}{{"gate", h.Slots.Gate}, {"watchdog", h.Slots.Watchdog}} {
		if src.s == nil {
			continue
		}
		up := 0
		if src.s.Available {
			up = 1
		}
		fmt.Fprintf(w, "orchard_slots_source_up{%s,source=\"%s\"} %d\n", named, escapeLabel(src.name), up)
		if src.s.Available {
			fmt.Fprintf(w, "orchard_slots_source_age_seconds{%s,source=\"%s\"} %g\n", named, escapeLabel(src.name), src.s.AgeSeconds)
		}
	}
	if g := h.Slots.Gate; g != nil && g.Available {
		for name, s := range g.Slots {
			fmt.Fprintf(w, "orchard_slot_state{%s,slot=\"%s\",state=\"%s\"} 1\n", named, escapeLabel(name), escapeLabel(s.State))
			// Without a wish of the gate there is no value, rather than 0.
			switch s.Wanted {
			case "online":
				fmt.Fprintf(w, "orchard_slot_wanted_online{%s,slot=\"%s\"} 1\n", named, escapeLabel(name))
			case "offline":
				fmt.Fprintf(w, "orchard_slot_wanted_online{%s,slot=\"%s\"} 0\n", named, escapeLabel(name))
			}
			fmt.Fprintf(w, "orchard_slot_state_seconds{%s,slot=\"%s\"} %g\n", named, escapeLabel(name), s.Seconds)
		}
	}
	if wk := h.Slots.Watchdog; wk != nil && wk.Available && wk.Lock != nil {
		fmt.Fprintf(w, "orchard_lock_oldest_wait_seconds{%s} %g\n", named, wk.Lock.OldestWaitSeconds)
		fmt.Fprintf(w, "orchard_lock_orphans{%s} %d\n", named, wk.Lock.Orphans)
		fmt.Fprintf(w, "orchard_lock_unsure{%s} %d\n", named, wk.Lock.Unsure)
	}
}
