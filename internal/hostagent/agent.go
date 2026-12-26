// Package hostagent runs on a Linux Docker host: it long-polls the dispatcher
// and starts one single-use runner container per start order. It keeps no state
// of its own beyond what Docker reports. See docs/dispatch.md.
package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akayami/runner-orchard/internal/dispatch"
)

const (
	gateMaxAge   = 10 * time.Second
	maxResponse  = 1 << 20
	maxBackoff   = 30 * time.Second
	maxRetryWait = 10 * time.Minute
	workerName   = "Runner.Worker"
	statusMaxAge = 10 * time.Minute // an older previous status file is ignored
)

type Config struct {
	Server      string   `json:"server"`
	AllowHTTP   bool     `json:"allow_http,omitempty"`
	Host        string   `json:"host"`
	TokenFile   string   `json:"token_file"`
	GateFile    string   `json:"gate_file,omitempty"`
	StatusFile  string   `json:"status_file,omitempty"`
	ComposeFile []string `json:"compose_file"`
	EnvFile     string   `json:"env_file,omitempty"`
	Slots       []Slot   `json:"slots"`
}

type Slot struct {
	Name      string `json:"name"`
	Service   string `json:"service"`
	Container string `json:"container"`
}

// No leading '-': these become docker arguments.
var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func (c Config) validate() error {
	u, err := url.Parse(c.Server)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("server must be a base URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && c.AllowHTTP) {
		return errors.New("server must use https (or set allow_http)")
	}
	if !identifier.MatchString(c.Host) || c.TokenFile == "" || len(c.ComposeFile) == 0 || slices.Contains(c.ComposeFile, "") {
		return errors.New("host, token_file and compose_file are required")
	}
	if len(c.Slots) == 0 || len(c.Slots) > 32 {
		return errors.New("1–32 slots are required")
	}
	seen := map[string]bool{}
	for _, s := range c.Slots {
		if !identifier.MatchString(s.Name) || !identifier.MatchString(s.Service) || !identifier.MatchString(s.Container) {
			return errors.New("slot needs a valid name, service and container")
		}
		if seen["n"+s.Name] || seen["s"+s.Service] || seen["c"+s.Container] {
			return errors.New("slot names, services and containers must be unique")
		}
		seen["n"+s.Name], seen["s"+s.Service], seen["c"+s.Container] = true, true, true
	}
	if c.StatusFile != "" && !filepath.IsAbs(c.StatusFile) {
		return errors.New("status_file must be an absolute path")
	}
	return nil
}

type Agent struct {
	config       Config
	docker       Docker
	client       *http.Client
	now          func() time.Time
	tick         time.Duration // gate and slot checks; also the shortest gap between polls
	seq          int64
	rejected     []int64
	since        map[string]sinceOf // when each slot entered its state
	statusLogged bool               // the last status write error is already logged
}

// New checks the configuration and the token file.
func New(c Config) (*Agent, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	a := newAgent(c, &CLI{ComposeFiles: c.ComposeFile, EnvFile: c.EnvFile}, time.Now)
	if _, err := a.token(); err != nil {
		return nil, err
	}
	return a, nil
}

