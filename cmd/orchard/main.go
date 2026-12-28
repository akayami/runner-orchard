package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/akayami/runner-orchard/internal/collector"
	"github.com/akayami/runner-orchard/internal/console"
	"github.com/akayami/runner-orchard/internal/fleet"
	"github.com/akayami/runner-orchard/internal/version"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
func run() error {
	if len(os.Args) < 2 {
		return fmt.Errorf("usage: orchard serve|collect|supervise|dispatch|agent -config FILE | orchard status|pause|resume|update|version")
	}
	switch os.Args[1] {
	case "version", "-version", "--version":
		fmt.Println(version.String())
		return nil
	case "release":
		return releaseCommand(os.Args[2:])
	case "update":
		return updateCommand(os.Args[2:])
	case "gate":
		return gateCommand(os.Args[2:])
	case "status", "pause", "resume":
		return workerCommand(os.Args[1], os.Args[2:])
	case "power-snapshot", "power-restore":
		return workerPowerCommand(os.Args[1], os.Args[2:])
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ContinueOnError)
	path := fs.String("config", "", "configuration JSON file")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return err
	}
	if *path == "" {
		return fmt.Errorf("-config is required")
	}
	f, err := os.Open(*path)
	if err != nil {
		return fmt.Errorf("cannot open configuration")
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if os.Args[1] == "supervise" {
		return supervise(dec)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if os.Args[1] == "collect" {
		var c collector.Config
		if err := dec.Decode(&c); err != nil {
			return fmt.Errorf("invalid collector configuration: %w", err)
		}
		return collector.Run(ctx, c)
	}
	if os.Args[1] == "dispatch" {
		return dispatchCommand(ctx, dec)
	}
	if os.Args[1] == "agent" {
		return agentCommand(ctx, dec)
	}
	if os.Args[1] != "serve" {
		return fmt.Errorf("unknown command")
	}
	var c console.Config
	if err := dec.Decode(&c); err != nil {
		return fmt.Errorf("invalid server configuration: %w", err)
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if ip := os.Getenv("ORCHARD_POD_IP"); net.ParseIP(ip) != nil {
		c.AllowedHosts = append(c.AllowedHosts, ip)
	}
	token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if c.TokenFile != "" {
		data, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return fmt.Errorf("cannot read GitHub token file")
		}
		token = strings.TrimSpace(string(data))
	}
	state := fleet.New()
	if (c.Provisioning.Enabled || len(c.WindowsWorkers)+len(c.MacWorkers) != 0) && token == "" {
		return fmt.Errorf("provisioning and worker control require a server-side GitHub credential")
	}
	github := fleet.NewGitHub(func() string { return token })
	lists := []*fleet.RepositoryList{}
	for _, scope := range c.Scopes {
		if org, ok := strings.CutPrefix(scope, "orgs/"); ok && c.PrivateRepositories {
			lists = append(lists, &fleet.RepositoryList{Org: org, Read: github.Repositories})
		}
	}
	go func() {
		for {
			repos := c.Repositories
			for _, list := range lists {
				state.Update("repositories/"+list.Org, nil, nil, list.Refresh(ctx))
				repos = list.With(repos)
			}
			state.KeepJobs(repos)
			github.Poll(ctx, state, c.Scopes, repos)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(c.PollSeconds) * time.Second):
			}
		}
	}()
	// Runner groups for declared inventories are fetched on their own slower
	// schedule, separate from runner/job polling, so group failures (for
	// example 403/429) never block or back off the main poll loop.
	if groupScopes := c.GroupScopes(); len(groupScopes) > 0 {
		go func() {
			fetch := func() {
				for org, scope := range groupScopes {
					if ctx.Err() != nil {
						return
					}
					// Bound the total time of one refresh; an overrun is
					// recorded as an error and retried on the next tick.
					fetchCtx, cancel := context.WithTimeout(ctx, fleet.GroupRefresh)
					names, err := github.GroupsSnapshot(fetchCtx, org)
					cancel()
					state.UpdateGroups(scope, names, err)
				}
			}
			ticker := time.NewTicker(fleet.GroupRefresh)
			defer ticker.Stop()
			fetch()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					fetch()
				}
			}
		}()
	}
	server := &http.Server{Addr: c.Listen, Handler: console.Handler(state, c, github), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	go func() {
		<-ctx.Done()
		shutdown, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("Runner Orchard %s listening on %s; web /, read-only MCP /mcp; history is in memory", version.String(), c.Listen)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}
