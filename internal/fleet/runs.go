package fleet

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// Run is one workflow run.
type Run struct {
	ID         int64     `json:"id"`
	Attempt    int       `json:"run_attempt"`
	Path       string    `json:"path"`
	Event      string    `json:"event"`
	Title      string    `json:"display_title"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	URL        string    `json:"html_url"`
	Created    time.Time `json:"run_started_at"` // of this attempt
	Branch     string    `json:"head_branch"`
	HeadRepo   *struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
}

// Workflow is the file name of the run's workflow. For GitHub's own ones, such as
// Dependabot's, it is the whole path: "dynamic/...".
func (r Run) Workflow() string {
	file, _, _ := strings.Cut(r.Path, "@")
	if strings.HasPrefix(file, "dynamic/") {
		return file
	}
	return path.Base(file)
}

// RunJob is one job of a run.
type RunJob struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Labels    []string  `json:"labels"` // empty for a skipped job
	Group     string    `json:"runner_group_name"`
	RunnerID  int64     `json:"runner_id"`
	URL       string    `json:"html_url"`
	Status    string    `json:"status"`
	Attempt   int       `json:"run_attempt"`
	Created   time.Time `json:"created_at"`
	Started   time.Time `json:"started_at"`
	Completed time.Time `json:"completed_at"`
}

var hostedLabel = regexp.MustCompile(`(?i)^(ubuntu|macos|windows)-`)

// OnGitHub says whether the job has, or asks for, one of GitHub's own machines.
func (j RunJob) OnGitHub() bool {
	if j.RunnerID > 0 {
		return strings.EqualFold(j.Group, "GitHub Actions")
	}
	hosted := false
	for _, l := range j.Labels {
		if strings.EqualFold(l, "self-hosted") {
			return false
		}
		hosted = hosted || hostedLabel.MatchString(l)
	}
	return hosted
}

// Minutes is what GitHub counts for the job: every started minute.
func (j RunJob) Minutes() float64 {
	if j.RunnerID == 0 || j.Completed.Before(j.Started) {
		return 0
	}
	return math.Max(1, math.Ceil(j.Completed.Sub(j.Started).Minutes()))
}

// Runs returns the repository's newest runs, newest first, 20 on each page. An
// empty status means all.
func (g *GitHub) Runs(ctx context.Context, repo, status string, page int) ([]Run, error) {
	if !ValidScope("repos/" + repo) {
		return nil, fmt.Errorf("invalid repository")
	}
	var out struct {
		Runs *[]Run `json:"workflow_runs"`
	}
	path := fmt.Sprintf("/repos/%s/actions/runs?exclude_pull_requests=true&status=%s&per_page=20&page=%d", repo, status, page)
	if status == "" {
		path = strings.Replace(path, "&status=", "", 1)
	}
	var err error
	if page == 1 {
		_, err = g.cached(ctx, &g.runs, path, &out)
	} else {
		_, err = g.call(ctx, "GET", path, nil, &out)
	}
	if err != nil {
		return nil, err
	}
	if out.Runs == nil {
		return nil, fmt.Errorf("GitHub returned no list of runs")
	}
	return *out.Runs, nil
}

// OneRun returns a run; found is false when GitHub no longer has it.
func (g *GitHub) OneRun(ctx context.Context, repo string, id int64) (run Run, found bool, err error) {
	if !ValidScope("repos/" + repo) {
		return run, false, fmt.Errorf("invalid repository")
	}
	code, err := g.cached(ctx, &g.runs, fmt.Sprintf("/repos/%s/actions/runs/%d?exclude_pull_requests=true", repo, id), &run)
	if code == http.StatusNotFound {
		return run, false, nil
	}
	return run, err == nil, err
}

// RunJobs returns the jobs of all attempts of a run.
func (g *GitHub) RunJobs(ctx context.Context, repo string, run int64) ([]RunJob, error) {
	if !ValidScope("repos/" + repo) {
		return nil, fmt.Errorf("invalid repository")
	}
	var all []RunJob
	for page := 1; page <= 10; page++ {
		var out struct {
			Jobs *[]RunJob `json:"jobs"`
		}
		if _, err := g.cached(ctx, &g.runs, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=all&per_page=100&page=%d", repo, run, page), &out); err != nil {
			return nil, err
		}
		if out.Jobs == nil {
			return nil, fmt.Errorf("GitHub returned no list of jobs")
		}
		all = append(all, *out.Jobs...)
		if len(*out.Jobs) < 100 {
			break
		}
	}
	return all, nil
}

// WorkflowState returns "active", "deleted", "disabled_manually" and so on.
func (g *GitHub) WorkflowState(ctx context.Context, repo, file string) (string, error) {
	if !ValidScope("repos/"+repo) || strings.ContainsAny(file, "/?#%") {
		return "", fmt.Errorf("invalid workflow")
	}
	var out struct {
		State string `json:"state"`
	}
	code, err := g.cached(ctx, &g.runs, fmt.Sprintf("/repos/%s/actions/workflows/%s", repo, url.PathEscape(file)), &out)
	if code == http.StatusNotFound {
		return "deleted", nil
	}
	return out.State, err
}
