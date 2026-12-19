//go:build !windows

package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUnixSocketTimedPauseAndResume(t *testing.T) {
	// Unix socket paths are limited to about 100 bytes; TempDir can be longer.
	dir, err := os.MkdirTemp("/tmp", "orchard-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")
	pause := PauseFile(filepath.Join(dir, "pause"))
	control, listener, err := listenLocalControls(path, pause)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go control.serve(listener)
	command := func(req LocalRequest) Status {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		status, err := localCommandAt(ctx, path, req)
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket permissions: %v %v", info, err)
	}
	hours := 1.5
	state := command(LocalRequest{Command: "pause", Hours: &hours})
	if state.PauseUntil == nil || time.Until(*state.PauseUntil).Round(time.Minute) != 90*time.Minute {
		t.Fatalf("unexpected pause: %+v", state)
	}
	if state = command(LocalRequest{Command: "resume"}); state.PauseUntil != nil {
		t.Fatalf("resume kept the pause: %+v", state)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenLocalControls(path, pause); err == nil {
		t.Fatal("accepted a shared socket directory")
	}
}