func newAgent(c Config, d Docker, now func() time.Time) *Agent {
	a := &Agent{config: c, docker: d, now: now, tick: time.Second, seq: now().UnixNano(),
		since: map[string]sinceOf{},
		client: &http.Client{Timeout: dispatch.LongPoll + 35*time.Second, // the server may add 20 s to register a runner

			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	a.readStatus()
	return a
}

func (a *Agent) token() (string, error) {
	data, err := os.ReadFile(a.config.TokenFile)
	token := strings.TrimSpace(string(data))
	if err != nil || token == "" || strings.ContainsAny(token, "\r\n") {
		return "", errors.New("cannot read token file")
	}
	return token, nil
}

// inspect returns the container status and the dispatch of its label.
func (a *Agent) inspect(ctx context.Context, container string) (string, int64, error) {
	status, label, err := a.docker.Inspect(ctx, container)
	if err != nil || label == "" {
		return status, 0, err
	}
	id, err := strconv.ParseInt(label, 10, 64)
	if err != nil || id < 0 {
		return status, 0, errors.New("invalid dispatch label")
	}
	return status, id, nil
}

func (a *Agent) working(ctx context.Context, container string) (bool, error) {
	commands, err := a.docker.Top(ctx, container)
	return slices.Contains(commands, workerName), err
}

func (a *Agent) slot(ctx context.Context, s Slot) dispatch.SlotReport {
	r := dispatch.SlotReport{Name: s.Name, State: "unknown"}
	status, id, err := a.inspect(ctx, s.Container)
	if err != nil {
		return r
	}
	switch status {
	case statusMissing, "created", "exited":
		r.State = "free"
	case "running":
		r.Dispatch = id
		working, err := a.working(ctx, s.Container)
		if err == nil {
			r.State, r.Working = "busy", working
		}
	}
	return r
}

func (a *Agent) observe(ctx context.Context) (bool, []dispatch.SlotReport) {
	slots := make([]dispatch.SlotReport, 0, len(a.config.Slots))
	for _, s := range a.config.Slots {
		slots = append(slots, a.slot(ctx, s))
	}
	return a.ready(), slots
}

func (a *Agent) request(ctx context.Context) dispatch.PollRequest {
	ready, slots := a.observe(ctx)
	a.seq++
	return dispatch.PollRequest{Host: a.config.Host, Seq: a.seq, Ready: ready, Slots: slots, Rejected: slices.Clone(a.rejected)}
}

type result struct {
	response   dispatch.PollResponse
	retryAfter time.Duration
	err        error
}

func (a *Agent) poll(ctx context.Context, p dispatch.PollRequest) (r result) {
	fail := func(err error) result { r.err = err; return r }
	body, err := json.Marshal(p)
	if err != nil {
		return fail(err)
	}
	token, err := a.token()
	if err != nil {
		return fail(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.config.Server, "/")+"/api/dispatch/v1/poll", bytes.NewReader(body))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return fail(err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNoContent:
		return r
	case http.StatusOK:
	default:
		r.retryAfter = retryAfter(res.Header.Get("Retry-After"), a.now())
		return fail(fmt.Errorf("server returned %d", res.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return fail(err)
	}
	// The body may hold JIT configurations: never quote it in an error.
	if len(data) > maxResponse || json.Unmarshal(data, &r.response) != nil {
		r.response = dispatch.PollResponse{}
		return fail(errors.New("invalid response"))
	}
	return r
}

func retryAfter(value string, now time.Time) time.Duration {
	var d time.Duration
	if seconds, err := strconv.Atoi(value); err == nil {
		d = time.Duration(min(seconds, int(maxRetryWait/time.Second))) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		d = at.Sub(now)
	}
	return max(0, min(d, maxRetryWait))
}

// backoff is the wait after the nth failure in a row: 1–30 s with jitter.
func backoff(n int) time.Duration {
	d := min(time.Second<<min(n-1, 5), maxBackoff)
	return max(time.Second, d/2+rand.N(d/2+1))
}

// Run polls until ctx ends. This goroutine owns all state; the poll goroutine
// only does the request. Running containers are never touched on exit.
func (a *Agent) Run(ctx context.Context) error {
	ticker := time.NewTicker(a.tick)
	defer ticker.Stop()
	results := make(chan result, 1)
	var cancel context.CancelFunc // set while a poll is open
	var sent dispatch.PollRequest
	var notBefore time.Time
	failures := 0
	finish := func(r result) {
		if r.err != nil {
			failures++
			wait := max(backoff(failures), r.retryAfter)
			log.Printf("poll failed: %v; next in %s", r.err, wait.Round(time.Second))
			notBefore = time.Now().Add(wait)
			return
		}
		failures = 0
		a.rejected = a.rejected[len(sent.Rejected):]
		a.apply(ctx, r.response)
	}
	for {
		var next <-chan time.Time
		if cancel == nil {
			next = time.After(max(0, time.Until(notBefore)))
		}
		select {
		case <-ctx.Done():
			if cancel != nil {
				cancel()
				<-results
			}
			return nil
		case <-next:
			sent = a.request(ctx)
			var pollCtx context.Context
			pollCtx, cancel = context.WithCancel(ctx)
			notBefore = time.Now().Add(a.tick)
			go func(p dispatch.PollRequest) { results <- a.poll(pollCtx, p) }(sent)
		case r := <-results:
			cancel()
			cancel = nil
			finish(r)
		case <-ticker.C:
			if cancel == nil && a.config.StatusFile == "" {
				continue
			}
			ready, slots := a.observe(ctx)
			a.updateStatus(slots)
			if cancel == nil {
				continue
			}
			if ready == sent.Ready && slices.Equal(slots, sent.Slots) {
				continue
			}
			cancel()
			cancel = nil
			// An answer that was already there still counts.
			if r := <-results; r.err == nil {
				finish(r)
			}
			notBefore = time.Time{}
		}
	}
}

func (a *Agent) apply(ctx context.Context, p dispatch.PollResponse) {
	for _, id := range p.Stop {
		a.stop(ctx, id)
	}
	for _, order := range p.Start {
		if err := a.start(ctx, order); err != nil {
			log.Printf("dispatch %d rejected: %v", order.Dispatch, err)
			a.rejected = append(a.rejected, order.Dispatch)
		}
	}
}

func (a *Agent) start(ctx context.Context, o dispatch.StartOrder) error {
	i := slices.IndexFunc(a.config.Slots, func(s Slot) bool { return s.Name == o.Slot })
	if i < 0 {
		return errors.New("unknown slot")
	}
	s := a.config.Slots[i]
	current := a.slot(ctx, s)
	if o.Dispatch > 0 && current.Dispatch == o.Dispatch {
		return nil // already running
	}
	switch {
	case current.State != "free":
		return fmt.Errorf("slot %s is %s", s.Name, current.State)
	case !a.ready():
		return errors.New("host gate is closed")
	case o.Dispatch <= 0 || !identifier.MatchString(o.RunnerName) || o.JITConfig == "" || strings.ContainsAny(o.JITConfig, "\r\n"):
		return errors.New("invalid start order")
	}
	env := []string{"ORCHARD_DISPATCH=" + strconv.FormatInt(o.Dispatch, 10), "ORCHARD_RUNNER_NAME=" + o.RunnerName}
	if err := a.docker.Create(ctx, s.Service, env); err != nil {
		return err
	}
	if err := a.docker.Start(ctx, s.Container, o.JITConfig); err != nil {
		return err
	}
	log.Printf("dispatch %d started in slot %s", o.Dispatch, s.Name)
	return nil
}

// stop ends the container of a dispatch only when it surely has no job.
func (a *Agent) stop(ctx context.Context, dispatchID int64) {
	if dispatchID <= 0 {
		return
	}
	for _, s := range a.config.Slots {
		status, id, err := a.inspect(ctx, s.Container)
		if err != nil {
			log.Printf("dispatch %d: slot %s left alone: %v", dispatchID, s.Name, err)
			continue
		}
		if status != "running" || id != dispatchID {
			continue
		}
		working, err := a.working(ctx, s.Container)
		switch {
		case err != nil:
			log.Printf("dispatch %d: slot %s left alone: %v", dispatchID, s.Name, err)
		case working:
			log.Printf("dispatch %d: slot %s left alone: a job is running", dispatchID, s.Name)
		default:
			if err := a.docker.Stop(ctx, s.Container); err != nil {
				log.Printf("dispatch %d: %v", dispatchID, err)
			}
		}
	}
}
