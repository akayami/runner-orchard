package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func githubForTest(t *testing.T, handler http.Handler) *GitHub {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	g := NewGitHub(func() string { return "tok" })
	g.Base = srv.URL
	return g
}

// queueForTest also answers for the newest runs of any status.
func queueForTest(t *testing.T, newest string, handler http.HandlerFunc) *GitHub {
	return githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/runs") && !r.URL.Query().Has("status") {
			w.Write([]byte(newest))
			return
		}
		handler(w, r)
	}))
}

func runsBody(ids ...int64) string {
	var b strings.Builder
	b.WriteString(`{"workflow_runs":[`)
	for i, id := range ids {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":%d}`, id)
	}
	b.WriteString(`]}`)
	return b.String()
}

func jobsBody(jobs ...string) string {
	return `{"jobs":[` + strings.Join(jobs, ",") + `]}`
}

func queuedJob(id int64, labels ...string) string {
	l := ""
	for i, label := range labels {
		if i > 0 {
			l += ","
		}
		l += fmt.Sprintf("%q", label)
	}
	return fmt.Sprintf(`{"id":%d,"name":"job %d","status":"queued","labels":[%s]}`, id, id, l)
}

func busyJob(id, runner int64) string {
	return fmt.Sprintf(`{"id":%d,"status":"in_progress","runner_id":%d}`, id, runner)
}

func endedJob(id, runner int64) string {
	return fmt.Sprintf(`{"id":%d,"name":"job %d","status":"completed","conclusion":"success","runner_id":%d}`, id, id, runner)
}

func TestRunnerJob(t *testing.T) {
	g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo/app/actions/jobs/104":
			w.Write([]byte(`{"id":104,"run_id":11,"status":"completed"}`))
		case "/repos/octo/app/actions/runs/11":
			w.Write([]byte(`{"id":11,"display_title":"A change"}`))
		case "/repos/octo/app/actions/runs/11/jobs":
			if r.URL.Query().Get("filter") != "all" { // the runner may have served an earlier attempt
				t.Error("filter")
			}
			w.Write([]byte(jobsBody(endedJob(104, 8), endedJob(105, 9))))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	// Runner 9 was started for job 104 and got job 105.
	if j, found, err := g.RunnerJob(context.Background(), "octo/app", 104, 9); err != nil || !found || j.ID != 105 || j.Name != "job 105" || j.Title != "A change" || j.Repository != "octo/app" {
		t.Fatal(j, found, err)
	}
	for _, c := range [][2]int64{{104, 10}, {999, 9}} {
		if _, found, err := g.RunnerJob(context.Background(), "octo/app", c[0], c[1]); err != nil || found {
			t.Fatal(c, found, err)
		}
	}
}

