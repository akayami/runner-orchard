//go:build windows

package update

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/akayami/runner-orchard/internal/worker"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	windowsSupervisor = "RunnerOrchardSupervisor"
	windowsRunner     = "actions.runner.Orchard.Windows"
	windowsTask       = "RunnerOrchardUpdate"
	trayRunKey        = `SOFTWARE\Microsoft\Windows\CurrentVersion\Run`
	trayRunName       = "RunnerOrchard"
)

type pendingWindowsUpdate struct {
	Tag          string `json:"tag"`
	Previous     string `json:"previous"`
	PreviousTask string `json:"previous_task"`
	PreviousTray string `json:"previous_tray"`
}

type windowsUpdate struct {
	Options
	config     string
	executable string
	actions    windowsActions
}

// The transaction coordinates the Windows service, atomic file replacement,
// tray registration and scheduled task. Keep those OS operations together so
// recovery ordering can be tested without touching an installed runner.
type windowsActions struct {
	stop    func(context.Context) error
	start   func(context.Context) error
	replace func(context.Context, string, string, string) error
	tray    func(string) error
	task    func(context.Context, string) error
	healthy func(string, time.Time) bool
}

var errWindowsCandidateHealth = errors.New("new Windows supervisor did not become healthy")

// RunWindows is invoked by the SYSTEM scheduled task from a protected copy of
// Orchard, distinct from the supervisor/CLI executable being replaced.
func RunWindows(ctx context.Context, o Options, service, config string) error {
	if service != windowsSupervisor || o.Arch != "amd64" || !filepath.IsAbs(o.Dir) ||
		!strings.EqualFold(config, filepath.Join(o.Dir, "private", "supervisor.json")) ||
		!strings.EqualFold(o.Stamp, filepath.Join(o.Dir, "private", "last-report")) {
		return errors.New("invalid Windows updater installation configuration")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.EqualFold(executable, filepath.Join(o.Dir, "orchard.exe")) {
		return errors.New("run the RunnerOrchardUpdate scheduled task to update Windows")
	}
	u := &windowsUpdate{Options: o, config: config, executable: executable}
	u.actions = windowsActions{
		stop: stopWindowsSupervisor, start: startWindowsSupervisor,
		replace: replaceWindowsBinary, tray: writeTrayRun,
		task: u.changeTask, healthy: u.windowsHealthy,
	}
	if !u.validUpdaterPath(executable) {
		return errors.New("Windows updater must run from the protected installation directory")
	}
	if err := u.verifyService(); err != nil {
		return err
	}
	lockName, err := windows.UTF16PtrFromString(filepath.Join(o.Dir, "update.lock"))
	if err != nil {
		return err
	}
	lock, err := windows.CreateFile(lockName, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil // another updater has the installation lock
	}
	if err != nil {
		return fmt.Errorf("lock Windows update: %w", err)
	}
	defer windows.CloseHandle(lock)
	logPath := filepath.Join(o.Dir, "update.log")
	if info, err := os.Stat(logPath); err == nil && info.Size() > 1<<20 {
		_ = os.Rename(logPath, logPath+".previous")
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	u.Logf = log.New(io.MultiWriter(logFile, os.Stderr), "", log.LstdFlags).Printf
	_, pendingErr := os.Stat(u.journal())
	if err := u.recover(ctx); err != nil {
		u.Logf("recover interrupted update: %v", err)
		return err
	}
	if pendingErr == nil {
		// The recovered task points at the previous executable. Let that
		// executable perform the next check rather than starting another
		// transaction with a stale assumption about the active task.
		return nil
	}
	out, err := exec.CommandContext(ctx, u.installed(), "version").Output()
	if err != nil {
		return fmt.Errorf("read installed version: %w", err)
	}
	u.Current = strings.TrimSpace(string(out))
	u.InstallWindows = u.install
	err = Run(ctx, u.Options)
	if err != nil {
		u.Logf("update: %v", err)
	}
	// The installed tray path remains correct even when a desktop session
	// could not be migrated immediately. Retry the older tray on later runs.
	if _, pendingErr := os.Stat(u.journal()); os.IsNotExist(pendingErr) {
		if trayErr := u.refreshLegacyTray(ctx); trayErr != nil {
			u.Logf("legacy tray migration: %v", trayErr)
		}
	}
	return err
}

func (u *windowsUpdate) windowsHealthy(tag string, since time.Time) bool {
	if !u.healthy(tag, since) {
		return false
	}
	// A report alone could have been accepted just before a service crash.
	// Require the new supervisor's local lifecycle control to respond too.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		request, stop := context.WithTimeout(ctx, 3*time.Second)
		status, err := worker.LocalCommand(request, worker.LocalRequest{Command: "status"})
		stop()
		if err == nil && status.State != "starting" && status.State != "offline-error" {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
}

func (u *windowsUpdate) refreshLegacyTray(ctx context.Context) error {
	if value, trayErr := readTrayRun(); trayErr == nil && value != "" {
		tray := strings.Trim(value, `"`)
		if u.validUpdaterPath(filepath.Join(filepath.Dir(tray), "orchard.exe")) && strings.EqualFold(filepath.Base(tray), "orchard-tray.exe") {
			if trayErr := migrateLegacyTray(u.Dir, tray); trayErr != nil {
				return trayErr
			}
			// Retain the original tray entry points for old shortcuts. They
			// are now the same signed tray or the signed compatibility script.
			if err := refreshOptionalFile(ctx, tray, filepath.Join(u.Dir, "orchard-tray.exe")); err != nil {
				return err
			}
			legacyScript := filepath.Join(filepath.Dir(filepath.Dir(tray)), "windows", "tray.ps1")
			if err := refreshOptionalFile(ctx, legacyScript, filepath.Join(u.Dir, "tray.ps1")); err != nil {
				return err
			}
		}
	}
	return nil
}

func refreshOptionalFile(ctx context.Context, source, installed string) error {
	old, err := os.ReadFile(installed)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	newData, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if bytes.Equal(old, newData) {
		return nil
	}
	return replaceWindowsBinary(ctx, source, installed, "")
}

func (u *windowsUpdate) installed() string { return filepath.Join(u.Dir, "orchard.exe") }
func (u *windowsUpdate) backup() string    { return filepath.Join(u.Dir, "orchard.previous.exe") }
func (u *windowsUpdate) journal() string   { return filepath.Join(u.Dir, "update-pending.json") }

func (u *windowsUpdate) verifyService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(windowsSupervisor)
	if err != nil {
		return err
	}
	defer s.Close()
	config, err := s.Config()
	if err != nil {
		return err
	}
	args, err := windows.DecomposeCommandLine(config.BinaryPathName)
	if err != nil || len(args) != 4 || !strings.EqualFold(args[0], u.installed()) ||
		args[1] != "supervise" || args[2] != "-config" || !strings.EqualFold(args[3], u.config) ||
		config.StartType != mgr.StartAutomatic || !strings.EqualFold(config.ServiceStartName, `NT SERVICE\`+windowsSupervisor) {
		return errors.New("Windows supervisor service does not match the expected installation")
	}
	return nil
}

func (u *windowsUpdate) validUpdaterPath(p string) bool {
	if strings.EqualFold(p, filepath.Join(u.Dir, "updater.exe")) {
		return true
	}
	rel, err := filepath.Rel(filepath.Join(u.Dir, "versions"), p)
	parts := strings.Split(rel, string(filepath.Separator))
	if err != nil || len(parts) != 3 || parts[1] != "bin" || parts[2] != "orchard.exe" {
		return false
	}
	_, ok := parse(parts[0])
	return ok
}

func (u *windowsUpdate) install(ctx context.Context, tag string, archive []byte) error {
	// A running job must never be interrupted for an update. The supervisor
	// also drains the listener on stop, covering a job assigned after this check.
	statusCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	status, err := worker.LocalCommand(statusCtx, worker.LocalRequest{Command: "status"})
	cancel()
	if err != nil {
		return fmt.Errorf("cannot inspect Windows supervisor: %w", err)
	}
	if status.Busy {
		u.Logf("runner is busy; deferring %s", tag)
		return nil
	}
	bundle, err := extractWindowsBundle(u.Dir, tag, archive)
	if err != nil {
		return err
	}
	binary := filepath.Join(bundle, "bin", "orchard.exe")
	tray := filepath.Join(bundle, "bin", "orchard-tray.exe")
	out, err := exec.CommandContext(ctx, binary, "version").Output()
	if err != nil || strings.TrimSpace(string(out)) != tag {
		return fmt.Errorf("%s: supervisor failed version check", tag)
	}
	if err := exec.CommandContext(ctx, tray, "--check-version", tag).Run(); err != nil {
		return fmt.Errorf("%s: tray failed version check: %w", tag, err)
	}
	oldTray, err := readTrayRun()
	if err != nil {
		return err
	}
	pending := pendingWindowsUpdate{Tag: tag, Previous: u.Current, PreviousTask: u.executable, PreviousTray: oldTray}
	if err := os.Remove(u.backup()); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := writePending(u.journal(), pending); err != nil {
		return err
	}
	if err := u.activate(ctx, binary, tray, pending); err != nil {
		u.Logf("%s activation failed: %v; rolling back", tag, err)
		// Use a fresh deadline so an expired update context cannot prevent
		// restoration of the stopped supervisor. An interrupted rollback is
		// retried automatically by the task at startup or its next interval.
		recovery, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		rollbackStarted := time.Now()
		if rollbackErr := u.recover(recovery); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("rollback pending: %w", rollbackErr))
		}
		// Only quarantine a release if the previous supervisor can report.
		// An outage or a transient drain/install failure should be retried.
		if errors.Is(err, errWindowsCandidateHealth) && u.actions.healthy(pending.Previous, rollbackStarted) {
			if f, fileErr := os.OpenFile(filepath.Join(u.Dir, "bad-versions"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600); fileErr == nil {
				fmt.Fprintln(f, tag)
				f.Close()
			}
		}
		return fmt.Errorf("%s failed and was rolled back: %w", tag, err)
	}
	u.Logf("%s is running and reporting; updater and tray published", tag)
	if err := u.pruneWindowsVersions(tag, pending.Previous); err != nil {
		u.Logf("retaining older Windows bundles: %v", err)
	}
	return nil
}

// Keep the current and preceding bundle, plus any directory whose updater or
// tray is still running (for example in a disconnected desktop session).
func (u *windowsUpdate) pruneWindowsVersions(current, previous string) error {
	root := filepath.Join(u.Dir, "versions")
	name, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	if attributes, err := windows.GetFileAttributes(name); err != nil || attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("version directory is not a regular directory")
	}
	active, err := activeWindowsExecutables()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, ok := parse(entry.Name()); !ok || !entry.IsDir() || entry.Name() == current || entry.Name() == previous {
			continue
		}
		target := filepath.Join(root, entry.Name())
		prefix := strings.ToLower(target + string(filepath.Separator))
		inUse := false
		for _, executable := range active {
			if strings.HasPrefix(strings.ToLower(executable), prefix) {
				inUse = true
				break
			}
		}
		if !inUse {
			path, err := windows.UTF16PtrFromString(target)
			if err != nil {
				return err
			}
			if attributes, err := windows.GetFileAttributes(path); err != nil || attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				continue
			}
			if err := os.RemoveAll(target); err != nil {
				return err
			}
		}
	}
	return nil
}

func activeWindowsExecutables() ([]string, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	var paths []string
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if !strings.EqualFold(name, "orchard.exe") && !strings.EqualFold(name, "orchard-tray.exe") {
			continue
		}
		process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, entry.ProcessID)
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			continue
		}
		if err != nil {
			return nil, err
		}
		buffer := make([]uint16, 32768)
		size := uint32(len(buffer))
		err = windows.QueryFullProcessImageName(process, 0, &buffer[0], &size)
		windows.CloseHandle(process)
		if err != nil {
			return nil, err
		}
		paths = append(paths, windows.UTF16ToString(buffer[:size]))
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, err
	}
	return paths, nil
}

func (u *windowsUpdate) activate(ctx context.Context, binary, tray string, pending pendingWindowsUpdate) error {
	if err := u.actions.stop(ctx); err != nil {
		return err
	}
	if err := u.actions.replace(ctx, binary, u.installed(), u.backup()); err != nil {
		return err
	}
	started := time.Now()
	if err := u.actions.start(ctx); err != nil {
		return errors.Join(errWindowsCandidateHealth, err)
	}
	if !u.actions.healthy(pending.Tag, started) {
		return errWindowsCandidateHealth
	}
	if pending.PreviousTray != "" {
		if err := u.actions.tray(windows.ComposeCommandLine([]string{tray})); err != nil {
			return err
		}
	}
	if err := u.actions.task(ctx, binary); err != nil {
		return err
	}
	return os.Remove(u.journal())
}

func (u *windowsUpdate) recover(ctx context.Context) error {
	data, err := os.ReadFile(u.journal())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var pending pendingWindowsUpdate
	if err := json.Unmarshal(data, &pending); err != nil || !u.validUpdaterPath(pending.PreviousTask) {
		return errors.New("invalid Windows update recovery journal")
	}
	if _, err := os.Stat(u.backup()); err == nil {
		if err := u.actions.stop(ctx); err != nil {
			return err
		}
		if err := u.actions.replace(ctx, u.backup(), u.installed(), ""); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := u.actions.tray(pending.PreviousTray); err != nil {
		return err
	}
	if err := u.actions.task(ctx, pending.PreviousTask); err != nil {
		return err
	}
	if err := u.actions.start(ctx); err != nil {
		return err
	}
	if err := os.Remove(u.journal()); err != nil {
		return err
	}
	u.Logf("recovered Windows installation to %s", pending.Previous)
	return nil
}

func writePending(path string, pending pendingWindowsUpdate) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(pending); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (u *windowsUpdate) changeTask(ctx context.Context, executable string) error {
	args := []string{executable, "update", "-dir", u.Dir, "-config", u.config, "-service", windowsSupervisor, "-repo", u.Repo}
	if u.Prerelease {
		args = append(args, "-prerelease")
	}
	// The standard Windows installation needs only `update`; avoid the
	// Task Scheduler command-line length limit for the usual installation.
	if strings.EqualFold(u.Dir, filepath.Join(os.Getenv("ProgramData"), "RunnerOrchard")) && u.Repo == "akayami/runner-orchard" {
		args = []string{executable, "update"}
		if u.Prerelease {
			args = append(args, "-prerelease")
		}
	}
	cmd := exec.CommandContext(ctx, filepath.Join(os.Getenv("SystemRoot"), "System32", "schtasks.exe"), "/Change", "/TN", windowsTask, "/TR", windows.ComposeCommandLine(args))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("switch updater task: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func readTrayRun() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, trayRunKey, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer k.Close()
	value, _, err := k.GetStringValue(trayRunName)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	return value, err
}

func writeTrayRun(value string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, trayRunKey, registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer k.Close()
	if value == "" {
		err := k.DeleteValue(trayRunName)
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	return k.SetStringValue(trayRunName, value)
}

func stopWindowsSupervisor(ctx context.Context) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(windowsSupervisor)
	if err != nil {
		return err
	}
	defer s.Close()
	status, err := s.Query()
	if err != nil {
		return err
	}
	if status.State != svc.Stopped && status.State != svc.StopPending {
		if _, err := s.Control(svc.Stop); err != nil {
			return err
		}
	}
	if err := waitServiceState(ctx, s, svc.Stopped); err != nil {
		return err
	}
	runner, err := m.OpenService(windowsRunner)
	if err != nil {
		return err
	}
	defer runner.Close()
	status, err = runner.Query()
	if err != nil || status.State != svc.Stopped {
		return errors.New("GitHub runner did not drain; refusing to replace supervisor")
	}
	return nil
}

func startWindowsSupervisor(ctx context.Context) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(windowsSupervisor)
	if err != nil {
		return err
	}
	defer s.Close()
	status, err := s.Query()
	if err != nil {
		return err
	}
	if status.State == svc.StopPending {
		if err := waitServiceState(ctx, s, svc.Stopped); err != nil {
			return err
		}
		status.State = svc.Stopped
	}
	if status.State == svc.Stopped {
		if err := s.Start(); err != nil {
			return err
		}
	}
	return waitServiceState(ctx, s, svc.Running)
}

func waitServiceState(ctx context.Context, service *mgr.Service, want svc.State) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		status, err := service.Query()
		if err != nil {
			return err
		}
		if status.State == want {
			return nil
		}
		if want == svc.Running && status.State == svc.Stopped {
			return fmt.Errorf("supervisor stopped while starting (exit %d)", status.Win32ExitCode)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

var replaceFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")

// ReplaceFile preserves the installed CLI's ACL, and keeps the previous image
// as the recovery file in the same protected directory.
func replaceWindowsBinary(ctx context.Context, source, target, backup string) error {
	// ReplaceFileW can leave the original at its backup name if a host is
	// interrupted during the rename. The recovery image already has the
	// original ACL, so move it back when the destination is absent.
	if _, err := os.Stat(target); os.IsNotExist(err) && backup == "" {
		from, err := windows.UTF16PtrFromString(source)
		if err != nil {
			return err
		}
		to, err := windows.UTF16PtrFromString(target)
		if err != nil {
			return err
		}
		return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	f, err := os.CreateTemp(filepath.Dir(target), ".orchard-next-*.exe")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = io.Copy(f, input); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	from, _ := windows.UTF16PtrFromString(f.Name())
	to, _ := windows.UTF16PtrFromString(target)
	var previous *uint16
	if backup != "" {
		previous, _ = windows.UTF16PtrFromString(backup)
	}
	for attempt := 0; attempt < 20; attempt++ {
		result, _, callErr := replaceFile.Call(uintptr(unsafe.Pointer(to)), uintptr(unsafe.Pointer(from)), uintptr(unsafe.Pointer(previous)), 0, 0, 0)
		if result != 0 {
			return nil
		}
		if !errors.Is(callErr, windows.ERROR_SHARING_VIOLATION) && !errors.Is(callErr, windows.ERROR_ACCESS_DENIED) {
			return callErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("installed orchard.exe is still in use")
}
