package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/akayami/runner-orchard/internal/dispatch"
	"github.com/akayami/runner-orchard/internal/fleet"
	"github.com/akayami/runner-orchard/internal/version"
)

// dispatchCommand runs one dispatcher pod. DATABASE_URL and GITHUB_TOKEN (or a
// GitHub App key file) are secrets and never part of the configuration.
func dispatchCommand(ctx context.Context, dec *json.Decoder) error {
	var c dispatch.Config
	if err := dec.Decode(&c); err != nil {
		return fmt.Errorf("invalid dispatcher configuration: %w", err)
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if ip := os.Getenv("ORCHARD_POD_IP"); net.ParseIP(ip) != nil {
		c.AllowedHosts = append(c.AllowedHosts, ip)
	}
	secret := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	token := func() string { return secret }
	if c.App != nil {
		key, err := os.ReadFile(c.App.KeyFile)
		if err != nil {
			return fmt.Errorf("cannot read the GitHub App key")
		}
		if token, err = fleet.AppToken("https://api.github.com", c.App.ID, c.App.InstallationID, key); err != nil {
			return err
		}
	} else if secret == "" {
		return fmt.Errorf("GITHUB_TOKEN or github_app is required")
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	store, err := dispatch.Open(ctx, url)
	if err != nil {
		return err
	}
	defer store.Close()
	saved, err := store.SavePlan(ctx, c.Plan)
	if err != nil {
		return fmt.Errorf("cannot store the plan: %w", err)
	}
	log.Printf("plan %s revision %d: stored=%t", c.Plan.Name, c.Plan.Revision, saved)
	var kube dispatch.Launcher
	if c.Kubernetes != nil {
		k, err := dispatch.InCluster(c.Kubernetes.Namespace, c.Kubernetes.Template, c.Kubernetes.ClaimURL)
		if err != nil {
			return err
		}
		kube = k
	}
	d := dispatch.New(c, store, fleet.NewGitHub(token), kube)
	d.Stopping = ctx.Done()
	go d.Run(ctx)
	server := &http.Server{Addr: c.Listen, Handler: d.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = server.Shutdown(stop)
	}()
	log.Printf("Runner Orchard %s dispatcher listening on %s", version.String(), c.Listen)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	<-stopped // open requests may hold a claim
	return nil
}
