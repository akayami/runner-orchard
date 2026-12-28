package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akayami/runner-orchard/internal/version"
)

type GitHub struct {
	Base       string
	Token      func() string
	Client     *http.Client
	answers    answers    // of the queue and everything else
	runs       answers    // of the watch: large, and they must not push out the others
	limits     sync.Mutex // guards the two below
	RetryAfter time.Time
	remaining  int // requests left in this window, from the last answer
}

// answers keeps answers with their ETag: GitHub does not count a request whose
// answer has not changed.
type answers struct {
	mu    sync.Mutex // held during a request
	etags map[string]string
	data  map[string][]byte
	bytes int
	limit int // answersBytes when smaller
}

const answersBytes = 8 * 1024 * 1024

// Remaining is the request budget GitHub last reported; -1 before any answer.
func (g *GitHub) Remaining() int {
	g.limits.Lock()
	defer g.limits.Unlock()
	return g.remaining
}

func (g *GitHub) blocked() error {
	g.limits.Lock()
	defer g.limits.Unlock()
	if time.Now().Before(g.RetryAfter) {
		return fmt.Errorf("GitHub rate limit backoff until %s", g.RetryAfter.UTC().Format(time.RFC3339))
	}
	return nil
}

// noteLimits reads the request budget from an answer. A 403 without any sign of
// a limit is a missing permission and must not stop the other requests.
func (g *GitHub) noteLimits(resp *http.Response) {
	g.limits.Lock()
	defer g.limits.Unlock()
	if n, e := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); e == nil {
		g.remaining = n
	}
	if resp.StatusCode != 429 && resp.StatusCode != 403 {
		return
	}
	delay := 60 * time.Second
	limited := resp.StatusCode == 429
	if sec, e := strconv.Atoi(resp.Header.Get("Retry-After")); e == nil {
		delay, limited = time.Duration(sec)*time.Second, true
	}
	if reset, e := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); e == nil && resp.Header.Get("X-RateLimit-Remaining") == "0" {
		delay, limited = time.Until(time.Unix(reset, 0)), true
	}
	if !limited {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		limited = strings.Contains(strings.ToLower(string(text)), "rate limit")
	}
	if limited {
		g.RetryAfter = time.Now().Add(min(max(delay, time.Minute), time.Hour))
	}
}

func NewGitHub(token func() string) *GitHub {
	return &GitHub{Base: "https://api.github.com", Token: token, Client: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}, runs: answers{limit: 2 * answersBytes}, remaining: -1}
}
func (g *GitHub) get(ctx context.Context, path string, out any) error {
	_, err := g.cached(ctx, &g.answers, path, out)
	return err
}

func (g *GitHub) cached(ctx context.Context, c *answers, path string, out any) (code int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := g.blocked(); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", g.Base+path, nil)
	if err != nil {
		return 0, err
	}
	if token := g.Token(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", version.UserAgent())
	if etag := c.etags[path]; etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := g.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("GitHub request unavailable")
	}
	defer resp.Body.Close()
	g.noteLimits(resp)
	if resp.StatusCode == 304 {
		if data, ok := c.data[path]; ok {
			return resp.StatusCode, json.Unmarshal(data, out)
		}
		return resp.StatusCode, fmt.Errorf("GitHub cache unavailable")
	}
	if resp.StatusCode != 200 {
		return resp.StatusCode, fmt.Errorf("GitHub HTTP %d for %s", resp.StatusCode, strings.Split(path, "?")[0])
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024+1))
	if err != nil || len(data) > 4*1024*1024 {
		return resp.StatusCode, fmt.Errorf("GitHub response too large or unreadable")
	}
	if err = json.Unmarshal(data, out); err != nil {
		return resp.StatusCode, fmt.Errorf("invalid GitHub response")
	}
	if c.data == nil || len(c.data) >= 512 || c.bytes+len(data)-len(c.data[path]) > max(c.limit, answersBytes) {
		c.data, c.etags, c.bytes = map[string][]byte{}, map[string]string{}, 0
	}
	c.bytes += len(data) - len(c.data[path])
	c.data[path] = data
	c.etags[path] = resp.Header.Get("ETag")
	return resp.StatusCode, nil
}

