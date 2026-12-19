package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// launchdListener controls the GitHub runner's LaunchAgent in the login session.
type launchdListener struct {
	label, plist, root string
}

func newLaunchdListener(label, root string) (launchdListener, error) {
	if !strings.HasPrefix(label, "actions.runner.") || strings.ContainsAny(label, "/ ") {
		return launchdListener{}, fmt.Errorf("expected a GitHub Actions runner LaunchAgent label")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return launchdListener{}, err
	}
	plist := filepath.Join(home, "Library/LaunchAgents", label+".plist")
	if _, err := os.Stat(plist); err != nil {
		return launchdListener{}, fmt.Errorf("runner LaunchAgent %s: %w", plist, err)
	}
	return launchdListener{label: label, plist: plist, root: filepath.Clean(root)}, nil
}

func launchctl(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (l launchdListener) domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

// Running reports whether the runner's LaunchAgent is loaded. It keeps the
// listener alive while loaded, so loaded and running coincide.
func (l launchdListener) Running() (bool, error) {
	err := launchctl("print", l.domain()+"/"+l.label)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return false, nil
	}
	return err == nil, err
}

func (l launchdListener) Start() error { return launchctl("bootstrap", l.domain(), l.plist) }
func (l launchdListener) Stop() error  { return launchctl("bootout", l.domain()+"/"+l.label) }
func (l launchdListener) Busy() (bool, error) {
	return darwinRunnerBusy(l.root)
}

// RunAgent serves local controls, runs the collector and, with a lifecycle
// binding, supervises the runner until ctx ends. Stopping the agent (for
// example during an update) leaves the runner exactly as it is.
func RunAgent(ctx context.Context, config AgentConfig, collect func(context.Context, func() Status)) error {
	if err := config.Validate(); err != nil {
		return err
	}
	// A reporting-only agent may run beside custom workers with no Orchard runner.
	var listener launchdListener
	if config.RunnerService != "" || config.Endpoint != "" {
		var err error
		if listener, err = newLaunchdListener(config.RunnerService, config.RunnerDir); err != nil {
			return err
		}
	}
	pause := PauseFile(config.PauseFile)
	control, socket, err := listenLocalControls(config.ControlSocket, pause)
	if err != nil {
		return fmt.Errorf("cannot open the local control socket: %w", err)
	}
	defer socket.Close()
	go control.serve(socket)

	var supervisor *Supervisor
	if config.Endpoint != "" {
		token, err := os.ReadFile(config.TokenFile)
		if err != nil {
			return fmt.Errorf("cannot read lifecycle credential")
		}
		remote, err := NewRemoteControl(config.Endpoint, strings.TrimSpace(string(token)))
		if err != nil {
			return err
		}
		if config.CAFile != "" {
			pem, err := os.ReadFile(config.CAFile)
			if err != nil {
				return fmt.Errorf("cannot read console CA file")
			}
			if err := remote.TrustCA(pem); err != nil {
				return err
			}
		}
		remote.ExpectRunner(config.RunnerID)
		drained := filepath.Join(config.RunnerDir, ".drained")
		supervisor = &Supervisor{Pause: pause, Power: ACPower, Remote: remote, Listener: listener,
			Held: func() bool { _, err := os.Stat(drained); return err == nil }}
	} else {
		control.unmanaged = true
	}

	if collect != nil {
		go collect(ctx, func() Status {
			control.mu.Lock()
			defer control.mu.Unlock()
			return control.status
		})
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var lastErr string
	for {
		var status Status
		if supervisor != nil {
			stepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			status, err = supervisor.Step(stepCtx, time.Now())
			cancel()
			if message := fmt.Sprint(err); err != nil && message != lastErr {
				log.Print(message)
				lastErr = message
			} else if err == nil && lastErr != "" {
				log.Print("worker supervision recovered")
				lastErr = ""
			}
		} else {
			status = Status{State: "unmanaged"}
			if listener.label != "" {
				busy, err := listener.Busy()
				status.Busy = busy && err == nil
			}
		}
		control.publish(status)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-control.changed:
		}
	}
}
