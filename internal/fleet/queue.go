package fleet

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/akayami/runner-orchard/internal/version"
)

// QueuedJob is a job that waits for a runner.
type QueuedJob struct {
	ID     int64
	Name   string
	Labels []string
	Fork   bool
	Title  string // of the run: the commit message or the pull request
	URL    string
	Since  time.Time
	// Unlisted: GitHub's lists of queued and running runs lacked its run.
	Unlisted bool
}

// RunningJob is a job a runner has or had. GitHub may give a runner another
// matching job than the one it was started for.
type RunningJob struct {
	RunnerID, ID          int64
	Repository, Name, URL string
	Title                 string // of the run
	Created, Started      time.Time
	Conclusion            string // empty while it runs
	Completed             time.Time
}

// JobResult is a job as GitHub knows it at the moment.
type JobResult struct {
	RunID      int64     `json:"run_id"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Created    time.Time `json:"created_at"`
	Started    time.Time `json:"started_at"`
	Completed  time.Time `json:"completed_at"`
}

// Queue is one repository's waiting jobs and the runners at work. Running also
// has the finished jobs of runs that go on: a short job may begin and end between
// two polls. Complete is
// false when a bound cut the scan short: a job missing here may still wait.
type Queue struct {
	Jobs     []QueuedJob
	Busy     []int64
	Running  []RunningJob
	Complete bool
	Problem  error // the newest runs could not be read; the rest is good
}

const maxTitle = 200

// ErrRunnerBusy is returned when GitHub refuses to delete a runner with a job.
var ErrRunnerBusy = errors.New("runner is busy")

var workflowName = regexp.MustCompile(`^[a-zA-Z0-9_-]+\.ya?ml$`)

// Queue lists the queued jobs of a repository. Runs in progress count too: a
// job that needs another one is queued while its run is already in progress. Queued
// runs come first: a run that starts in between is then in the second list.
// GitHub's lists by status sometimes lack a waiting run for minutes. So the newest
// runs of any status are read too, and those that are not over are looked at.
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
				Runs []Run `json:"workflow_runs"`
			}
			if err := g.get(ctx, fmt.Sprintf("/repos/%s/actions/runs?status=%s&per_page=50&page=%d", repo, status, page), &runs); err != nil {
				return out, err
			}
			for _, run := range runs.Runs {
				if seen[run.ID] {
					continue
				}
				seen[run.ID] = true
				if err := g.jobs(ctx, repo, run, "latest", &out); err != nil {
					return out, err
				}
			}
			if len(runs.Runs) < 50 {
				break
			}
		}
	}
	if err := g.unlisted(ctx, repo, seen, &out); err != nil {
		out.Complete, out.Problem = false, err
	}
	return out, nil
}

// unlisted adds the jobs of the newest runs that are not over and not in seen.
func (g *GitHub) unlisted(ctx context.Context, repo string, seen map[int64]bool, out *Queue) error {
	newest, err := g.Runs(ctx, repo, "", 1)
	if err != nil {
		return err
	}
	for _, run := range newest {
		if seen[run.ID] || run.Status == "completed" {
			continue
		}
		before := len(out.Jobs)
		if err := g.jobs(ctx, repo, run, "latest", out); err != nil {
			return err
		}
		for i := range out.Jobs[before:] {
			out.Jobs[before+i].Unlisted = true
		}
	}
	return nil
}

func shortTitle(s string) string {
	if r := []rune(s); len(r) > maxTitle {
		return string(r[:maxTitle-1]) + "…"
	}
	return s
}

// jobs adds the jobs of one run; filter is "latest", or "all" with earlier attempts.
func (g *GitHub) jobs(ctx context.Context, repo string, run Run, filter string, out *Queue) error {
	fork := run.HeadRepo == nil || !strings.EqualFold(run.HeadRepo.FullName, repo)
	title := shortTitle(run.Title)
	for page := 1; page <= 10; page++ {
		var data struct {
			Jobs []struct {
				ID       int64    `json:"id"`
				Name     string   `json:"name"`
				Labels   []string `json:"labels"`
				RunnerID int64    `json:"runner_id"`
				URL      string   `json:"html_url"`
				JobResult
			} `json:"jobs"`
		}
		if err := g.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=%s&per_page=100&page=%d", repo, run.ID, filter, page), &data); err != nil {
			return err
		}
		for _, j := range data.Jobs {
			switch {
			case j.Status == "queued":
				out.Jobs = append(out.Jobs, QueuedJob{ID: j.ID, Name: j.Name, Labels: j.Labels, Fork: fork, Title: title, URL: j.URL, Since: j.Created})
			case (j.Status == "in_progress" || j.Status == "completed") && j.RunnerID > 0:
				if j.Status == "in_progress" {
					out.Busy = append(out.Busy, j.RunnerID)
					j.Conclusion, j.Completed = "", time.Time{}
				}
				out.Running = append(out.Running, RunningJob{RunnerID: j.RunnerID, ID: j.ID, Repository: repo, Name: j.Name, URL: j.URL, Title: title, Created: j.Created, Started: j.Started, Conclusion: j.Conclusion, Completed: j.Completed})
			}
		}
		if len(data.Jobs) < 100 {
			return nil
		}
	}
	out.Complete = false
	return nil
}

// StartWorkflow dispatches one workflow run. The inputs are credentials here:
// they only ever go into the request body, never into an error.
func (g *GitHub) StartWorkflow(ctx context.Context, repo, workflow, ref string, inputs map[string]string) error {
	if !ValidScope("repos/" + repo) {
		return fmt.Errorf("invalid repository")
	}
	if !workflowName.MatchString(workflow) {
		return fmt.Errorf("invalid workflow")
	}
	in := map[string]any{"ref": ref, "inputs": inputs}
	_, err := g.call(ctx, "POST", fmt.Sprintf("/repos/%s/actions/workflows/%s/dispatches", repo, workflow), in, nil)
	return err
}

// Usage is the Actions minutes of one month. The amounts are list prices, before
// the free minutes; Billed is what the minutes really cost.
type Usage struct {
	Month, Day, Billed float64
	Repositories       []RepositoryUsage // most used first
}

// RepositoryUsage is one repository's share. Name has no owner.
type RepositoryUsage struct {
	Name    string  `json:"name"`
	Minutes float64 `json:"minutes"`
	Month   float64 `json:"month_usd"`
	Day     float64 `json:"day_usd"`
	Public  bool    `json:"public,omitempty"` // uses no free minutes
	// Minutes of the last two days (UTC), for the watch.
	TodayMinutes     float64 `json:"-"`
	YesterdayMinutes float64 `json:"-"`
}

// Counted leaves out the public repositories: their minutes are free and do not
// come out of the organization's free minutes.
func (u Usage) Counted(public func(name string) bool) Usage {
	out := Usage{Billed: u.Billed}
	for _, r := range u.Repositories {
		if r.Public = public(r.Name); !r.Public {
			out.Month, out.Day = out.Month+r.Month, out.Day+r.Day
		}
		out.Repositories = append(out.Repositories, r)
	}
	return out
}

// ActionsUsage sums the Actions minutes of the month of now (UTC) through the
// billing usage endpoint. Day covers only the UTC day of now.
func (g *GitHub) ActionsUsage(ctx context.Context, org string, now time.Time) (Usage, error) {
	if !ValidScope("orgs/" + org) {
		return Usage{}, fmt.Errorf("invalid organization")
	}
	var out struct {
		Items *[]struct {
			Date        string  `json:"date"`
			Product     string  `json:"product"`
			UnitType    string  `json:"unitType"`
			Quantity    float64 `json:"quantity"`
			GrossAmount float64 `json:"grossAmount"`
			NetAmount   float64 `json:"netAmount"`
			Repository  string  `json:"repositoryName"`
		} `json:"usageItems"`
	}
	now = now.UTC()
	path := fmt.Sprintf("/organizations/%s/settings/billing/usage?year=%d&month=%d", org, now.Year(), int(now.Month()))
	if _, err := g.call(ctx, "GET", path, nil, &out); err != nil {
		return Usage{}, err
	}
	if out.Items == nil {
		return Usage{}, fmt.Errorf("GitHub returned no usage items")
	}
	var usage Usage
	repos := map[string]*RepositoryUsage{}
	for _, item := range *out.Items {
		if !strings.EqualFold(item.Product, "actions") || !strings.EqualFold(item.UnitType, "Minutes") {
			continue
		}
		if item.GrossAmount < 0 {
			return Usage{}, fmt.Errorf("GitHub returned a negative usage amount")
		}
		date, err := time.Parse(time.RFC3339, item.Date)
		if err != nil { // the documented form
			date, err = time.Parse(time.DateOnly, item.Date)
		}
		if err != nil {
			return Usage{}, fmt.Errorf("GitHub returned an unreadable usage date")
		}
		r := repos[item.Repository]
		if r == nil {
			r = &RepositoryUsage{Name: item.Repository}
			repos[item.Repository] = r
		}
		usage.Month += item.GrossAmount
		usage.Billed += item.NetAmount
		r.Month += item.GrossAmount
		r.Minutes += item.Quantity
		if date.UTC().Year() == now.Year() && date.UTC().YearDay() == now.YearDay() {
			usage.Day += item.GrossAmount
			r.Day += item.GrossAmount
			r.TodayMinutes += item.Quantity
		} else if now.Truncate(24*time.Hour).Sub(date.UTC().Truncate(24*time.Hour)) == 24*time.Hour {
			r.YesterdayMinutes += item.Quantity
		}
	}
	for _, r := range repos {
		usage.Repositories = append(usage.Repositories, *r)
	}
	slices.SortFunc(usage.Repositories, func(a, b RepositoryUsage) int {
		return cmp.Or(cmp.Compare(b.Month, a.Month), strings.Compare(a.Name, b.Name))
	})
	return usage, nil
}

// Job reads one job; found is false when GitHub no longer has it.
func (g *GitHub) Job(ctx context.Context, repo string, id int64) (job JobResult, found bool, err error) {
	if !ValidScope("repos/" + repo) {
		return job, false, fmt.Errorf("invalid repository")
	}
	code, err := g.call(ctx, "GET", fmt.Sprintf("/repos/%s/actions/jobs/%d", repo, id), nil, &job)
	if code == http.StatusNotFound {
		return job, false, nil
	}
	return job, err == nil, err
}

// RunnerJob finds the job a runner had, in the run of the job it was started for.
// It costs two requests or more.
func (g *GitHub) RunnerJob(ctx context.Context, repo string, job, runner int64) (RunningJob, bool, error) {
	started, found, err := g.Job(ctx, repo, job)
	if err != nil || !found || started.RunID <= 0 {
		return RunningJob{}, false, err
	}
	var q Queue
	if err := g.jobs(ctx, repo, Run{ID: started.RunID}, "all", &q); err != nil {
		return RunningJob{}, false, err
	}
	for _, j := range q.Running {
		if j.RunnerID == runner {
			// Only the title is missing when the run itself cannot be read.
			if run, found, err := g.OneRun(ctx, repo, started.RunID); err == nil && found {
				j.Title = shortTitle(run.Title)
			}
			return j, true, nil
		}
	}
	return RunningJob{}, false, nil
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

// DeleteRunner removes a runner. One that is already gone counts as removed.
func (g *GitHub) DeleteRunner(ctx context.Context, org string, id int64) error {
	code, err := g.call(ctx, "DELETE", fmt.Sprintf("/orgs/%s/actions/runners/%d", org, id), nil, nil)
	switch code {
	case http.StatusNotFound:
		return nil
	case http.StatusUnprocessableEntity:
		return ErrRunnerBusy
	}
	return err
}
