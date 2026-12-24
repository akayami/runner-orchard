package fleet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLimitsStopAllRequests(t *testing.T) {
	for _, c := range []struct {
		name, header, body string
		code               int
		blocked            bool
	}{
		{"missing permission", "", `{"message":"Resource not accessible"}`, 403, false},
		{"secondary limit", "", `{"message":"You have exceeded a secondary rate limit"}`, 403, true},
		{"retry after", "Retry-After", "", 403, true},
		{"too many requests", "", "", 429, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			hits := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				if c.header != "" {
					w.Header().Set(c.header, "30")
				}
				http.Error(w, c.body, c.code)
			}))
			defer server.Close()
			g := NewGitHub(func() string { return "" })
			g.Base = server.URL
			_ = g.DeleteRunner(context.Background(), "example", 1)
			_, _ = g.Queue(context.Background(), "example/app")
			if (hits == 1) != c.blocked {
				t.Fatal("requests sent:", hits)
			}
		})
	}
}
