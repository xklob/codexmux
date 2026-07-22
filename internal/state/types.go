package state

import "time"

const SchemaVersion = 1

type InstanceStatus string

const (
	StatusStarting InstanceStatus = "starting"
	StatusRunning  InstanceStatus = "running"
	StatusIdle     InstanceStatus = "idle"
	StatusExited   InstanceStatus = "exited"
	StatusFailed   InstanceStatus = "failed"
	StatusLost     InstanceStatus = "lost"
	StatusUnknown  InstanceStatus = "unknown"
)

type LaunchMode string

const (
	LaunchNew    LaunchMode = "new"
	LaunchResume LaunchMode = "resume"
)

// Instance is the durable, versioned record for one codexmux-managed process.
// Raw transcript text is deliberately never copied into this record.
type Instance struct {
	SchemaVersion   int              `json:"schema_version"`
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	TmuxSession     string           `json:"tmux_session"`
	PaneID          string           `json:"pane_id,omitempty"`
	CWD             string           `json:"cwd"`
	Mode            LaunchMode       `json:"mode"`
	ResumeID        string           `json:"resume_id,omitempty"`
	CodexArgs       []string         `json:"codex_args,omitempty"`
	CodexExecutable string           `json:"codex_executable,omitempty"`
	CodexVersion    string           `json:"codex_version,omitempty"`
	CodexSessionID  string           `json:"codex_session_id,omitempty"`
	PID             int              `json:"pid,omitempty"`
	Status          InstanceStatus   `json:"status"`
	LaunchedAt      time.Time        `json:"launched_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
	EndedAt         *time.Time       `json:"ended_at,omitempty"`
	ExitCode        *int             `json:"exit_code,omitempty"`
	RolloutPaths    []string         `json:"rollout_paths,omitempty"`
	TokenBaseline   map[string]int64 `json:"token_baseline,omitempty"`
	LastError       string           `json:"last_error,omitempty"`
}

func (i Instance) Active() bool {
	return i.Status == StatusStarting || i.Status == StatusRunning || i.Status == StatusIdle
}

type MessageStatus string

const (
	MessageQueued     MessageStatus = "queued"
	MessageDelivering MessageStatus = "delivering"
	MessageDelivered  MessageStatus = "delivered"
	MessageFailed     MessageStatus = "failed"
)

// Message is a durable relay envelope. Delivery is explicit and never inferred
// from an agent's final answer.
type Message struct {
	SchemaVersion int           `json:"schema_version"`
	ID            string        `json:"id"`
	FromID        string        `json:"from_id"`
	FromName      string        `json:"from_name"`
	ToID          string        `json:"to_id"`
	Body          string        `json:"body"`
	Status        MessageStatus `json:"status"`
	CreatedAt     time.Time     `json:"created_at"`
	UpdatedAt     time.Time     `json:"updated_at"`
	DeliveredAt   *time.Time    `json:"delivered_at,omitempty"`
	Failure       string        `json:"failure,omitempty"`
}