// GroupsSnapshot builds one atomic runner-group snapshot for an organization:
// group names by id, plus runner membership (runner id -> group name) read
// from each group's runner list, because the runner list itself carries no
// group. Any error on any page or group returns no partial snapshot. It does
// not use the shared etag cache and never sets the shared rate-limit
// backoff, so a 403/429 here cannot delay runner, job or worker-control
// calls; it also skips the fetch while a shared backoff is active.
func (g *GitHub) GroupsSnapshot(ctx context.Context, org string) (GroupSnapshot, error) {
	if !ValidScope("orgs/" + org) {
		return GroupSnapshot{}, fmt.Errorf("invalid organization")
	}
	if g.blocked() != nil {
		return GroupSnapshot{}, fmt.Errorf("GitHub rate limit backoff active")
	}
	snapshot := GroupSnapshot{Names: map[int64]string{}, Members: map[int64]string{}}
	groups, err := g.groupsPage(ctx, org, 1)
	if err != nil {
		return GroupSnapshot{}, err
	}
	for _, group := range groups {
		snapshot.Names[group.ID] = group.Name
	}
	for page := 1; len(groups) == 100; page++ {
		if page >= 20 {
			return GroupSnapshot{}, fmt.Errorf("group pagination limit exceeded")
		}
		groups, err = g.groupsPage(ctx, org, page+1)
		if err != nil {
			return GroupSnapshot{}, err
		}
		for _, group := range groups {
			snapshot.Names[group.ID] = group.Name
		}
	}
	for id, name := range snapshot.Names {
		for page := 1; ; page++ {
			if page > 20 {
				return GroupSnapshot{}, fmt.Errorf("group runner pagination limit exceeded")
			}
			members, err := g.groupRunnersPage(ctx, org, id, page)
			if err != nil {
				return GroupSnapshot{}, err
			}
			for _, runner := range members {
				snapshot.Members[runner.ID] = name
			}
			if len(members) < 100 {
				break
			}
		}
	}
	return snapshot, nil
}

func (g *GitHub) groupsPage(ctx context.Context, org string, page int) ([]Group, error) {
	var result struct {
		Groups []Group `json:"runner_groups"`
	}
	if err := g.snapshotGet(ctx, fmt.Sprintf("/orgs/%s/actions/runner-groups?per_page=100&page=%d", org, page), &result); err != nil {
		return nil, err
	}
	return result.Groups, nil
}

