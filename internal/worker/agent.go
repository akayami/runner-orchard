//go:build !windows

package worker

import (
	"context"
	"fmt"
	"path/filepath"
)

// AgentConfig configures `orchard supervise` on macOS. Without a lifecycle
// endpoint the agent only collects telemetry and reports the runner's state;
// with one it also gates the runner on AC power and manual pauses, exactly as
// the Windows supervisor does.
type AgentConfig struct {
	RunnerService string `json:"runner_service"` // launchd label of the GitHub runner
	RunnerDir     string `json:"runner_dir"`
	Endpoint      string `json:"lifecycle_endpoint,omitempty"`
	TokenFile     string `json:"token_file,omitempty"`
	CAFile        string `json:"ca_file,omitempty"`
	RunnerID      int64  `json:"runner_id,omitempty"`
	PauseFile     string `json:"pause_file"`
	ControlSocket string `json:"control_socket"`
}

func (c AgentConfig) Validate() error {
	for _, p := range []string{c.RunnerDir, c.PauseFile, c.ControlSocket} {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("agent paths must be absolute")
		}
	}
	if c.Endpoint != "" && (!filepath.IsAbs(c.TokenFile) || c.RunnerID <= 0) {
		return fmt.Errorf("a lifecycle endpoint needs an absolute token_file and runner_id")
	}
	if c.CAFile != "" && !filepath.IsAbs(c.CAFile) {
		return fmt.Errorf("ca_file must be absolute")
	}
	return nil
}

// LocalCommandAt sends a status, pause or resume request to a running agent.
func LocalCommandAt(ctx context.Context, path string, request LocalRequest) (Status, error) {
	return localCommandAt(ctx, path, request)
}
