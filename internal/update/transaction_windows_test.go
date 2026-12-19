package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

type windowsFixture struct {
	*windowsUpdate
	pending     pendingWindowsUpdate
	binary      string
	tray        string
	steps       []string
	currentTask string
	currentTray string
}

func newWindowsFixture(t *testing.T) *windowsFixture {
	t.Helper()
	root := t.TempDir()
	f := &windowsFixture{windowsUpdate: &windowsUpdate{Options: Options{Dir: root, Logf: t.Logf}}}
	f.pending = pendingWindowsUpdate{Tag: "v0.2.0-rc.6", Previous: "v0.2.0-rc.5", PreviousTask: filepath.Join(root, "updater.exe"), PreviousTray: `"C:\previous\orchard-tray.exe"`}
	f.binary = filepath.Join(root, "versions", f.pending.Tag, "bin", "orchard.exe")
	f.tray = filepath.Join(filepath.Dir(f.binary), "orchard-tray.exe")
	if err := os.MkdirAll(filepath.Dir(f.binary), 0755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{f.installed(): "previous", f.binary: "candidate", f.tray: "tray"} {
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.currentTask, f.currentTray = f.pending.PreviousTask, f.pending.PreviousTray
	f.actions = windowsActions{
		stop:  func(context.Context) error { f.steps = append(f.steps, "drain"); return nil },
		start: func(context.Context) error { f.steps = append(f.steps, "start"); return nil },
		replace: func(ctx context.Context, source, target, backup string) error {
			f.steps = append(f.steps, "replace")
			return replaceWindowsBinary(ctx, source, target, backup)
		},
		healthy: func(string, time.Time) bool { f.steps = append(f.steps, "health"); return true },
		tray:    func(value string) error { f.steps = append(f.steps, "tray"); f.currentTray = value; return nil },
		task: func(_ context.Context, value string) error {
			f.steps = append(f.steps, "updater")
			f.currentTask = value
			return nil
		},
	}
	if err := writePending(f.journal(), f.pending); err != nil {
		t.Fatal(err)
	}
	return f
}

func checkText(t *testing.T, name, want string) {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil || string(data) != want {
		t.Fatalf("%s: got %q, %v; want %q", name, data, err, want)
	}
}

func TestWindowsUpdateSwitchesAllComponentsAfterHealth(t *testing.T) {
	f := newWindowsFixture(t)
	if err := f.activate(context.Background(), f.binary, f.tray, f.pending); err != nil {
		t.Fatal(err)
	}
	checkText(t, f.installed(), "candidate")
	checkText(t, f.backup(), "previous")
	if f.currentTask != f.binary || f.currentTray == f.pending.PreviousTray {
		t.Fatalf("tray/updater not switched: %s, %s", f.currentTray, f.currentTask)
	}
	if _, err := os.Stat(f.journal()); !os.IsNotExist(err) {
		t.Fatal("successful update retained recovery journal")
	}
	if want := []string{"drain", "replace", "start", "health", "tray", "updater"}; !reflect.DeepEqual(f.steps, want) {
		t.Fatalf("activation order %v, want %v", f.steps, want)
	}
}

func TestWindowsUpdateRollsBackOnFailedHealthOrInterruptedCommit(t *testing.T) {
	for _, phase := range []string{"health", "after-tray", "before-replace"} {
		t.Run(phase, func(t *testing.T) {
			f := newWindowsFixture(t)
			if phase == "health" {
				f.actions.healthy = func(string, time.Time) bool { return false }
				if err := f.activate(context.Background(), f.binary, f.tray, f.pending); !errors.Is(err, errWindowsCandidateHealth) {
					t.Fatalf("failed health: %v", err)
				}
			} else if phase == "after-tray" {
				if err := replaceWindowsBinary(context.Background(), f.binary, f.installed(), f.backup()); err != nil {
					t.Fatal(err)
				}
				f.currentTray, f.currentTask = f.tray, f.binary
			}
			if err := f.recover(context.Background()); err != nil {
				t.Fatal(err)
			}
			checkText(t, f.installed(), "previous")
			if f.currentTray != f.pending.PreviousTray || f.currentTask != f.pending.PreviousTask {
				t.Fatal("rollback did not restore tray and updater")
			}
			if _, err := os.Stat(f.journal()); !os.IsNotExist(err) {
				t.Fatal("recovered update retained its journal")
			}
			if err := f.recover(context.Background()); err != nil {
				t.Fatalf("recovery was not idempotent: %v", err)
			}
		})
	}
}