func TestQueue(t *testing.T) {
	ctx := context.Background()

	t.Run("queued jobs and runner ids", func(t *testing.T) {
		g := queueForTest(t, runsBody(), (func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/actions/runs") && r.URL.Query().Get("status") == "in_progress":
				w.Write([]byte(runsBody(11)))
			case strings.Contains(r.URL.Path, "/actions/runs") && r.URL.Query().Get("status") == "queued":
				w.Write([]byte(runsBody(12)))
			case strings.HasSuffix(r.URL.Path, "/runs/11/jobs"):
				w.Write([]byte(jobsBody(queuedJob(101, "linux"), busyJob(102, 7), endedJob(104, 8), endedJob(105, 0))))
			case strings.HasSuffix(r.URL.Path, "/runs/12/jobs"):
				w.Write([]byte(jobsBody(queuedJob(103, "linux", "x64"))))
			default:
				t.Errorf("unexpected request %s", r.URL)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		q, err := g.Queue(ctx, "octo/app")
		if err != nil {
			t.Fatalf("Queue() = %v", err)
		}
		if !q.Complete || len(q.Jobs) != 2 || len(q.Busy) != 1 || q.Busy[0] != 7 {
			t.Fatalf("got %+v", q)
		}
		// A job that ended between two polls is still in its run, but its runner is not busy.
		if len(q.Running) != 2 || q.Running[1].RunnerID != 8 || q.Running[1].ID != 104 || q.Running[1].Conclusion != "success" || q.Running[0].Conclusion != "" {
			t.Fatalf("running %+v", q.Running)
		}
		if q.Running[0].RunnerID != 7 || q.Running[0].ID != 102 || q.Running[0].Repository != "octo/app" {
			t.Fatalf("running %+v", q.Running)
		}
		slices.SortFunc(q.Jobs, func(a, b QueuedJob) int { return cmp.Compare(a.ID, b.ID) })
		if q.Jobs[0].ID != 101 || q.Jobs[0].Name != "job 101" ||
			len(q.Jobs[0].Labels) != 1 || q.Jobs[0].Labels[0] != "linux" {
			t.Fatalf("jobs %+v", q.Jobs)
		}
		if q.Jobs[1].ID != 103 {
			t.Fatalf("jobs %+v", q.Jobs)
		}
	})

	t.Run("run listed in both statuses is walked once", func(t *testing.T) {
		calls := 0
		g := queueForTest(t, runsBody(), (func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.RawQuery, "status=") {
				w.Write([]byte(runsBody(21)))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/runs/21/jobs") {
				calls++
				w.Write([]byte(jobsBody(queuedJob(201, "linux"))))
				return
			}
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}))
		q, err := g.Queue(ctx, "octo/app")
		if err != nil {
			t.Fatalf("Queue() = %v", err)
		}
		if calls != 1 || len(q.Jobs) != 1 || q.Jobs[0].ID != 201 {
			t.Fatalf("calls %d, jobs %+v", calls, q.Jobs)
		}
	})

	t.Run("more than 4 pages is incomplete", func(t *testing.T) {
		g := queueForTest(t, runsBody(), (func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.RawQuery, "status=") {
				if page := r.URL.Query().Get("page"); page != "" && page <= "4" {
					runs := make([]string, 50)
					for i := range runs {
						runs[i] = fmt.Sprintf(`{"id":%d}`, i)
					}
					w.Write([]byte(`{"workflow_runs":[` + strings.Join(runs, ",") + `]}`))
					return
				}
			}
			w.Write([]byte(jobsBody()))
		}))
		q, err := g.Queue(ctx, "octo/app")
		if err != nil {
			t.Fatalf("Queue() = %v", err)
		}
		if q.Complete {
			t.Fatal("bound scan must not be Complete")
		}
	})

	t.Run("error", func(t *testing.T) {
		g := queueForTest(t, runsBody(), (func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("boom"))
		}))
		q, err := g.Queue(ctx, "octo/app")
		if err == nil {
			t.Fatalf("Queue() = %+v, want error", q)
		}
		if strings.Contains(err.Error(), "boom") {
			t.Fatal("error leaks the response body")
		}
	})

	t.Run("invalid repository", func(t *testing.T) {
		g := NewGitHub(func() string { return "" })
		if _, err := g.Queue(ctx, "octo/app?x=1"); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestJITConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("request body and answer", func(t *testing.T) {
		var in map[string]any
		var path string
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Errorf("bad body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"runner":{"id":55},"encoded_jit_config":"CONF"}`))
		}))
		id, config, err := g.JITConfig(ctx, "octo", 3, "runner-1", []string{"linux"})
		if err != nil || id != 55 || config != "CONF" {
			t.Fatalf("JITConfig() = %d, %q, %v", id, config, err)
		}
		if path != "/orgs/octo/actions/runners/generate-jitconfig" {
			t.Fatalf("path %s", path)
		}
		if in["name"] != "runner-1" || in["runner_group_id"] != float64(3) ||
			in["work_folder"] != "_work" {
			t.Fatalf("body %v", in)
		}
		labels, ok := in["labels"].([]any)
		if !ok || len(labels) != 1 || labels[0] != "linux" {
			t.Fatalf("labels %v", in["labels"])
		}
	})

	t.Run("missing configuration", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"runner":{"id":55}}`))
		}))
		if _, _, err := g.JITConfig(ctx, "octo", 3, "runner-1", nil); err == nil {
			t.Fatal("want error")
		}
	})

	t.Run("error text without the response body", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte("secret detail"))
		}))
		_, _, err := g.JITConfig(ctx, "octo", 3, "runner-1", nil)
		if err == nil {
			t.Fatal("want error")
		}
		if strings.Contains(err.Error(), "secret detail") {
			t.Fatal("error leaks the response body")
		}
	})
}

func TestFindRunner(t *testing.T) {
	g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") != "runner-1" {
			t.Errorf("name query %q", r.URL.Query().Get("name"))
		}
		w.Write([]byte(`{"runners":[{"id":1,"name":"runner-10"},{"id":2,"name":"runner-1"},{"id":3,"name":"xrunner-1"}]}`))
	}))
	id, err := g.FindRunner(context.Background(), "octo", "runner-1")
	if err != nil || id != 2 {
		t.Fatalf("FindRunner() = %d, %v", id, err)
	}
}

func TestRunnerExists(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		body    string
		exists  bool
		busy    bool
		wantErr bool
	}{
		{"idle", http.StatusOK, `{"busy":false}`, true, false, false},
		{"busy", http.StatusOK, `{"busy":true}`, true, true, false},
		{"gone", http.StatusNotFound, "", false, false, false},
		{"error", http.StatusInternalServerError, "boom", false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.code)
				w.Write([]byte(tt.body))
			}))
			exists, busy, err := g.RunnerExists(context.Background(), "octo", 9)
			if exists != tt.exists || busy != tt.busy || (err != nil) != tt.wantErr {
				t.Fatalf("RunnerExists() = %v, %v, %v", exists, busy, err)
			}
		})
	}
}

func TestDeleteRunner(t *testing.T) {
	tests := []struct {
		name     string
		code     int
		wantBusy bool
		wantErr  bool
	}{
		{"ok", http.StatusNoContent, false, false},
		{"gone", http.StatusNotFound, false, false},
		{"busy", http.StatusUnprocessableEntity, true, true},
		{"error", http.StatusInternalServerError, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete {
					t.Errorf("method %s", r.Method)
				}
				w.WriteHeader(tt.code)
			}))
			err := g.DeleteRunner(context.Background(), "octo", 9)
			if (err != nil) != tt.wantErr {
				t.Fatalf("DeleteRunner() = %v", err)
			}
			if errors.Is(err, ErrRunnerBusy) != tt.wantBusy {
				t.Fatalf("DeleteRunner() = %v, wantBusy %v", err, tt.wantBusy)
			}
		})
	}
}

func TestRemaining(t *testing.T) {
	g := NewGitHub(func() string { return "" })
	if got := g.Remaining(); got != -1 {
		t.Fatalf("initial Remaining() = %d", got)
	}
	g = githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "42")
		w.Write([]byte(`{}`))
	}))
	if err := g.get(context.Background(), "/x", &struct{}{}); err != nil {
		t.Fatalf("get() = %v", err)
	}
	if got := g.Remaining(); got != 42 {
		t.Fatalf("Remaining() = %d", got)
	}
}

func TestJob(t *testing.T) {
	g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo/app/actions/jobs/1":
			w.Write([]byte(`{"status":"completed","conclusion":"success","created_at":"2026-01-01T10:00:00Z","started_at":"2026-01-01T10:01:00Z","completed_at":"2026-01-01T10:03:00Z"}`))
		case "/repos/octo/app/actions/jobs/2":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	job, found, err := g.Job(t.Context(), "octo/app", 1)
	if err != nil || !found || job.Conclusion != "success" || job.Completed.Sub(job.Started) != 2*time.Minute {
		t.Fatal(job, found, err)
	}
	if _, found, err = g.Job(t.Context(), "octo/app", 2); err != nil || found {
		t.Fatal(found, err)
	}
	if _, _, err = g.Job(t.Context(), "octo/app", 3); err == nil {
		t.Fatal("no error")
	}
	if _, _, err = g.Job(t.Context(), "../x", 1); err == nil {
		t.Fatal("invalid repository accepted")
	}
}

func TestQueueFork(t *testing.T) {
	ctx := context.Background()

	t.Run("fork, own repo and null head repository", func(t *testing.T) {
		g := queueForTest(t, runsBody(), (func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/actions/runs") && r.URL.Query().Get("status") == "queued":
				w.Write([]byte(`{"workflow_runs":[{"id":11,"head_repository":{"full_name":"Octo/App"}},{"id":12,"head_repository":{"full_name":"octo/other"}},{"id":13}]}`))
			case strings.Contains(r.URL.Path, "/actions/runs") && r.URL.Query().Get("status") == "in_progress":
				w.Write([]byte(runsBody()))
			case strings.HasSuffix(r.URL.Path, "/runs/11/jobs"),
				strings.HasSuffix(r.URL.Path, "/runs/12/jobs"),
				strings.HasSuffix(r.URL.Path, "/runs/13/jobs"):
				w.Write([]byte(jobsBody(queuedJob(101, "linux"))))
			default:
				t.Errorf("unexpected request %s", r.URL)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		q, err := g.Queue(ctx, "octo/app")
		if err != nil {
			t.Fatalf("Queue() = %v", err)
		}
		if len(q.Jobs) != 3 {
			t.Fatalf("Jobs = %v", q.Jobs)
		}
		if q.Jobs[0].Fork || !q.Jobs[1].Fork || !q.Jobs[2].Fork {
			t.Fatalf("Fork = %v %v %v", q.Jobs[0].Fork, q.Jobs[1].Fork, q.Jobs[2].Fork)
		}
	})
}

func TestStartWorkflow(t *testing.T) {
	ctx := context.Background()

	t.Run("dispatch request body", func(t *testing.T) {
		var body map[string]any
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/repos/octo/app/actions/workflows/build.yaml/dispatches" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			json.NewDecoder(r.Body).Decode(&body)
		}))
		if err := g.StartWorkflow(ctx, "octo/app", "build.yaml", "main", map[string]string{"token": "secret"}); err != nil {
			t.Fatalf("StartWorkflow() = %v", err)
		}
		if body["ref"] != "main" || body["inputs"].(map[string]any)["token"] != "secret" {
			t.Fatalf("body = %v", body)
		}
	})

	t.Run("422 error without the inputs", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}))
		err := g.StartWorkflow(ctx, "octo/app", "build.yaml", "main", map[string]string{"token": "secret"})
		if err == nil {
			t.Fatal("no error")
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "token") {
			t.Fatalf("error leaks the inputs: %v", err)
		}
	})

	t.Run("invalid scope and workflow name", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request %s", r.URL)
		}))
		if err := g.StartWorkflow(ctx, "../x", "build.yaml", "main", nil); err == nil {
			t.Fatal("invalid repository accepted")
		}
		if err := g.StartWorkflow(ctx, "octo/app", "build.txt", "main", nil); err == nil {
			t.Fatal("invalid workflow accepted")
		}
	})
}

func TestActionsUsage(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	// Linux, macOS and Windows minutes, storage and another product left out.
	items := `{"usageItems":[` +
		`{"date":"2026-12-25T21:21:44Z","product":"actions","sku":"Actions Linux","unitType":"Minutes","quantity":28,"grossAmount":0.20,"netAmount":0.02,"repositoryName":"app"},` +
		`{"date":"2026-12-25","product":"Actions","sku":"Actions macOS","unitType":"minutes","quantity":1,"grossAmount":0.05,"repositoryName":"tool"},` +
		`{"date":"2026-12-24T08:00:00Z","product":"actions","sku":"Actions Windows","unitType":"Minutes","grossAmount":0.05,"repositoryName":"tool"},` +
		`{"date":"2026-12-25T09:00:00Z","product":"actions","sku":"Actions Storage","unitType":"GB-hrs","grossAmount":9.99},` +
		`{"date":"2026-12-25T09:00:00Z","product":"codespaces","unitType":"Minutes","grossAmount":7.77}]}`

	t.Run("sums across operating systems and days", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/organizations/octo/settings/billing/usage" || r.URL.Query().Get("year") != "2026" || r.URL.Query().Get("month") != "12" {
				t.Errorf("unexpected request %s", r.URL)
			}
			w.Write([]byte(items))
		}))
		usage, err := g.ActionsUsage(ctx, "octo", now)
		if err != nil {
			t.Fatalf("ActionsUsage() = %v", err)
		}
		if usage.Month < 0.29 || usage.Month >= 0.31 {
			t.Fatalf("Month = %v", usage.Month)
		}
		if usage.Day < 0.24 || usage.Day >= 0.26 {
			t.Fatalf("Day = %v", usage.Day)
		}
		if len(usage.Repositories) != 2 || usage.Repositories[0].Name != "app" || usage.Repositories[0].Minutes != 28 || usage.Billed != 0.02 {
			t.Fatalf("%+v", usage)
		}
		counted := usage.Counted(func(name string) bool { return name == "tool" })
		if counted.Month != 0.20 || counted.Day != 0.20 || counted.Billed != 0.02 ||
			!counted.Repositories[1].Public || counted.Repositories[0].Public {
			t.Fatalf("%+v", counted)
		}
	})

	t.Run("empty list is zero", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"usageItems":[]}`))
		}))
		usage, err := g.ActionsUsage(ctx, "octo", now)
		if err != nil || !reflect.DeepEqual(usage, Usage{}) {
			t.Fatal(usage, err)
		}
	})

	t.Run("missing usage items", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{}`))
		}))
		if _, err := g.ActionsUsage(ctx, "octo", now); err == nil {
			t.Fatal("no error")
		}
	})

	t.Run("unreadable date and negative amount", func(t *testing.T) {
		bad := `{"usageItems":[{"date":"yesterday","product":"actions","unitType":"Minutes","grossAmount":1}]}`
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(bad))
		}))
		if _, err := g.ActionsUsage(ctx, "octo", now); err == nil {
			t.Fatal("no error")
		}
		g = githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"usageItems":[{"date":"2026-12-25T00:00:00Z","product":"actions","unitType":"Minutes","grossAmount":-1}]}`))
		}))
		if _, err := g.ActionsUsage(ctx, "octo", now); err == nil {
			t.Fatal("no error")
		}
	})

	t.Run("HTTP 403", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		if _, err := g.ActionsUsage(ctx, "octo", now); err == nil {
			t.Fatal("no error")
		}
		if _, err := g.ActionsUsage(ctx, "../x", now); err == nil {
			t.Fatal("invalid organization accepted")
		}
	})
}

