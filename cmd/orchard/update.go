package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/akayami/runner-orchard/internal/collector"
	"github.com/akayami/runner-orchard/internal/release"
	"github.com/akayami/runner-orchard/internal/update"
	"github.com/akayami/runner-orchard/internal/version"
)

// updateCommand installs the newest signed release, restarts the collector
// service and rolls back if the new collector does not report.
func updateCommand(args []string) error {
	defaultDir, defaultConfig, defaultService := "", "", ""
	if runtime.GOOS == "windows" {
		defaultDir = filepath.Join(os.Getenv("ProgramData"), "RunnerOrchard")
		defaultConfig = filepath.Join(defaultDir, "private", "supervisor.json")
		defaultService = "RunnerOrchardSupervisor"
	}
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	dir := fs.String("dir", defaultDir, "installation directory")
	config := fs.String("config", defaultConfig, "collector or agent configuration JSON (locates the report stamp)")
	service := fs.String("service", defaultService, "collector or supervisor service")
	pre := fs.Bool("prerelease", false, "also install pre-releases")
	repo := fs.String("repo", "akayami/runner-orchard", "GitHub repository publishing releases")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *config == "" || *service == "" {
		return fmt.Errorf("usage: orchard update -dir DIR -config FILE -service NAME [-prerelease]")
	}
	data, err := os.ReadFile(*config)
	if err != nil {
		return fmt.Errorf("cannot read collector configuration")
	}
	// Accept a collector configuration or an agent configuration that nests one.
	var nested struct {
		Collector *collector.Config `json:"collector"`
	}
	var c collector.Config
	if err := json.Unmarshal(data, &nested); err == nil && nested.Collector != nil {
		c = *nested.Collector
	} else if err := json.Unmarshal(data, &c); err != nil {
		return fmt.Errorf("invalid collector configuration: %w", err)
	}
	keys, err := release.TrustedKeys()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	timeout := 10 * time.Minute
	if runtime.GOOS == "windows" {
		timeout = 45 * time.Minute // a job assigned during draining must finish safely
	}
	ctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	options := update.Options{
		Repo: *repo, API: "https://api.github.com", Dir: *dir, Stamp: collector.StampPath(c),
		Prerelease: *pre, Current: version.String(), OS: runtime.GOOS, Arch: runtime.GOARCH,
		Keys: keys, Client: &http.Client{Timeout: 5 * time.Minute},
		Restart:       func() error { return restartService(*service) },
		HealthTimeout: 3 * time.Minute,
		Logf:          log.Printf,
	}
	if runtime.GOOS == "windows" {
		return update.RunWindows(ctx, options, *service, *config)
	}
	return update.Run(ctx, options)
}

func restartService(name string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("/bin/launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/%s", os.Getuid(), name))
	case "linux":
		cmd = exec.Command("systemctl", "restart", name)
	default:
		return fmt.Errorf("service restart is not supported on %s", runtime.GOOS)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("restarting %s: %v: %s", name, err, out)
	}
	return nil
}
