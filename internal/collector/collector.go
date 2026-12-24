package collector

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
	"github.com/akayami/runner-orchard/internal/version"
	"github.com/akayami/runner-orchard/internal/worker"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
)

type Config struct {
	Endpoint      string   `json:"endpoint"`
	Name          string   `json:"name"`
	IDFile        string   `json:"id_file"`
	RunnerDirs    []string `json:"runner_dirs"`
	PowerStatus   string   `json:"power_status"`
	SlotsStateDir string   `json:"slots_state_dir,omitempty"`
	// SlotRunners maps a gate slot name to the runner directory of that
	// slot; the collector adds the slot's runner reference to its report.
	SlotRunners  map[string]string    `json:"slot_runners,omitempty"`
	WorkerStatus func() worker.Status `json:"-"`
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}
func identity(path string) (string, error) {
	path = expand(path)
	if b, e := os.ReadFile(path); e == nil {
		s := strings.TrimSpace(string(b))
		if len(s) != 24 {
			return "", fmt.Errorf("invalid existing collector identity")
		}
		if _, e := hex.DecodeString(s); e != nil {
			return "", fmt.Errorf("invalid existing collector identity")
		}
		return s, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(random[:])
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = f.WriteString(id + "\n")
	return id, err
}
func readJSON(path string, out any) error {
	f, err := os.Open(expand(path))
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(data) > 16384 {
		return fmt.Errorf("metadata too large or unreadable")
	}
	// GitHub's runner writes UTF-8 metadata with a BOM on some platforms.
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	return json.Unmarshal(data, out)
}

// readRunnerRef reads a runner directory's .runner file into a scope/id
// reference. A missing or unreadable file simply means no reference.
func readRunnerRef(dir string) (fleet.RunnerRef, bool) {
	var r struct {
		ID  int64  `json:"agentId"`
		URL string `json:"gitHubUrl"`
	}
	if readJSON(filepath.Join(dir, ".runner"), &r) != nil {
		return fleet.RunnerRef{}, false
	}
	u, e := url.Parse(r.URL)
	if e != nil || u.Host != "github.com" {
		return fleet.RunnerRef{}, false
	}
	path := strings.Trim(u.Path, "/")
	scope := "orgs/" + path
	if strings.Contains(path, "/") {
		scope = "repos/" + path
	}
	if !fleet.ValidScope(scope) || r.ID <= 0 {
		return fleet.RunnerRef{}, false
	}
	return fleet.RunnerRef{Scope: scope, ID: r.ID}, true
}

func runnerRefs(dirs []string) ([]fleet.RunnerRef, *bool) {
	out := []fleet.RunnerRef{}
	var drained *bool
	for _, dir := range dirs {
		ref, ok := readRunnerRef(expand(dir))
		if !ok {
			continue
		}
		out = append(out, ref)
		if drained == nil {
			v := false
			drained = &v
		}
		if _, err := os.Stat(filepath.Join(expand(dir), ".drained")); err == nil {
			*drained = true
		}
	}
	return out, drained
}
func output(ctx context.Context, command string, args ...string) string {
	bounded, done := context.WithTimeout(ctx, 2*time.Second)
	defer done()
	data, err := exec.CommandContext(bounded, command, args...).Output()
	if err != nil {
		return ""
	}
	return string(data)
}
func power(ctx context.Context, path string) *fleet.Power {
	if runtime.GOOS == "windows" {
		return &fleet.Power{AC: worker.ACPower()}
	}
	if runtime.GOOS == "linux" {
		return linuxPower("/sys/class/power_supply", "/proc/acpi/button/lid")
	}
	if runtime.GOOS != "darwin" {
		return nil
	}
	p := &fleet.Power{}
	var status struct {
		AC      *bool   `json:"ac"`
		Active  *bool   `json:"active"`
		Healthy *bool   `json:"healthy"`
		Updated float64 `json:"updated"`
	}
	if path != "" && readJSON(path, &status) == nil {
		p.AC = status.AC
		p.Active = status.Active
		p.Healthy = status.Healthy
		if time.Now().Unix()-int64(status.Updated) > 15 {
			v := false
			p.Healthy = &v
		}
	}
	text := output(ctx, "/usr/bin/pmset", "-g", "batt")
	if strings.Contains(text, "Now drawing from") {
		v := strings.Contains(text, "Now drawing from 'AC Power'")
		p.AC = &v
	}
	text = output(ctx, "/usr/sbin/ioreg", "-r", "-c", "IOPMrootDomain", "-d", "1")
	if strings.Contains(text, `"AppleClamshellState" = Yes`) {
		v := true
		p.LidClosed = &v
	} else if strings.Contains(text, `"AppleClamshellState" = No`) {
		v := false
		p.LidClosed = &v
	}
	return p
}

// linuxPower reads AC state from the kernel's power-supply class. A Mains or
// USB supply reporting online=1 means external power. A host with no battery
// at all (desktop, server) is on mains by definition. A battery with no
// readable external supply is reported as unknown rather than guessed. Lid
// state comes from ACPI when the platform exposes it.
func linuxPower(supplies, lids string) *fleet.Power {
	p := &fleet.Power{}
	entries, _ := os.ReadDir(supplies)
	external, online, battery := false, false, false
	for _, e := range entries {
		dir := filepath.Join(supplies, e.Name())
		kind := readTrimmed(filepath.Join(dir, "type"))
		switch kind {
		case "Mains", "USB":
			if state := readTrimmed(filepath.Join(dir, "online")); state != "" {
				external = true
				online = online || state == "1"
			}
		case "Battery":
			battery = true
		}
	}
	switch {
	case external:
		p.AC = &online
	case !battery:
		v := true
		p.AC = &v
	}
	lidEntries, _ := os.ReadDir(lids)
	for _, e := range lidEntries {
		state := readTrimmed(filepath.Join(lids, e.Name(), "state"))
		if strings.HasSuffix(state, "closed") {
			v := true
			p.LidClosed = &v
			break
		} else if strings.HasSuffix(state, "open") {
			v := false
			p.LidClosed = &v
		}
	}
	return p
}

func readTrimmed(path string) string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 256 {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Beyond these ages a state file no longer describes the host: its writer has
// stopped. The gate writes every 2 seconds, the watchdog runs every minute.
const (
	gateMaxAge     = 60 * time.Second
	watchdogMaxAge = 5 * time.Minute
)

// slotsReport reads the state files written by linux/slotctl.py. A missing,
// malformed, implausible or outdated file makes that source unavailable, never
// healthy, and never fails the rest of the report.
func slotsReport(dir string, slotRunners map[string]string, now time.Time) *fleet.SlotsReport {
	age := func(unix float64) float64 {
		return max(0, float64(now.UnixMilli())/1000-unix)
	}
	out := &fleet.SlotsReport{Gate: &fleet.SlotSource{}, Watchdog: &fleet.SlotSource{}}
	var gate struct {
		Time  float64 `json:"time"`
		Slots map[string]struct {
			State     string  `json:"state"`
			Since     float64 `json:"since"`
			Wanted    string  `json:"wanted"` // null: the gate leaves the slot alone
			Exclusive bool    `json:"exclusive"`
		} `json:"slots"`
	}
	if readJSON(filepath.Join(dir, "gate.json"), &gate) == nil && len(gate.Slots) > 0 && age(gate.Time) <= gateMaxAge.Seconds() {
		source := &fleet.SlotSource{Available: true, AgeSeconds: age(gate.Time), Slots: map[string]fleet.SlotState{}}
		for name, slot := range gate.Slots {
			state := fleet.SlotState{State: slot.State, Wanted: slot.Wanted, Seconds: age(slot.Since), Exclusive: slot.Exclusive}
			if dir, ok := slotRunners[name]; ok {
				if ref, ok := readRunnerRef(expand(dir)); ok {
					state.Runner = &ref
				}
			}
			source.Slots[name] = state
		}
		if (&fleet.SlotsReport{Gate: source}).Validate() == nil {
			out.Gate = source
		}
	}
	var watchdog struct {
		Time       float64            `json:"time"`
		Waiting    int                `json:"waiting"`
		Unsure     int                `json:"unsure"`
		Orphans    map[string]float64 `json:"orphans"`
		OldestWait float64            `json:"oldest_wait_seconds"`
	}
	if readJSON(filepath.Join(dir, "watchdog.json"), &watchdog) == nil && age(watchdog.Time) <= watchdogMaxAge.Seconds() {
		source := &fleet.SlotSource{Available: true, AgeSeconds: age(watchdog.Time), Lock: &fleet.LockStats{
			OldestWaitSeconds: watchdog.OldestWait, Waiting: watchdog.Waiting, Orphans: len(watchdog.Orphans), Unsure: watchdog.Unsure}}
		if (&fleet.SlotsReport{Watchdog: source}).Validate() == nil {
			out.Watchdog = source
		}
	}
	return out
}

func diskPath(runnerDirs []string) string {
	if runtime.GOOS != "windows" {
		return "/"
	}
	for _, dir := range runnerDirs {
		if info, err := os.Stat(expand(dir)); err == nil && info.IsDir() {
			return expand(dir)
		}
	}
	return ""
}

// StampPath records the accepted collector version. The Windows supervisor
// refreshes the stamp for every successful report so an unattended updater
// and operators can distinguish a healthy service from a stalled collector.
func StampPath(c Config) string {
	if c.IDFile == "" {
		c.IDFile = "~/.local/share/runner-orchard/collector.id"
	}
	return filepath.Join(filepath.Dir(expand(c.IDFile)), "last-report")
}

func Run(ctx context.Context, c Config) error {
	stamp, stamped := StampPath(c), false
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return fmt.Errorf("endpoint must be an HTTP(S) telemetry URL without credentials")
	}
	if u.Path != "/api/telemetry" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("endpoint path must be /api/telemetry")
	}
	if len(c.RunnerDirs) > 32 {
		return fmt.Errorf("too many runner directories")
	}
	if c.IDFile == "" {
		c.IDFile = "~/.local/share/runner-orchard/collector.id"
	}
	id, err := identity(c.IDFile)
	if err != nil {
		return fmt.Errorf("cannot initialize collector identity: %w", err)
	}
	if c.Name == "" {
		c.Name, _ = os.Hostname()
	}
	if len(c.Name) > 128 || c.Name == "" {
		return fmt.Errorf("invalid display name")
	}
	client := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	_, _ = cpu.PercentWithContext(ctx, 0, false)
	var latest, peak *float64
	next := time.Now().Add(2 * time.Second)
	failures := 0
	wasFailing := false
	stampFailed := false
	lastTick := time.Now().Round(0)
	var osVersion string
	if runtime.GOOS == "windows" {
		_, _, osVersion, _ = host.PlatformInformationWithContext(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			// Modern Standby and hibernation can suspend the collector while
			// its network backoff is active. Use wall time for the gap so an
			// awake Windows host retries promptly even if its monotonic clock
			// stopped during sleep.
			now := time.Now()
			if runtime.GOOS == "windows" && now.Round(0).Sub(lastTick) > 15*time.Second {
				next = now
				failures = 0
				log.Print("Windows telemetry retry after a sampling gap")
			}
			lastTick = now.Round(0)
			if values, e := cpu.PercentWithContext(ctx, 0, false); e == nil && len(values) > 0 {
				v := values[0]
				latest = &v
				if peak == nil || v > *peak {
					copy := v
					peak = &copy
				}
			}
			if time.Now().Before(next) {
				continue
			}
			refs, drained := runnerRefs(c.RunnerDirs)
			r := fleet.Report{Schema: 1, ID: id, Name: c.Name, OS: runtime.GOOS, OSVersion: osVersion, Arch: runtime.GOARCH, Cores: runtime.NumCPU(), CPU: latest, CPUPeak: peak, Runners: refs, Drained: drained}
			if m, e := mem.VirtualMemoryWithContext(ctx); e == nil {
				r.Memory = &fleet.Memory{Total: m.Total, Used: m.Used, Available: m.Available}
			}
			if s, e := mem.SwapMemoryWithContext(ctx); e == nil {
				r.Swap = &fleet.Swap{Used: s.Used, Total: s.Total, In: s.Sin, Out: s.Sout}
			}
			if path := diskPath(c.RunnerDirs); path != "" {
				if d, e := disk.UsageWithContext(ctx, path); e == nil {
					r.Disk = &fleet.Disk{Total: d.Total, Free: d.Free}
				}
			}
			if l, e := load.AvgWithContext(ctx); e == nil {
				r.Load = &l.Load1
			}
			r.Uptime, _ = host.UptimeWithContext(ctx)
			r.Power = power(ctx, c.PowerStatus)
			if c.SlotsStateDir != "" {
				r.Slots = slotsReport(c.SlotsStateDir, c.SlotRunners, time.Now())
			}
			if c.WorkerStatus != nil {
				status := c.WorkerStatus()
				r.Worker = &status
			}
			data, e := json.Marshal(r)
			if e != nil {
				log.Printf("cannot encode host telemetry: %v", e)
				latest, peak = nil, nil
				next = time.Now().Add(15 * time.Second)
				continue
			}
			req, e := http.NewRequestWithContext(ctx, "POST", c.Endpoint, bytes.NewReader(data))
			if e != nil {
				return e
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", version.UserAgent())
			resp, e := client.Do(req)
			ok := false
			reason := ""
			if e == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				ok = resp.StatusCode == 204
				if !ok {
					reason = fmt.Sprintf("HTTP %d", resp.StatusCode)
				}
			} else {
				reason = e.Error()
			}
			if ok && (!stamped || runtime.GOOS == "windows") {
				if e := os.WriteFile(stamp, []byte(version.String()+"\n"), 0600); e != nil {
					if !stampFailed {
						log.Print("cannot record accepted report: ", e)
					}
					stampFailed = true
				} else {
					stamped = true
					stampFailed = false
				}
			}
			if ok {
				if wasFailing {
					log.Print("telemetry connection recovered")
				}
				failures = 0
				wasFailing = false
				next = time.Now().Add(15 * time.Second)
			} else {
				failures++
				if !wasFailing {
					log.Printf("telemetry unavailable (%s); backing off without affecting builds", reason)
				}
				wasFailing = true
				delay := 15 * time.Second * time.Duration(1<<min(failures, 4))
				next = time.Now().Add(delay)
			}
			latest = nil
			peak = nil
		}
	}
}
