package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// New trays follow the protected HKLM Run value and restart themselves in the
// same user session. Migrate older trays which predate that capability when
// the first signed Windows update is installed by the SYSTEM task.
func migrateLegacyTray(root, replacement string) error {
	legacyNative := filepath.Join(root, "orchard-tray.exe")
	legacyScripts, scriptErr := legacyScriptProcesses(root)
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	var failures []error
	if scriptErr != nil {
		failures = append(failures, scriptErr)
	}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		name := windows.UTF16ToString(entry.ExeFile[:])
		switch {
		case strings.EqualFold(name, "orchard-tray.exe"):
			if err := replaceLegacyProcess(entry.ProcessID, legacyNative, replacement, 0); err != nil {
				failures = append(failures, err)
			}
		case legacyScripts[entry.ProcessID] != 0 && strings.EqualFold(name, "powershell.exe"):
			legacyPowerShell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
			if err := replaceLegacyProcess(entry.ProcessID, legacyPowerShell, replacement, legacyScripts[entry.ProcessID]); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// Only identify the exact legacy invocation installed by windows/install.ps1.
// Neither a PowerShell executable name nor a search for "orchard" in an
// arbitrary command line is sufficient to terminate a user's process.
func legacyScriptProcesses(root string) (map[uint32]uint64, error) {
	result := map[uint32]uint64{}
	if _, err := os.Stat(filepath.Join(root, "tray.ps1")); os.IsNotExist(err) {
		return result, nil
	}
	ps := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-Command", `
$expected = '"' + $env:ORCHARD_LEGACY_POWERSHELL + '" -NoProfile -WindowStyle Hidden -Sta -File "' + $env:ORCHARD_LEGACY_TRAY + '"'
Get-CimInstance Win32_Process -Filter "Name='powershell.exe'" | Where-Object { $_.CommandLine -ieq $expected } | ForEach-Object { '{0}:{1}' -f $_.ProcessId,$_.CreationDate.ToFileTimeUtc() }
`)
	cmd.Env = append(os.Environ(), "ORCHARD_LEGACY_POWERSHELL="+ps, "ORCHARD_LEGACY_TRAY="+filepath.Join(root, "tray.ps1"))
	out, err := cmd.Output()
	if err != nil {
		return result, fmt.Errorf("inspect legacy script tray: %w", err)
	}
	for _, line := range strings.Fields(string(out)) {
		id, created, found := strings.Cut(line, ":")
		if !found {
			return result, errors.New("invalid legacy tray process information")
		}
		pid, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			return result, err
		}
		stamp, err := strconv.ParseUint(created, 10, 64)
		if err != nil {
			return result, err
		}
		result[uint32(pid)] = stamp
	}
	return result, nil
}

func replaceLegacyProcess(pid uint32, expected, replacement string, created uint64) error {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil // the process has already exited
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	name := make([]uint16, 32768)
	size := uint32(len(name))
	if err := windows.QueryFullProcessImageName(process, 0, &name[0], &size); err != nil {
		return err
	}
	if !strings.EqualFold(windows.UTF16ToString(name[:size]), expected) {
		return nil
	}
	if created != 0 {
		var started, exited, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(process, &started, &exited, &kernel, &user); err != nil {
			return err
		}
		actual := uint64(started.HighDateTime)<<32 | uint64(started.LowDateTime)
		// CIM's creation timestamp can be rounded. Reject a reused PID.
		if actual+10000 < created || created+10000 < actual {
			return nil
		}
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(pid, &session); err != nil {
		return err
	}
	if session == 0 {
		return nil
	}
	var token windows.Token
	if err := windows.WTSQueryUserToken(session, &token); err != nil {
		return err
	}
	defer token.Close()
	// Obtain the actual user's environment and token before stopping the old
	// tray. The replacement must never execute as SYSTEM on a user desktop.
	var environment *uint16
	if err := windows.CreateEnvironmentBlock(&environment, token, false); err != nil {
		return err
	}
	defer windows.DestroyEnvironmentBlock(environment)
	app, err := windows.UTF16PtrFromString(replacement)
	if err != nil {
		return err
	}
	command, _ := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{replacement, "--handoff"}))
	desktop, _ := windows.UTF16PtrFromString(`winsta0\default`)
	working, _ := windows.UTF16PtrFromString(filepath.Dir(replacement))
	startup := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Desktop: desktop}
	var child windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, app, command, nil, nil, false, windows.CREATE_UNICODE_ENVIRONMENT, environment, working, &startup, &child); err != nil {
		return fmt.Errorf("start updated tray in session %d: %w", session, err)
	}
	windows.CloseHandle(child.Thread)
	windows.CloseHandle(child.Process)
	// The replacement waits for the previous tray's session-local mutex.
	// Only stop the old UI after successfully starting its successor.
	if err := windows.TerminateProcess(process, 0); err != nil {
		return err
	}
	if result, err := windows.WaitForSingleObject(process, 5000); err != nil || result != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("legacy tray did not exit in session %d", session)
	}
	return nil
}
