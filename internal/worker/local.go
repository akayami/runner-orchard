package worker

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"sync"
	"time"
)

type LocalRequest struct {
	Command string   `json:"command"`
	Hours   *float64 `json:"hours,omitempty"`
}

type LocalResponse struct {
	Status Status `json:"status"`
	Error  string `json:"error,omitempty"`
}

type localControls struct {
	mu      sync.Mutex
	pause   PauseFile
	status  Status
	changed chan struct{}
	// unmanaged agents have no lifecycle binding, so nothing would enforce a pause.
	unmanaged bool
}

func (c *localControls) serve(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		request, err := readLocalRequest(conn)
		response := LocalResponse{Error: "invalid local request"}
		if err == nil {
			response = c.handle(request, time.Now())
		}
		_ = json.NewEncoder(conn).Encode(response)
		_ = conn.Close()
	}
}

func readLocalRequest(reader io.Reader) (LocalRequest, error) {
	var req LocalRequest
	line, err := bufio.NewReaderSize(reader, 1024).ReadSlice('\n')
	if err != nil {
		return req, err
	}
	return req, json.Unmarshal(line, &req)
}

func (c *localControls) handle(request LocalRequest, now time.Time) LocalResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	if request.Command != "pause" && request.Hours != nil {
		return LocalResponse{Error: "hours only apply to pause"}
	}
	if c.unmanaged && request.Command != "status" {
		return LocalResponse{Error: "pause and resume need a lifecycle binding for this runner in the console"}
	}
	switch request.Command {
	case "status":
	case "pause":
		var duration *time.Duration
		if request.Hours != nil {
			nanos := *request.Hours * float64(time.Hour)
			if nanos < 1 || nanos >= float64(math.MaxInt64) {
				return LocalResponse{Error: "pause duration is outside the supported range"}
			}
			d := time.Duration(nanos)
			duration = &d
		}
		until, err := c.pause.Pause(now, duration)
		if err != nil {
			return LocalResponse{Error: "cannot save the manual pause"}
		}
		c.status.PauseUntil = &until
		c.status.Eligible = false
		c.status.State = "pause-requested"
		c.wake()
	case "resume":
		if err := c.pause.Resume(); err != nil {
			return LocalResponse{Error: "cannot clear the manual pause"}
		}
		c.status.PauseUntil = nil
		c.status.Eligible = false
		c.status.State = "checking-eligibility"
		c.wake()
	default:
		return LocalResponse{Error: "unknown local control command"}
	}
	return LocalResponse{Status: c.status}
}

func (c *localControls) wake() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func (c *localControls) publish(status Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A new request made during a network call takes priority over a
	// snapshot from before that request. The next step will publish again.
	if len(c.changed) == 0 {
		c.status = status
	}
}

func newControls(pause PauseFile) *localControls {
	return &localControls{pause: pause, status: Status{State: "starting"}, changed: make(chan struct{}, 1)}
}

// exchange sends one request over an established local control connection.
func exchange(conn net.Conn, deadline time.Time, ok bool, request LocalRequest) (Status, error) {
	if ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return Status{}, err
	}
	var response LocalResponse
	if err := json.NewDecoder(io.LimitReader(conn, 2048)).Decode(&response); err != nil {
		return Status{}, err
	}
	if response.Error != "" {
		return Status{}, errors.New(response.Error)
	}
	return response.Status, nil
}
