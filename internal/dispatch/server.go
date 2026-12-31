package dispatch

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Handler serves agents, Kubernetes pods, and a read-only status.
func (d *Dispatcher) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if d.store.Ping(ctx) != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("POST /api/dispatch/v1/poll", d.poll)
	mux.HandleFunc("POST /api/dispatch/v1/claim", d.claim)
	mux.HandleFunc("GET /api/dispatch/v1/status", d.status)
	mux.HandleFunc("GET /metrics", d.metrics)
	requests := make(chan struct{}, 64)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if !strings.HasSuffix(r.URL.Path, "z") && !d.allowed(r.Host) {
			http.Error(w, "host not allowed", http.StatusForbidden)
			return
		}
		select {
		case requests <- struct{}{}:
			defer func() { <-requests }()
		default:
			w.Header().Set("Retry-After", "5")
			http.Error(w, "server busy", http.StatusServiceUnavailable)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		mux.ServeHTTP(w, r)
	})
}

func (d *Dispatcher) allowed(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	for _, h := range d.config.AllowedHosts {
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var extra any
	if r.Header.Get("Content-Type") != "application/json" || dec.Decode(v) != nil || dec.Decode(&extra) != io.EOF {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

func bearer(r *http.Request) string {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func unavailable(w http.ResponseWriter, what string, err error) {
	log.Printf("%s: %v", what, err)
	w.Header().Set("Retry-After", "5")
	http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
}

// authorized finds the agent host with this name and token.
func authorized(p Plan, name, token string) *Host {
	for i, h := range p.Hosts {
		if h.Name == name && h.Kind == KindAgent && token != "" &&
			subtle.ConstantTimeCompare([]byte(h.TokenSHA256), []byte(Hash(token))) == 1 {
			return &p.Hosts[i]
		}
	}
	return nil
}

func (d *Dispatcher) poll(w http.ResponseWriter, r *http.Request) {
	var in PollRequest
	if !decode(w, r, &in) {
		return
	}
	ctx := r.Context()
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	if err != nil {
		unavailable(w, "agent poll", err)
		return
	}
	if authorized(plan, in.Host, bearer(r)) == nil {
		http.Error(w, "unknown host or token", http.StatusUnauthorized)
		return
	}
	if len(in.Slots) > 32 || len(in.Rejected) > 32 {
		http.Error(w, "too many slots", http.StatusBadRequest)
		return
	}
	var out PollResponse
	if out.Stop, err = d.store.Report(ctx, in); err != nil {
		if errors.Is(err, ErrOldRequest) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		unavailable(w, "agent poll", err)
		return
	}
	if in.Ready && slices.ContainsFunc(in.Slots, func(s SlotReport) bool { return s.State == "free" }) {
		if err := d.refill(ctx); err != nil {
			log.Printf("refill: %v", err)
		}
	}
	for end := time.Now().Add(LongPoll); in.Ready; {
		for time.Now().Before(end) && !d.stopping() { // the agent waits at most 60 s
			x, err := d.store.Claim(ctx, in.Host, in.Seq)
			if err != nil {
				if ctx.Err() == nil && len(out.Start) == 0 {
					unavailable(w, "agent poll", err)
					return
				}
				break
			}
			if x == nil {
				break
			}
			// Finish the registration even if the agent hangs up now: its next
			// request then releases the dispatch and the runner is removed.
			work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			start, err := d.order(work, *x)
			cancel()
			if err != nil {
				log.Printf("dispatch %d: %v", x.ID, err)
				continue
			}
			if start.Dispatch != 0 {
				out.Start = append(out.Start, start)
			}
		}
		if len(out.Start)+len(out.Stop) > 0 || !time.Now().Before(end) || d.stopping() {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-d.Stopping:
		case <-time.After(time.Second):
		}
	}
	reply(w, out)
}

func (d *Dispatcher) stopping() bool {
	select {
	case <-d.Stopping:
		return true
	default:
		return false
	}
}

// claim gives a Kubernetes pod its runner configuration, once.
func (d *Dispatcher) claim(w http.ResponseWriter, r *http.Request) {
	var in ClaimRequest
	if !decode(w, r, &in) {
		return
	}
	x, err := d.store.ClaimToken(r.Context(), in.Dispatch, Hash(bearer(r)))
	if err != nil {
		unavailable(w, "claim", err)
		return
	}
	if x == nil {
		http.Error(w, "nothing to claim", http.StatusForbidden)
		return
	}
	work, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
	defer cancel()
	start, err := d.order(work, *x)
	if err != nil || start.Dispatch == 0 {
		unavailable(w, fmt.Sprintf("dispatch %d", x.ID), err)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, start.JITConfig)
}

func (d *Dispatcher) status(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	plan, err := d.store.Plan(ctx, d.config.Plan.Name)
	hosts, err2 := d.store.Hosts(ctx)
	active, err3 := d.store.Active(ctx)
	recent, err4 := d.store.Recent(ctx, 50)
	view, err5 := d.store.View(ctx, plan)
	if err := errors.Join(err, err2, err3, err4, err5); err != nil {
		unavailable(w, "status", err)
		return
	}
	left := d.github.Remaining()
	d.mu.Lock()
	defer d.mu.Unlock()
	reply(w, struct {
		View
		Hosts    []HostStatus      `json:"hosts"`
		Active   []Dispatch        `json:"active"`
		Recent   []Dispatch        `json:"recent"`
		Queued   int               `json:"queued"`
		LastPoll time.Time         `json:"last_poll"`
		Errors   map[string]string `json:"poll_errors"`
		Left     int               `json:"github_requests_left"`
	}{view, hosts, active, recent, d.queued, d.lastPoll, d.pollErrs, left})
}

// label escapes the value of a label in the metrics.
var label = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func (d *Dispatcher) metrics(w http.ResponseWriter, r *http.Request) {
	hosts, err := d.store.Hosts(r.Context())
	counts, err2 := d.store.Counts(r.Context())
	if err := errors.Join(err, err2); err != nil {
		unavailable(w, "metrics", err)
		return
	}
	watch, err := d.store.watchState(r.Context())
	if err != nil {
		unavailable(w, "metrics", err)
		return
	}
	var hosted HostedState
	if h := d.config.Plan.hosted(); h != nil {
		now, err := d.store.Now(r.Context())
		if err == nil {
			hosted, err = d.store.hostedState(r.Context(), d.store.pool, h.Name, now)
		}
		if err != nil { // the other metrics matter more
			log.Printf("metrics: github usage: %v", err)
			hosted = HostedState{}
		} else if hosted.Read != nil && now.Sub(*hosted.Read) > usageFresh {
			hosted.Read = nil // an old report says nothing about today
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if watch != nil {
		ok := int64(0)
		if watch.OK != nil {
			ok = watch.OK.Unix()
		}
		fmt.Fprintf(w, "orchard_watch_last_ok_seconds %d\n", ok)
		// One series for each repository: its oldest job.
		oldest := map[string]Unserved{}
		for _, u := range watch.Unserved {
			if old, there := oldest[u.Repository]; !there || u.Since.Before(old.Since) {
				oldest[u.Repository] = u
			}
		}
		for _, u := range oldest {
			fmt.Fprintf(w, "orchard_unserved_job_since_seconds{repository=\"%s\",ci_job=\"%s\",url=\"%s\"} %d\n",
				label.Replace(u.Repository), label.Replace(u.Job), label.Replace(u.URL), u.Since.Unix())
		}
		// Always there while the watch is on: no series means a fault, 0 means no such job.
		if len(oldest) == 0 {
			fmt.Fprintln(w, "orchard_unserved_job_since_seconds 0")
		}
		// One series for each repository and workflow; list is newest first.
		first := map[string]Stray{}
		for _, s := range watch.Strays {
			if old, there := first[s.Repository+" "+s.Workflow]; !there || s.First.Before(old.First) {
				first[s.Repository+" "+s.Workflow] = s
			}
		}
		for _, s := range first {
			fmt.Fprintf(w, "orchard_stray_workflow_first_seconds{repository=\"%s\",workflow=\"%s\",ci_job=\"%s\",url=\"%s\"} %d\n",
				label.Replace(s.Repository), label.Replace(s.Workflow), label.Replace(s.Job), label.Replace(s.URL), s.First.Unix())
		}
	}
	if hosted.MonthLimitUSD > 0 && hosted.Read != nil {
		fmt.Fprintf(w, "orchard_github_month_usd %g\norchard_github_month_limit_usd %g\n", hosted.MonthUSD, hosted.MonthLimitUSD)
	}
	for _, h := range hosts {
		live := 0
		if h.Ready && time.Since(h.Seen) <= HostFresh {
			live = 1
		}
		fmt.Fprintf(w, "orchard_dispatch_host_ready{host=%q} %d\norchard_dispatch_host_seen_seconds{host=%q} %d\n", h.Host, live, h.Host, h.Seen.Unix())
	}
	for _, c := range counts {
		fmt.Fprintf(w, "orchard_dispatches{host=%q,state=%q} %d\n", c.Host, c.State, c.Count)
	}
	left := d.github.Remaining()
	d.mu.Lock()
	defer d.mu.Unlock()
	last := int64(0)
	if !d.lastPoll.IsZero() {
		last = d.lastPoll.Unix()
	}
	fmt.Fprintf(w, "orchard_dispatch_queued_jobs %d\norchard_dispatch_last_poll_seconds %d\norchard_dispatch_poll_errors %d\norchard_dispatch_github_requests_left %d\n",
		d.queued, last, len(d.pollErrs), left)
}