func (g *GitHub) groupRunnersPage(ctx context.Context, org string, id int64, page int) ([]Runner, error) {
	var result struct {
		Runners []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"runners"`
	}
	if err := g.snapshotGet(ctx, fmt.Sprintf("/orgs/%s/actions/runner-groups/%d/runners?per_page=100&page=%d", org, id, page), &result); err != nil {
		return nil, err
	}
	out := make([]Runner, 0, len(result.Runners))
	for _, r := range result.Runners {
		out = append(out, Runner{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

// snapshotGet performs a GET without touching the shared etag cache or the
// shared rate-limit backoff, and without holding the mutex during the request.
func (g *GitHub) snapshotGet(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", g.Base+path, nil)
	if err != nil {
		return err
	}
	if token := g.Token(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := g.Client.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub request unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GitHub HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024+1))
	if err != nil || len(data) > 4*1024*1024 {
		return fmt.Errorf("GitHub response too large or unreadable")
	}
	if err = json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("invalid GitHub response")
	}
	return nil
}

func (g *GitHub) Runners(ctx context.Context, scope string) ([]Runner, error) {
	if !ValidScope(scope) {
		return nil, fmt.Errorf("invalid GitHub scope")
	}
	out := []Runner{}
	for page := 1; page <= 20; page++ {
		var data struct {
			Total   int `json:"total_count"`
			Runners []struct {
				ID     int64  `json:"id"`
				Name   string `json:"name"`
				OS     string `json:"os"`
				Status string `json:"status"`
				Busy   bool   `json:"busy"`
				Labels []struct {
					Name string `json:"name"`
					Type string `json:"type"`
				} `json:"labels"`
			} `json:"runners"`
		}
		if err := g.get(ctx, fmt.Sprintf("/%s/actions/runners?per_page=100&page=%d", scope, page), &data); err != nil {
			return nil, err
		}
		for _, r := range data.Runners {
			// GitHub fixes all labels of a single-use (JIT) runner, also our own;
			// on any other runner only its default labels are read-only.
			labels, singleUse, fixed := []string{}, false, true
			for _, l := range r.Labels {
				labels = append(labels, l.Name)
				fixed = fixed && l.Type == "read-only"
				singleUse = singleUse || !isDefaultLabel(l.Name)
			}
			out = append(out, Runner{Scope: scope, ID: r.ID, Name: r.Name, OS: r.OS, Status: r.Status, Busy: r.Busy, Labels: labels, SingleUse: singleUse && fixed})
		}
		if len(data.Runners) < 100 || len(out) >= data.Total {
			return out, nil
		}
	}
	return nil, fmt.Errorf("runner pagination limit exceeded")
}
func (g *GitHub) runningJobs(ctx context.Context, repo string, run int64, attempt int, branch string) ([]Job, error) {
	out := []Job{}
	for page := 1; page <= 10; page++ {
		var jobs struct {
			Total int `json:"total_count"`
			Jobs  []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				Status     string `json:"status"`
				RunnerID   int64  `json:"runner_id"`
				RunnerName string `json:"runner_name"`
				URL        string `json:"html_url"`
				Started    string `json:"started_at"`
			} `json:"jobs"`
		}
		path := fmt.Sprintf("/repos/%s/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", repo, run, attempt, page)
		if err := g.get(ctx, path, &jobs); err != nil {
			return nil, err
		}
		for _, j := range jobs.Jobs {
			if j.Status == "in_progress" {
				out = append(out, Job{ID: j.ID, RunID: run, Attempt: attempt, Repo: repo, Name: j.Name, Status: j.Status, RunnerID: j.RunnerID, RunnerName: j.RunnerName, Branch: branch, URL: j.URL, Started: j.Started})
			}
		}
		if jobs.Total <= page*100 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("job pagination limit exceeded")
}
func (g *GitHub) Jobs(ctx context.Context, repo string) ([]Job, error) {
	if !ValidScope("repos/" + repo) {
		return nil, fmt.Errorf("invalid repository")
	}
	out := []Job{}
	// Only running jobs count. A run can be listed as queued while one of its
	// jobs already runs, so both states are read. A long queue must not hide
	// the running jobs, so only the newest 50 queued runs are looked at.
	seen := map[int64]bool{}
	for _, status := range []string{"in_progress", "queued"} {
		var runs struct {
			Total int `json:"total_count"`
			Runs  []struct {
				ID         int64  `json:"id"`
				Attempt    int    `json:"run_attempt"`
				HeadBranch string `json:"head_branch"`
			} `json:"workflow_runs"`
		}
		if err := g.get(ctx, "/repos/"+repo+"/actions/runs?status="+status+"&per_page=50", &runs); err != nil {
			return nil, err
		}
		if status == "in_progress" && runs.Total > 50 {
			return nil, fmt.Errorf("active run scan exceeds configured bound (50)")
		}
		for _, run := range runs.Runs {
			if seen[run.ID] {
				continue // changed state between the two requests
			}
			seen[run.ID] = true
			jobs, err := g.runningJobs(ctx, repo, run.ID, run.Attempt, run.HeadBranch)
			if err != nil {
				return nil, err
			}
			if out = append(out, jobs...); len(out) > 2000 {
				return nil, fmt.Errorf("active job count exceeds bound (2000)")
			}
		}
	}
	return out, nil
}
func (g *GitHub) Poll(ctx context.Context, state *State, scopes, repos []string) {
	for _, scope := range scopes {
		if ctx.Err() != nil {
			return
		}
		r, err := g.Runners(ctx, scope)
		state.Update(scope, r, nil, err)
	}
	for _, repo := range repos {
		if ctx.Err() != nil {
			return
		}
		j, err := g.Jobs(ctx, repo)
		state.Update("jobs/"+repo, nil, j, err)
	}
}
