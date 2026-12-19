//go:build darwin

package worker

import (
	"context"
	"os/exec"
	"time"
)

const darwinProbeTimeout = 5 * time.Second

// darwinACPower reports whether the Mac is on AC power, or nil if unknown.
func darwinACPower() *bool {
	ctx, cancel := context.WithTimeout(context.Background(), darwinProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/pmset", "-g", "batt").Output()
	if err != nil {
		return nil
	}
	return parsePmsetBatt(string(out))
}

// darwinRunnerBusy reports whether a Runner.Worker under root is running.
func darwinRunnerBusy(root string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), darwinProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-axo", "comm=").Output()
	if err != nil {
		return false, err
	}
	return parseRunnerWorkers(string(out), root), nil
}
