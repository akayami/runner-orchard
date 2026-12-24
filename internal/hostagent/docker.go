package hostagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const statusMissing = "missing"

const (
	commandTimeout = 30 * time.Second
	maxOutput      = 64 << 10
)

// Docker is what the agent needs from the host. An error means unknown.
type Docker interface {
	// Inspect returns the status (statusMissing without a container) and the
	// orchard.dispatch label.
	Inspect(ctx context.Context, container string) (status, label string, err error)
	Top(ctx context.Context, container string) (commands []string, err error)
	Create(ctx context.Context, service string, env []string) error
	// Start starts a created container and writes one line to its stdin.
	Start(ctx context.Context, container, line string) error
	Stop(ctx context.Context, container string) error
}

// CLI drives the docker command.
type CLI struct {
	ComposeFiles []string
	EnvFile      string
	// Timing of Start; zero means the default.
	timeout, check, settle time.Duration
}

func or(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

type capped struct {
	buffer bytes.Buffer
	over   bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(len(p), maxOutput-c.buffer.Len())
	c.buffer.Write(p[:n])
	c.over = c.over || n < len(p)
	return len(p), nil
}

func (c *CLI) run(ctx context.Context, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, or(c.timeout, commandTimeout))
	defer cancel()
	var stdout, stderr capped
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &stdout, &stderr, time.Second
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.buffer.String())
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, message[:min(len(message), 200)])
	}
	if stdout.over {
		return "", fmt.Errorf("docker %s: too much output", args[0])
	}
	return stdout.buffer.String(), nil
}

func (c *CLI) Inspect(ctx context.Context, container string) (string, string, error) {
	out, err := c.run(ctx, nil, "inspect", "--type", "container", "-f", `{{.State.Status}}|{{index .Config.Labels "orchard.dispatch"}}`, container)
	if err != nil {
		text := strings.ToLower(err.Error())
		if strings.Contains(text, "no such container") || strings.Contains(text, "no such object") {
			return statusMissing, "", nil
		}
		return "", "", err
	}
	status, label, ok := strings.Cut(strings.TrimSpace(out), "|")
	if !ok || status == "" {
		return "", "", errors.New("docker inspect: unreadable")
	}
	return status, label, nil
}

func (c *CLI) Top(ctx context.Context, container string) ([]string, error) {
	out, err := c.run(ctx, nil, "top", container, "-eo", "pid,comm")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "PID") {
		return nil, errors.New("docker top: unreadable")
	}
	var commands []string
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, errors.New("docker top: unreadable")
		}
		commands = append(commands, fields[1])
	}
	return commands, nil
}

// Create uses "up --no-start": "compose create" has no --no-deps.
func (c *CLI) Create(ctx context.Context, service string, env []string) error {
	args := []string{"compose"}
	for _, f := range c.ComposeFiles {
		args = append(args, "-f", f)
	}
	if c.EnvFile != "" {
		args = append(args, "--env-file", c.EnvFile)
	}
	_, err := c.run(ctx, env, append(args, "up", "--no-start", "--force-recreate", "--no-deps", service)...)
	return err
}

// Start attaches only long enough to hand over the line, then ends the client;
// the container keeps running. The line goes to stdin and nowhere else, and the
// client's output is discarded so it cannot reach a log or an error. The client
// forwards signals to the container, so it is only ever ended with SIGKILL.
func (c *CLI) Start(ctx context.Context, container, line string) error {
	cmd := exec.Command("docker", "start", "--attach", "--interactive", container)
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("docker start: %w", err)
	}
	written, done := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := io.WriteString(stdin, line+"\n")
		written <- err
		done <- cmd.Wait() // closes stdin, so only after the write
	}()
	kill := func() {
		_ = cmd.Process.Kill()
		<-done
	}
	deadline := time.NewTimer(or(c.timeout, commandTimeout))
	defer deadline.Stop()
	check := time.NewTicker(or(c.check, 200*time.Millisecond))
	defer check.Stop()
	for {
		select {
		case err := <-done:
			if failed := <-written; err == nil {
				err = failed
			}
			if err != nil {
				return fmt.Errorf("docker start: %w", err)
			}
			return nil
		case <-check.C:
			status, _, err := c.Inspect(ctx, container)
			if err != nil || status != "running" || len(written) == 0 {
				continue
			}
			if err := <-written; err != nil {
				kill()
				return fmt.Errorf("docker start: %w", err)
			}
			// Give the client time to forward the line.
			select {
			case <-done:
			case <-time.After(or(c.settle, time.Second)):
				kill()
			}
			return nil
		case <-deadline.C:
			kill()
			return errors.New("docker start: timed out")
		case <-ctx.Done():
			kill()
			return ctx.Err()
		}
	}
}

func (c *CLI) Stop(ctx context.Context, container string) error {
	_, err := c.run(ctx, nil, "stop", container)
	return err
}
