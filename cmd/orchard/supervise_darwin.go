package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/akayami/runner-orchard/internal/collector"
	"github.com/akayami/runner-orchard/internal/worker"
)

func defaultControlSocket() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/share/runner-orchard/agent/control.sock")
}

func workerCommand(command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	socket := flags.String("socket", defaultControlSocket(), "agent control socket")
	request := worker.LocalRequest{Command: command}
	var hours *float64
	if command == "pause" {
		hours = flags.Float64("hours", worker.DefaultPause.Hours(), "hours to pause")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected command arguments")
	}
	request.Hours = hours
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	status, err := worker.LocalCommandAt(ctx, *socket, request)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(status)
}

func workerPowerCommand(string, []string) error {
	return errors.New("power plan snapshots are Windows-only; macOS uses the power helper")
}

func supervise(dec *json.Decoder) error {
	var config struct {
		worker.AgentConfig
		Collector collector.Config `json:"collector"`
	}
	if err := dec.Decode(&config); err != nil {
		return fmt.Errorf("invalid agent configuration: %w", err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return worker.RunAgent(ctx, config.AgentConfig, func(ctx context.Context, status func() worker.Status) {
		if config.Collector.Endpoint == "" {
			return
		}
		config.Collector.WorkerStatus = status
		if err := collector.Run(ctx, config.Collector); err != nil {
			log.Print("collector exited: ", err)
		}
	})
}

// gateCommand starts the runner listener only on AC power and outside a pause
// or drain, so a login on battery never offers the Mac to GitHub before the
// agent has withdrawn its routing label.
func gateCommand(args []string) error {
	flags := flag.NewFlagSet("gate", flag.ContinueOnError)
	pause := flags.String("pause", "", "agent pause file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 || !filepath.IsAbs(flags.Arg(0)) || !filepath.IsAbs(*pause) {
		return fmt.Errorf("usage: orchard gate -pause FILE /absolute/runsvc.sh")
	}
	listener := flags.Arg(0)
	drained := filepath.Join(filepath.Dir(listener), ".drained")
	for {
		ac := worker.ACPower()
		until, err := worker.PauseFile(*pause).Until(time.Now())
		_, drainErr := os.Stat(drained)
		if ac != nil && *ac && err == nil && until.IsZero() && drainErr != nil {
			break
		}
		time.Sleep(3 * time.Second)
	}
	return syscall.Exec(listener, []string{listener}, os.Environ())
}
