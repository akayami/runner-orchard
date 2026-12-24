package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/akayami/runner-orchard/internal/fleet"
)

const dispatchStatus = `{"now":"2026-01-01T10:00:00Z","revision":1,"tiers":[{"name":"first","hosts":["a"]}],
"plan_hosts":[{"name":"a","kind":"agent","ready":true,"slots":[]}],"queued_jobs":[],"queued_total":0,"history":[],
"recent":[{"claim_sha256":"SECRET"}],"hosts":[{"token_sha256":"SECRET"}]}`

func getDispatch(t *testing.T, handler http.Handler, host, origin string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/dispatch", nil)
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestDispatchStatus(t *testing.T) {
	handler := func(url string) http.Handler {
		return Handler(fleet.New(), Config{AllowedHosts: []string{"localhost"}, DispatchURL: url})
	}
	if code, body := getDispatch(t, handler(""), "localhost", ""); code != 200 || strings.TrimSpace(body) != `{"configured":false}` {
		t.Fatal(code, body)
	}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/dispatch/v1/status" {
			t.Error(r.URL.Path)
		}
		calls++
		_, _ = w.Write([]byte(dispatchStatus))
	}))
	defer server.Close()
	h := handler(server.URL + "/")
	for range 3 {
		code, body := getDispatch(t, h, "localhost", "")
		if code != 200 || !strings.Contains(body, `"plan_hosts":[{"name":"a"`) || strings.Contains(body, "SECRET") || strings.Contains(body, "error") {
			t.Fatal(code, body)
		}
	}
	if calls != 1 {
		t.Fatal("not cached:", calls)
	}
	// The same checks as for the other routes.
	if code, _ := getDispatch(t, h, "evil.example", ""); code != 403 {
		t.Fatal(code)
	}
	if code, _ := getDispatch(t, h, "localhost", "http://evil.example"); code != 403 {
		t.Fatal(code)
	}
	for name, test := range map[string]struct {
		answer func(http.ResponseWriter)
		want   string
	}{
		"status":   {func(w http.ResponseWriter) { w.WriteHeader(503) }, "HTTP 503"},
		"redirect": {func(w http.ResponseWriter) { w.Header().Set("Location", "/x"); w.WriteHeader(302) }, "HTTP 302"},
		"not JSON": {func(w http.ResponseWriter) { _, _ = w.Write([]byte("<html>")) }, "invalid answer"},
		"too big": {func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(dispatchStatus + strings.Repeat(" ", dispatchLimit)))
		}, "invalid answer"},
		"old":  {func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"revision":1}`)) }, "need an update"},
		"slow": {func(http.ResponseWriter) { time.Sleep(dispatchTimeout + 200*time.Millisecond) }, "cannot be reached"},
	} {
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { test.answer(w) }))
		_, body := getDispatch(t, handler(bad.URL), "localhost", "")
		bad.Close()
		var reply dispatchReply
		if json.Unmarshal([]byte(body), &reply) != nil || !reply.Configured || reply.Data != nil || !strings.Contains(reply.Error, test.want) {
			t.Error(name, body)
		}
	}
	if _, body := getDispatch(t, handler("http://127.0.0.1:1"), "localhost", ""); !strings.Contains(body, "cannot be reached") {
		t.Fatal(body)
	}
}

func TestDispatchURL(t *testing.T) {
	for value, ok := range map[string]bool{"": true, "http://dispatch:8080": true, "https://d.example/base": true,
		"ftp://d": false, "d:8080": false, "http://u:p@d": false, "http://d?x=1": false, "http://d#x": false, "http://": false} {
		if (validDispatchURL(value) == nil) != ok {
			t.Error(value)
		}
	}
}
