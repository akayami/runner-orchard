package collector

import (
	"os"
	"path/filepath"
	"testing"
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
