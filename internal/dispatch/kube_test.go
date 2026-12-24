package dispatch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testTemplate = `{
  "metadata": {"labels": {"custom": "keep"}},
  "spec": {
    "nodeSelector": {"disk": "ssd"},
    "containers": [
      {"name": "side", "image": "side:1",
       "env": [{"name": "ORCHARD_DISPATCH", "value": "old"}]},
      {"name": "runner", "image": "runner:1",
       "env": [{"name": "ORCHARD_CLAIM_TOKEN", "value": "old"},
               {"name": "KEEP", "valueFrom": {"fieldRef": {"fieldPath": "metadata.name"}}}]}
    ]
  }
}`

func kubeForTest(t *testing.T, handler http.Handler) *Kube {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Kube{
		Base:      srv.URL,
		Namespace: "orchard",
		Token:     func() (string, error) { return "tok", nil },
		Template:  json.RawMessage(testTemplate),
		ClaimURL:  "https://claim.example/internal",
	}
}

func TestKubeStart(t *testing.T) {
	var got *http.Request
	var body map[string]any
	k := kubeForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("bad request body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	err := k.Start(context.Background(), 42, "runner-42", "claim-secret")
	if err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if got.Method != http.MethodPost || got.URL.Path != "/apis/batch/v1/namespaces/orchard/jobs" {
		t.Fatalf("request %s %s", got.Method, got.URL)
	}
	if auth := got.Header.Get("Authorization"); auth != "Bearer tok" {
		t.Fatalf("Authorization = %q", auth)
	}
	meta := body["metadata"].(map[string]any)
	if meta["name"] != "runner-42" {
		t.Fatalf("job name %v", meta["name"])
	}
	labels := meta["labels"].(map[string]any)
	if labels[managedByLabel] != "runner-orchard" || labels[dispatchLabel] != "42" {
		t.Fatalf("job labels %v", labels)
	}
	spec := body["spec"].(map[string]any)
	if spec["backoffLimit"] != float64(0) ||
		spec["ttlSecondsAfterFinished"] != float64(300) ||
		spec["activeDeadlineSeconds"] != float64(21600) {
		t.Fatalf("job spec %v", spec)
	}
	tpl := spec["template"].(map[string]any)
	if tpl["metadata"].(map[string]any)["labels"].(map[string]any)[dispatchLabel] != "42" {
		t.Fatal("missing pod labels")
	}
	if tpl["spec"].(map[string]any)["nodeSelector"] == nil {
		t.Fatal("template lost unknown fields")
	}
	containers := tpl["spec"].(map[string]any)["containers"].([]any)
	runner := containers[1].(map[string]any)
	if runner["env"].([]any)[0].(map[string]any)["name"] != "KEEP" {
		t.Fatal("runner env lost KEEP")
	}
	env := map[string]string{}
	for _, e := range runner["env"].([]any) {
		em := e.(map[string]any)
		if v, ok := em["value"].(string); ok {
			env[em["name"].(string)] = v
		}
	}
	if env["ORCHARD_CLAIM_URL"] != k.ClaimURL || env["ORCHARD_CLAIM_TOKEN"] != "claim-secret" ||
		env["ORCHARD_DISPATCH"] != "42" {
		t.Fatalf("runner env %v", env)
	}
	if strings.Contains(runner["env"].([]any)[0].(map[string]any)["name"].(string), "ORCHARD") &&
		runner["env"].([]any)[0].(map[string]any)["name"] != "KEEP" {
		t.Fatal("old env not replaced")
	}
	side := containers[0].(map[string]any)
	if side["env"].([]any)[0].(map[string]any)["value"] != "old" {
		t.Fatal("other containers must keep their env")
	}
}

func TestKubeStartConflictAndErrors(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		wantErr bool
	}{
		{"conflict is success", http.StatusConflict, false},
		{"server error", http.StatusInternalServerError, true},
		{"redirect not followed", http.StatusFound, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := kubeForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.code)
				w.Write([]byte(`{"message":"internal boom detail"}`))
			}))
			err := k.Start(context.Background(), 1, "runner-1", "claim-secret")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Start() = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "boom") {
				t.Fatal("error leaks the response body")
			}
		})
	}
}

func TestKubeList(t *testing.T) {
	items := `{"metadata":{"resourceVersion":"1"},"items":[
      {"metadata":{"name":"runner-7","labels":{"orchard/dispatch":"7"}},
       "status":{"conditions":[{"type":"Complete","status":"True"}]}},
      {"metadata":{"name":"runner-8","labels":{"orchard/dispatch":"8"}},
       "status":{"conditions":[{"type":"Failed","status":"False"}]}},
      {"metadata":{"name":"unlabeled"}}]}`
	var sel string
	k := kubeForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sel = r.URL.Query().Get("labelSelector")
		w.Write([]byte(items))
	}))
	got, err := k.List(context.Background())
	if err != nil {
		t.Fatalf("List() = %v", err)
	}
	if sel != managedByLabel+"=runner-orchard" {
		t.Fatalf("labelSelector %q", sel)
	}
	if len(got) != 2 || got[7].Name != "runner-7" || !got[7].Finished ||
		got[8].Finished || got[8].Name != "runner-8" {
		t.Fatalf("got %+v", got)
	}
}

func TestKubeListErrors(t *testing.T) {
	tests := []struct {
		name string
		code int
		body string
	}{
		{"server error", http.StatusInternalServerError, "boom"},
		{"truncated", http.StatusOK,
			`{"metadata":{"remainingItemCount":3},"items":[{"metadata":{"name":"x","labels":{"orchard/dispatch":"1"}}}]}`},
		{"bad json", http.StatusOK, `{"items":[`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := kubeForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.code)
				w.Write([]byte(tt.body))
			}))
			got, err := k.List(context.Background())
			if err == nil {
				t.Fatalf("List() = %+v, want error", got)
			}
			if strings.Contains(err.Error(), "boom") {
				t.Fatal("error leaks the response body")
			}
			if got != nil {
				t.Fatal("failed list must not return a result")
			}
		})
	}
}

func TestKubeDelete(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		wantErr bool
	}{
		{"ok", http.StatusOK, false},
		{"gone", http.StatusNotFound, false},
		{"server error", http.StatusInternalServerError, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var query string
			k := kubeForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query = r.URL.RawQuery
				w.WriteHeader(tt.code)
			}))
			err := k.Delete(context.Background(), "runner-1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Delete() = %v", err)
			}
			if query != "propagationPolicy=Background" {
				t.Fatalf("query %q", query)
			}
		})
	}
}

func TestValidateTemplate(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{"valid", testTemplate, false},
		{"no runner container", `{"spec":{"containers":[{"name":"side"}]}}`, true},
		{"no containers", `{"spec":{}}`, true},
		{"not an object", `[]`, true},
		{"not json", `{`, true},
		{"null", `null`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTemplate(json.RawMessage(tt.raw))
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateTemplate() = %v", err)
			}
		})
	}
}

func TestInClusterNotInCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	if _, err := InCluster("ns", json.RawMessage(testTemplate), "u"); err == nil {
		t.Fatal("want error outside a cluster")
	}
}
