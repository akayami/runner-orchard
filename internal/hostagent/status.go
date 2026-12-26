// The optional public status file for a desktop indicator. It holds no secret,
// no job name and no repository; see linux/README.md.
package hostagent

import (
	"cmp"
	"encoding/json"
	"log"
	"os"
	"slices"

	"github.com/akayami/runner-orchard/internal/dispatch"
)

// statusSlot is one line of the status file.
type statusSlot struct {
	Name  string  `json:"name"`
	State string  `json:"state"`
	Since float64 `json:"since"`
}

type statusFile struct {
	Time      float64      `json:"time"`
	Accepting *bool        `json:"accepting,omitempty"`
	Slots     []statusSlot `json:"slots"`
}

// gateFile is what slotctl.py writes. Slots is raw: a gate of another kind may
// use it differently, and that must not close the gate.
type gateFile struct {
	Time  *float64        `json:"time"`
	Drain *bool           `json:"drain"`
	Slots json.RawMessage `json:"slots"`
}

// sinceOf remembers when a slot entered its state, so a restart of the agent
// keeps the value of the previous file. Dispatch is not part of the file.
type sinceOf struct {
	state    string
	dispatch int64
	since    float64
}

// gate reads the gate file. ok is false when it is configured but unreadable,
// invalid or too old; accepting is then false too.
func (a *Agent) gate() (ok, accepting bool, busy map[string]float64) {
	if a.config.GateFile == "" {
		return true, true, nil
	}
	data, err := os.ReadFile(a.config.GateFile)
	var gate gateFile
	if err != nil || json.Unmarshal(data, &gate) != nil || gate.Time == nil || gate.Drain == nil {
		return false, false, nil
	}
	age := a.seconds() - *gate.Time
	if age > gateMaxAge.Seconds() || age < -gateMaxAge.Seconds() {
		return false, false, nil
	}
	var slots map[string]struct {
		State string  `json:"state"`
		Since float64 `json:"since"`
	}
	busy = map[string]float64{}
	if json.Unmarshal(gate.Slots, &slots) == nil {
		for name, s := range slots {
			if s.State == "busy" {
				busy[name] = s.Since
			}
		}
	}
	return true, !*gate.Drain, busy
}

// ready keeps its meaning: anything unclear means not ready.
func (a *Agent) ready() bool {
	ok, accepting, _ := a.gate()
	return ok && accepting
}

func (a *Agent) seconds() float64 { return float64(a.now().UnixNano()) / 1e9 }

// readStatus takes the since values of the previous run, once at the start. An
// invalid or old file is ignored; an equal state with an unknown dispatch keeps
// the old since.
func (a *Agent) readStatus() {
	if a.config.StatusFile == "" {
		return
	}
	data, err := os.ReadFile(a.config.StatusFile)
	var prev statusFile
	if err != nil || json.Unmarshal(data, &prev) != nil || a.seconds()-prev.Time > statusMaxAge.Seconds() {
		return
	}
	for _, s := range prev.Slots {
		a.since[s.Name] = sinceOf{state: s.State, since: s.Since}
	}
}

// updateStatus rewrites the status file from a fresh observation. The Run loop
// calls it from the ticker, also while no poll is open. A write error never
// stops the agent; it is logged once until a write works again.
func (a *Agent) updateStatus(slots []dispatch.SlotReport) {
	if a.config.StatusFile == "" {
		return
	}
	out := statusFile{Time: a.seconds(), Slots: make([]statusSlot, 0, len(slots))}
	ok, accepting, busy := a.gate()
	if ok {
		out.Accepting = &accepting
	}
	for _, r := range slots {
		since := a.seconds()
		if prev, has := a.since[r.Name]; has && prev.state == r.State &&
			(prev.dispatch == r.Dispatch || prev.dispatch == 0 || r.Dispatch == 0) {
			since = prev.since
		}
		if r.State != "unknown" { // one failed look at Docker does not restart the clock
			a.since[r.Name] = sinceOf{state: r.State, dispatch: r.Dispatch, since: since}
		}
		out.Slots = append(out.Slots, statusSlot{Name: r.Name, State: r.State, Since: since})
		delete(busy, r.Name)
	}
	// Gate slots the agent does not know, in practice the exclusive one.
	for name, since := range busy {
		out.Slots = append(out.Slots, statusSlot{Name: name, State: "busy", Since: since})
	}
	slices.SortFunc(out.Slots, func(x, y statusSlot) int { return cmp.Compare(x.Name, y.Name) })
	if err := a.writeStatus(&out); err != nil {
		if !a.statusLogged {
			a.statusLogged = true
			log.Printf("status file: %v", err)
		}
		return
	}
	a.statusLogged = false
}

func (a *Agent) writeStatus(out *statusFile) error {
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	tmp := a.config.StatusFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil { // whatever the umask
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, a.config.StatusFile); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
