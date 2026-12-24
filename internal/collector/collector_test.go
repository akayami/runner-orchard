package collector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
)

func TestIdentityAndNonSecretRegistration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "id")
	one, e := identity(path)
	if e != nil {
		t.Fatal(e)
	}
	two, e := identity(path)
	if e != nil || one != two {
		t.Fatal("unstable identity")
	}
	if e = os.WriteFile(filepath.Join(dir, ".runner"), append([]byte{0xef, 0xbb, 0xbf}, []byte(`{"agentId":5,"gitHubUrl":"https://github.com/example"}`)...), 0600); e != nil {
		t.Fatal(e)
	}
	refs, drained := runnerRefs([]string{dir})
	if len(refs) != 1 || refs[0].Scope != "orgs/example" || *drained {
		t.Fatal(refs, drained)
	}
	_ = os.WriteFile(filepath.Join(dir, ".drained"), nil, 0600)
	_, drained = runnerRefs([]string{dir})
	if !*drained {
		t.Fatal("drain marker ignored")
	}
}

func TestLinuxPower(t *testing.T) {
	write := func(root, name, kind, online string) {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "type"), []byte(kind+"\n"), 0o644)
		if online != "" {
			_ = os.WriteFile(filepath.Join(dir, "online"), []byte(online+"\n"), 0o644)
		}
	}
	lid := func(root, state string) string {
		dir := filepath.Join(root, "LID0")
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "state"), []byte("state:      "+state+"\n"), 0o644)
		return root
	}
	for _, tc := range []struct {
		name   string
		setup  func(string)
		lid    string
		ac     *bool
		closed *bool
	}{
		{"laptop on mains", func(r string) { write(r, "AC", "Mains", "1"); write(r, "BAT0", "Battery", "") }, "open", ptr(true), ptr(false)},
		{"laptop on battery", func(r string) { write(r, "AC", "Mains", "0"); write(r, "BAT0", "Battery", "") }, "closed", ptr(false), ptr(true)},
		{"usb-c only", func(r string) {
			write(r, "AC", "Mains", "0")
			write(r, "ucsi", "USB", "1")
			write(r, "BAT0", "Battery", "")
		}, "", ptr(true), nil},
		{"desktop without supplies", func(string) {}, "", ptr(true), nil},
		{"battery without readable supply", func(r string) { write(r, "BAT0", "Battery", "") }, "", nil, nil},
	} {
		supplies, lids := t.TempDir(), t.TempDir()
		tc.setup(supplies)
		if tc.lid != "" {
			lid(lids, tc.lid)
		}
		p := linuxPower(supplies, lids)
		if !sameBool(p.AC, tc.ac) || !sameBool(p.LidClosed, tc.closed) {
			t.Fatalf("%s: ac=%v closed=%v", tc.name, p.AC, p.LidClosed)
		}
	}
	p := linuxPower(filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "missing"))
	if p.AC == nil || !*p.AC {
		t.Fatal("missing sysfs must not invent a battery")
	}
}

func ptr(v bool) *bool { return &v }

func sameBool(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestSlotsReport(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	read := func(gate, watchdog string) *fleet.SlotsReport {
		t.Helper()
		dir := t.TempDir()
		for name, content := range map[string]string{"gate.json": gate, "watchdog.json": watchdog} {
			if content == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		r := slotsReport(dir, nil, now)
		// Whatever the files contain, the console must accept the report.
		report := fleet.Report{Schema: 1, ID: "host-1", Name: "Host", OS: "linux", Arch: "x64", Cores: 4, Slots: r}
		if err := fleet.New().Ingest(report); err != nil {
			t.Fatal("console rejects the report:", err)
		}
		return r
	}
	r := read(`{"time":1799999998.5,"drain":false,"slots":{`+
		`"builder-1":{"state":"busy","since":1799999880.0,"wanted":"online"},`+
		`"emulator-1":{"state":"stopped","since":1799999000.0,"wanted":null}}}`,
		`{"time":1799999970.0,"live":1,"unsure":2,"waiting":3,"orphans":{"7:100":1,"8:200":2},"removed_total":4,"oldest_wait_seconds":900}`)
	if !r.Gate.Available || r.Gate.AgeSeconds != 1.5 || len(r.Gate.Slots) != 2 ||
		r.Gate.Slots["builder-1"] != (fleet.SlotState{State: "busy", Wanted: "online", Seconds: 120}) ||
		r.Gate.Slots["emulator-1"] != (fleet.SlotState{State: "stopped", Seconds: 1000}) {
		t.Fatal("gate:", r.Gate)
	}
	if !r.Watchdog.Available || r.Watchdog.AgeSeconds != 30 ||
		*r.Watchdog.Lock != (fleet.LockStats{OldestWaitSeconds: 900, Waiting: 3, Orphans: 2, Unsure: 2}) {
		t.Fatal("watchdog:", r.Watchdog)
	}
	slot := `{"state":"idle","since":1799999000,"wanted":"online"}`
	for name, gate := range map[string]string{
		"missing":       "",
		"malformed":     "{not json",
		"no time":       `{"slots":{"a":` + slot + `}}`,
		"outdated":      `{"time":1799999930,"slots":{"a":` + slot + `}}`,
		"no slots":      `{"time":1800000000,"slots":{}}`,
		"unknown state": `{"time":1800000000,"slots":{"a":{"state":"new","since":1799999000}}}`,
		"no since":      `{"time":1800000000,"slots":{"a":{"state":"idle"}}}`,
		"bad name":      `{"time":1800000000,"slots":{"../a":` + slot + `}}`,
		"too large":     `{"time":1800000000,"slots":{"a":` + slot + `},"x":"` + strings.Repeat("x", 17000) + `"}`,
	} {
		r := read(gate, "")
		if r.Gate.Available || r.Gate.Slots != nil || r.Watchdog.Available {
			t.Errorf("%s: reported as available: %+v", name, r.Gate)
		}
	}
	if read("", `{"time":1799999600,"oldest_wait_seconds":0}`).Watchdog.Available {
		t.Error("outdated watchdog reported as available")
	}
}

func TestSlotsReportRunnerReferences(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gate.json"), []byte(
		`{"time":1800000000,"drain":false,"slots":{"builder-1":{"state":"idle","since":1799999900,"wanted":"online","exclusive":false},"emulator-1":{"state":"stopped","since":1799999900,"wanted":"offline","exclusive":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runnerDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runnerDir, ".runner"), []byte(`{"agentId":7,"gitHubUrl":"https://github.com/example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := t.TempDir()
	r := slotsReport(dir, map[string]string{"builder-1": runnerDir, "emulator-1": missing}, now)
	if !r.Gate.Available {
		t.Fatal("gate not available")
	}
	b := r.Gate.Slots["builder-1"]
	if b.Runner == nil || b.Runner.ID != 7 || b.Runner.Scope != "orgs/example" || b.Exclusive {
		t.Fatal("builder-1 reference wrong:", b)
	}
	e := r.Gate.Slots["emulator-1"]
	if !e.Exclusive || e.Runner != nil {
		t.Fatal("emulator-1 wrong:", e)
	}
	// A missing runner file only means no reference; the console must accept it.
	report := fleet.Report{Schema: 1, ID: "host-1", Name: "Host", OS: "linux", Arch: "x64", Cores: 4, Slots: r}
	if err := fleet.New().Ingest(report); err != nil {
		t.Fatal("console rejects the report:", err)
	}
}
