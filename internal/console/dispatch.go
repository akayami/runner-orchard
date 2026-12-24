package console

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/akayami/runner-orchard/internal/dispatch"
)

const (
	dispatchCache   = 5 * time.Second
	dispatchTimeout = 4 * time.Second
	dispatchLimit   = 1 << 20
)

func validDispatchURL(value string) error {
	u, err := url.Parse(value)
	if value != "" && (err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "") {
		return fmt.Errorf("dispatch_url must be an http or https base URL")
	}
	return nil
}

type dispatchReply struct {
	Configured bool           `json:"configured"`
	Error      string         `json:"error,omitempty"`
	Data       *dispatch.View `json:"data,omitempty"`
}

// dispatchHandler passes on the parts of the dispatcher's status that the page
// shows. It asks at most once every few seconds, for all viewers together.
func dispatchHandler(base string) http.HandlerFunc {
	client := &http.Client{Timeout: dispatchTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var mu sync.Mutex
	var cached dispatchReply
	var until time.Time
	return func(w http.ResponseWriter, r *http.Request) {
		if base == "" {
			jsonResponse(w, dispatchReply{})
			return
		}
		mu.Lock()
		if time.Now().After(until) {
			// The answer is shared: one viewer who leaves must not cancel it.
			cached = fetchDispatch(context.WithoutCancel(r.Context()), client, base)
			until = time.Now().Add(dispatchCache)
		}
		reply := cached
		mu.Unlock()
		jsonResponse(w, reply)
	}
}

func fetchDispatch(ctx context.Context, client *http.Client, base string) dispatchReply {
	fail := func(text string) dispatchReply { return dispatchReply{Configured: true, Error: text} }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/api/dispatch/v1/status", nil)
	if err != nil {
		return fail("The dispatcher cannot be reached.")
	}
	res, err := client.Do(req)
	if err != nil {
		return fail("The dispatcher cannot be reached.")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fail(fmt.Sprintf("The dispatcher answered with HTTP %d.", res.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, dispatchLimit+1))
	var view dispatch.View
	// Unknown fields are dropped here, so only what View names reaches the page.
	if err != nil || len(body) > dispatchLimit || json.Unmarshal(body, &view) != nil {
		return fail("The dispatcher sent an invalid answer.")
	}
	if view.PlanHosts == nil || view.Tiers == nil {
		return fail("The dispatcher's answer has no plan. It may need an update.")
	}
	return dispatchReply{Configured: true, Data: &view}
}
