package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/akayami/runner-orchard/internal/version"
)

// QueuedJob is a job that waits for a runner.
type QueuedJob struct {
	ID     int64
	Name   string
	Labels []string
}

// Queue is one repository's waiting jobs and the runners at work. Complete is
// false when a bound cut the scan short: a job missing here may still wait.
type Queue struct {
	Jobs     []QueuedJob
	Busy     []int64
	Complete bool
}

// ErrRunnerBusy is returned when GitHub refuses to delete a runner with a job.
var ErrRunnerBusy = errors.New("runner is busy")

// ErrRunnerMissing is returned when a runner to delete is not registered. GitHub
// removes a single-use runner itself, but only after it ran a job.
var ErrRunnerMissing = errors.New("runner is not registered")

// Queue lists the queued jobs of a repository. Runs in progress count too: a
// job that needs another one is queued while its run is already in progress. Queued
// runs come first: a run that starts in between is then in the second list.
func (g *GitHub) Queue(ctx context.Context, repo string) (Queue, error) {
	out := Queue{Complete: true}
	if !ValidScope("repos/" + repo) {
		return out, fmt.Errorf("invalid repository")
	}
	seen := map[int64]bool{}
	for _, status := range []string{"queued", "in_progress"} {
		for page := 1; ; page++ {
			if page > 4 {
				out.Complete = false
				break
			}
			var runs struct {
				Runs []struct {
					ID int64 `json:"id"`
				} `json:"workflow_runs"`
			}
			if err := g.get(ctx, fmt.Sprintf("/repos/%s/actions/runs?status=%s&per_page=50&page=%d", repo, status, page), &runs); err != nil {
				return out, err
			}
			for _, run := range runs.Runs {
				if seen[run.ID] {
					continue
				}
				seen[run.ID] = true
				if err := g.queuedJobs(ctx, repo, run.ID, &out); err != nil {
					return out, err
				}
			}
			if len(runs.Runs) < 50 {
				break
			}
		}
	}
	return out, nil
}

func (g *GitHub) queuedJobs(ctx context.Context, repo string, run int64, out *Queue) error {
	for page := 1; page <= 10; page++ {
		var data struct {
			Jobs []struct {
				ID       int64    `json:"id"`
				Name     string   `json:"name"`
				Status   string   `json:"status"`
				Labels   []string `json:"labels"`
				RunnerID int64    `json:"runner_id"`
			} `json:"jobs"`
		}
		if err := g.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100&page=%d", repo, run, page), &data); err != nil {
			return err
		}
		for _, j := range data.Jobs {
			switch {
			case j.Status == "queued":
				out.Jobs = append(out.Jobs, QueuedJob{ID: j.ID, Name: j.Name, Labels: j.Labels})
			case j.Status == "in_progress" && j.RunnerID > 0:
				out.Busy = append(out.Busy, j.RunnerID)
			}
		}
		if len(data.Jobs) < 100 {
			return nil
		}
	}
	out.Complete = false
	return nil
}

// call sends one uncached request. It does not wait for a running poll.
func (g *GitHub) call(ctx context.Context, method, path string, in, out any) (int, error) {
	if err := g.blocked(); err != nil {
		return 0, err
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.Base+path, body)
	if err != nil {
		return 0, err
	}
	if token := g.Token(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", version.UserAgent())
	resp, err := g.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("GitHub request unavailable")
	}
	defer resp.Body.Close()
	g.noteLimits(resp)
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("GitHub HTTP %d for %s", resp.StatusCode, strings.Split(path, "?")[0])
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("invalid GitHub response")
	}
	return resp.StatusCode, nil
}

// JITConfig registers a single-use runner and returns its id and its
// configuration. The configuration is a credential.
func (g *GitHub) JITConfig(ctx context.Context, org string, group int64, name string, labels []string) (int64, string, error) {
	if !ValidScope("orgs/" + org) {
		return 0, "", fmt.Errorf("invalid organization")
	}
	var out struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		Config string `json:"encoded_jit_config"`
	}
	in := map[string]any{"name": name, "runner_group_id": group, "labels": labels, "work_folder": "_work"}
	if _, err := g.call(ctx, "POST", "/orgs/"+org+"/actions/runners/generate-jitconfig", in, &out); err != nil {
		return 0, "", err
	}
	if out.Runner.ID <= 0 || out.Config == "" {
		return out.Runner.ID, "", fmt.Errorf("GitHub returned no runner configuration")
	}
	return out.Runner.ID, out.Config, nil
}

// FindRunner returns the id of the runner with this exact name, 0 when none.
func (g *GitHub) FindRunner(ctx context.Context, org, name string) (int64, error) {
	var out struct {
		Runners []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"runners"`
	}
	if _, err := g.call(ctx, "GET", "/orgs/"+org+"/actions/runners?per_page=100&name="+url.QueryEscape(name), nil, &out); err != nil {
		return 0, err
	}
	for _, r := range out.Runners {
		if r.Name == name {
			return r.ID, nil
		}
	}
	return 0, nil
}

// RunnerExists reports whether the runner is registered and whether it is busy.
func (g *GitHub) RunnerExists(ctx context.Context, org string, id int64) (exists, busy bool, err error) {
	var out struct {
		Busy bool `json:"busy"`
	}
	code, err := g.call(ctx, "GET", fmt.Sprintf("/orgs/%s/actions/runners/%d", org, id), nil, &out)
	if code == http.StatusNotFound {
		return false, false, nil
	}
	return err == nil, out.Busy, err
}

// DeleteRunner removes a runner, or says that it is busy or missing.
func (g *GitHub) DeleteRunner(ctx context.Context, org string, id int64) error {
	code, err := g.call(ctx, "DELETE", fmt.Sprintf("/orgs/%s/actions/runners/%d", org, id), nil, nil)
	switch code {
	case http.StatusNotFound:
		return ErrRunnerMissing
	case http.StatusUnprocessableEntity:
		return ErrRunnerBusy
	}
	return err
}
