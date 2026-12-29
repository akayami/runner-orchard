// Package dispatch starts one single-use runner for each queued job, on the
// first free slot in tier order. See docs/dispatch.md.
package dispatch

import "time"

// Plan is the shared configuration, stored in PostgreSQL.
type Plan struct {
	Name     string `json:"name"`
	Revision int64  `json:"revision"`
	Hosts    []Host `json:"hosts"`
	Tiers    []Tier `json:"tiers"`
}

type Tier struct {
	Name                 string   `json:"name"`
	Hosts                []string `json:"hosts"`
	OverflowDelaySeconds int      `json:"overflow_delay_seconds,omitempty"`
	// OnlyWithout names the github host. Jobs that it serves use this tier only
	// while that host is used up, cannot be used or is off.
	OnlyWithout string `json:"only_without,omitempty"`
}

const (
	KindAgent      = "agent"
	KindKubernetes = "kubernetes"
	KindGitHub     = "github" // machines of GitHub, see hosted.go
)

type Host struct {
	Name                 string `json:"name"`
	Kind                 string `json:"kind"`
	TokenSHA256          string `json:"token_sha256,omitempty"` // agent hosts only
	ExclusiveIdleSeconds int    `json:"exclusive_idle_seconds,omitempty"`
	Slots                []Slot `json:"slots"`
}

type Slot struct {
	Name         string   `json:"name"`
	Labels       []string `json:"labels"`       // complete list, including self-hosted, linux, x64
	RunnerGroup  string   `json:"runner_group"` // by name
	Repositories []string `json:"repositories"` // owner/name, or AllPrivate; which repositories may use it
	Exclusive    bool     `json:"exclusive,omitempty"`
	FreeDisk     bool     `json:"free_disk,omitempty"` // github host: remove preinstalled software first
}

// AllPrivate in a slot's repositories stands for every private repository of the
// organization, but not for code from forks (needs private_repositories in the
// configuration).
const AllPrivate = "private"

// Job is one queued job seen by a poll. FirstSeen comes from the store.
type Job struct {
	ID         int64
	Repository string
	Name       string
	Title      string // of the run
	Labels     []string
	Fork       bool // the code is from a fork: never on a github host
	Private    bool // of a private repository of the organization
	FirstSeen  time.Time
}

type State string

const (
	Reserved  State = "reserved"
	Claimed   State = "claimed"
	Running   State = "running"
	Done      State = "done"
	Expired   State = "expired"
	Failed    State = "failed"
	Cancelled State = "cancelled"
)

// Active reports whether the dispatch occupies its slot.
func (s State) Active() bool { return s == Reserved || s == Claimed || s == Running }

type Dispatch struct {
	ID         int64      `json:"id"`
	JobID      int64      `json:"job_id"`
	Repository string     `json:"repository"`
	JobName    string     `json:"job_name"`
	Host       string     `json:"host"`
	Slot       string     `json:"slot"`
	State      State      `json:"state"`
	RunnerID   int64      `json:"runner_id,omitempty"`
	RunnerName string     `json:"runner_name,omitempty"` // deterministic, set at reservation
	Reason     string     `json:"reason,omitempty"`
	Created    time.Time  `json:"created"`
	ClaimedAt  *time.Time `json:"claimed_at,omitempty"`
	RunningAt  *time.Time `json:"running_at,omitempty"`
	Ended      *time.Time `json:"ended,omitempty"`
}

// HostStatus is what the store knows about an agent host. A host is live when
// Seen is at most HostFresh old and Ready is true.
type HostStatus struct {
	Host  string    `json:"host"`
	Ready bool      `json:"ready"`
	Seen  time.Time `json:"seen"`
}

const (
	HostFresh   = 45 * time.Second
	RequeueWait = 10 * time.Second
	LongPoll    = 25 * time.Second
)

// Wire types of the agent protocol.

type PollRequest struct {
	Host     string       `json:"host"`
	Seq      int64        `json:"seq"`
	Ready    bool         `json:"ready"`
	Slots    []SlotReport `json:"slots"`
	Rejected []int64      `json:"rejected,omitempty"`
}

type SlotReport struct {
	Name     string `json:"name"`
	State    string `json:"state"` // free, busy or unknown
	Dispatch int64  `json:"dispatch,omitempty"`
	Working  bool   `json:"working,omitempty"` // a Runner.Worker process exists
}

type PollResponse struct {
	Start []StartOrder `json:"start,omitempty"`
	Stop  []int64      `json:"stop,omitempty"`
}

type StartOrder struct {
	Dispatch   int64  `json:"dispatch"`
	Slot       string `json:"slot"`
	RunnerName string `json:"runner_name"`
	JITConfig  string `json:"jit_config"`
}

type ClaimRequest struct {
	Dispatch int64 `json:"dispatch"`
}
