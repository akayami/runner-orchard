//go:build !windows

package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// listenLocalControls serves the control socket. Its directory must be private
// to the runner account: only that account may pause or resume the worker.
func listenLocalControls(path string, pause PauseFile) (*localControls, net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, nil, err
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm()&0077 != 0 {
		return nil, nil, fmt.Errorf("control socket directory %s must be private (0700)", dir)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, nil, err
	}
	return newControls(pause), listener, nil
}

func localCommandAt(ctx context.Context, path string, request LocalRequest) (Status, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return Status{}, fmt.Errorf("Orchard agent is not running (%s): %w", path, err)
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	return exchange(conn, deadline, ok, request)
}
