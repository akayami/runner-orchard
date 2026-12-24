package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestQueue(t *testing.T) {
	ctx := context.Background()

	t.Run("queued jobs and runner ids", func(t *testing.T) {
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/actions/runs") && r.URL.Query().Get("status") == "in_progress":
				w.Write([]byte(runsBody(11)))
			case strings.Contains(r.URL.Path, "/actions/runs") && r.URL.Query().Get("status") == "queued":
				w.Write([]byte(runsBody(12)))
			case strings.HasSuffix(r.URL.Path, "/runs/11/jobs"):
				w.Write([]byte(jobsBody(queuedJob(101, "linux"), busyJob(102, 7))))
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
		if len(q.Running) != 1 || q.Running[0].RunnerID != 7 || q.Running[0].ID != 102 || q.Running[0].Repository != "octo/app" {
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
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