// GitHub's lists by status can lack a waiting run for minutes.
func TestQueueRunMissingInTheLists(t *testing.T) {
	newest := `{"workflow_runs":[
		{"id":14,"status":"completed","head_repository":{"full_name":"octo/app"}},
		{"id":13,"status":"queued","head_repository":{"full_name":"octo/other"}},
		{"id":12,"status":"queued","display_title":"Fix it","head_repository":{"full_name":"octo/app"}},
		{"id":11,"status":"in_progress","head_repository":{"full_name":"octo/app"}}]}`
	asked := map[string]int{}
	g := queueForTest(t, newest, func(w http.ResponseWriter, r *http.Request) {
		asked[r.URL.Path]++
		switch {
		case r.URL.Query().Get("status") == "in_progress":
			w.Write([]byte(`{"workflow_runs":[{"id":11,"display_title":"` + strings.Repeat("ż", 300) + `","head_repository":{"full_name":"octo/app"}}]}`))
		case r.URL.Query().Get("status") == "queued":
			w.Write([]byte(runsBody()))
		case strings.HasSuffix(r.URL.Path, "/runs/11/jobs"):
			w.Write([]byte(jobsBody(queuedJob(101, "linux"))))
		case strings.HasSuffix(r.URL.Path, "/runs/12/jobs"):
			w.Write([]byte(jobsBody(queuedJob(102, "linux"), busyJob(103, 7))))
		case strings.HasSuffix(r.URL.Path, "/runs/13/jobs"):
			w.Write([]byte(jobsBody(queuedJob(104, "linux"))))
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	q, err := g.Queue(context.Background(), "octo/app")
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]QueuedJob{}
	for _, j := range q.Jobs {
		got[j.ID] = j
	}
	if len(q.Jobs) != 3 || got[101].Unlisted || !got[102].Unlisted || got[102].Fork || !got[104].Fork {
		t.Fatalf("jobs %+v", q.Jobs)
	}
	if got[102].Title != "Fix it" || q.Running[0].Title != "Fix it" || got[101].Title != strings.Repeat("ż", 199)+"…" {
		t.Fatalf("titles %q %q", got[102].Title, got[101].Title)
	}
	if len(q.Busy) != 1 || q.Busy[0] != 7 {
		t.Fatalf("busy %v", q.Busy)
	}
	if n := asked["/repos/octo/app/actions/runs/11/jobs"]; n != 1 {
		t.Fatalf("jobs of a listed run read %d times", n)
	}
}

// A fault of the extra list must not hold up the jobs that are listed.
func TestQueueNewestRunsUnreadable(t *testing.T) {
	g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("status") == "queued":
			w.Write([]byte(runsBody(11)))
		case r.URL.Query().Get("status") == "in_progress":
			w.Write([]byte(runsBody()))
		case strings.HasSuffix(r.URL.Path, "/runs/11/jobs"):
			w.Write([]byte(jobsBody(queuedJob(101, "linux"))))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	q, err := g.Queue(context.Background(), "octo/app")
	if err != nil || len(q.Jobs) != 1 || q.Jobs[0].ID != 101 {
		t.Fatalf("Queue() = %+v, %v", q, err)
	}
	// Not complete: a reservation for a job found only there must not be cancelled.
	if q.Complete || q.Problem == nil {
		t.Fatalf("complete %v, problem %v", q.Complete, q.Problem)
	}
}
