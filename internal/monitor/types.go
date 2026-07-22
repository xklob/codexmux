// Package monitor implements the read-only codexmux dashboard and rollout
// telemetry adapter. It deliberately exposes no process or relay mutation
// operations.
package monitor

import (
	"context"
	"errors"
	"time"

	"codexmux/internal/state"
)

const (
	// Retention is the window in which exited instances remain visible.
	Retention = 7 * 24 * time.Hour
	// Unavailable is rendered when versioned telemetry cannot be interpreted
	// safely.
	Unavailable = "—"
)

var ErrReadOnlyPaneUnavailable = errors.New("read-only pane view is unavailable")

// RegistryReader is the subset of the durable store used by the monitor.
// Keeping this interface here prevents the UI from acquiring write methods.
type RegistryReader interface {
	List() ([]state.Instance, error)
	ListMessages(toID string, statuses ...state.MessageStatus) ([]state.Message, error)
}

// ReadOnlyPaneOpener may open only a tmux read-only client. Implementations
// must use tmux attach-session -r (or a stricter equivalent).
type ReadOnlyPaneOpener interface {
	OpenReadOnlyPane(context.Context, state.Instance) error
}

// ReadOnlySessionLister is an optional passive capability used to overlay a
// stale durable "active" record as lost without mutating the registry.
type ReadOnlySessionLister interface {
	LiveSessions(context.Context) (map[string]struct{}, error)
}

// Observer is the entire capability surface available to the live UI.
type Observer interface {
	Snapshot(context.Context, time.Time) (Snapshot, error)
	OpenReadOnlyPane(context.Context, state.Instance) error
}

// Snapshot is an ephemeral view. It is never persisted by this package.
type Snapshot struct {
	GeneratedAt time.Time
	Instances   []InstanceView
}

type InstanceView struct {
	Instance state.Instance
	State    string
	Uptime   time.Duration

	Model  string
	Effort string
	Tokens TokenView
	Agents AgentView

	Current        string
	Recent         []string
	ResultExcerpt  string
	QueuedMessages int
	FailedMessages int
	Warnings       []string
}

type TokenView struct {
	// Run is the aggregate post-launch root-plus-descendant usage.
	Run           int64
	RunAvailable  bool
	RootRun       int64
	DescendantRun int64
	// Lifetime is the root chat's lifetime total. Descendant lifetime totals
	// are not summed because forked context would be double counted.
	Lifetime          int64
	LifetimeAvailable bool
}

type AgentView struct {
	Active  int
	Total   int
	ByModel map[string]AgentModelCount
}

type AgentModelCount struct {
	Active int
	Total  int
}

// RolloutReport is the sanitized, versioned interpretation of one rollout.
type RolloutReport struct {
	Path           string
	SessionID      string
	AgentPath      string
	ParentThreadID string
	CLI            string
	Supported      bool

	Model     string
	Effort    string
	Active    bool
	Tokens    int64
	HasTokens bool

	Current       string
	Recent        []string
	ResultExcerpt string
	Subagents     map[string]SubagentActivity
	Warnings      []string
}

type SubagentActivity struct {
	ID             string
	AgentPath      string
	Active         bool
	SpawnTokens    int64
	HasSpawnTokens bool
}
