package monitor

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const maxRolloutRecord = 16 << 20

var cliVersionPattern = regexp.MustCompile(`^(?:codex-cli\s+)?0\.144\.[0-9]+(?:\.[0-9]+)*$`)

type recordEnvelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type sessionMetaPayload struct {
	ID             string `json:"id"`
	SessionID      string `json:"session_id"`
	AgentPath      string `json:"agent_path"`
	ParentThreadID string `json:"parent_thread_id"`
	CLIVersion     string `json:"cli_version"`
}

type turnContextPayload struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type eventPayload struct {
	Type             string `json:"type"`
	Message          string `json:"message"`
	Phase            string `json:"phase"`
	LastAgentMessage string `json:"last_agent_message"`
	Kind             string `json:"kind"`
	AgentPath        string `json:"agent_path"`
	AgentThreadID    string `json:"agent_thread_id"`
	Info             struct {
		TotalTokenUsage struct {
			TotalTokens *int64 `json:"total_tokens"`
		} `json:"total_token_usage"`
	} `json:"info"`
}

type responsePayload struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	CallID string `json:"call_id"`
}

type interAgentPayload struct {
	TriggerTurn bool `json:"trigger_turn"`
}

// ParseRollout opens and parses a rollout without taking any write lock or
// modifying the file. A partially written final JSONL record is ignored.
func ParseRollout(path string) (RolloutReport, error) {
	file, err := os.Open(path)
	if err != nil {
		return RolloutReport{Path: path}, err
	}
	defer file.Close()
	report, err := ParseRolloutReader(file)
	report.Path = path
	return report, err
}

// ParseRolloutReader interprets the Codex 0.144.x JSONL schema. Reasoning,
// tool arguments, and tool output records are intentionally never decoded.
func ParseRolloutReader(reader io.Reader) (RolloutReport, error) {
	report := RolloutReport{Subagents: make(map[string]SubagentActivity)}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxRolloutRecord)
	lineNumber := 0
	seenSessionMeta := false
	awaitLocalBoundary := false
	pendingTaskStarted := false
	var pendingContext turnContextPayload
	for scanner.Scan() {
		lineNumber++
		line := scanner.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var envelope recordEnvelope
		if err := json.Unmarshal(line, &envelope); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("ignored incomplete rollout record at line %d", lineNumber))
			continue
		}
		switch envelope.Type {
		case "session_meta":
			var payload sessionMetaPayload
			if json.Unmarshal(envelope.Payload, &payload) != nil {
				continue
			}
			if !seenSessionMeta {
				seenSessionMeta = true
				report.SessionID = payload.ID
				if report.SessionID == "" {
					report.SessionID = payload.SessionID
				}
				report.AgentPath = payload.AgentPath
				report.ParentThreadID = payload.ParentThreadID
				report.CLI = payload.CLIVersion
				report.Supported = cliVersionPattern.MatchString(payload.CLIVersion)
				continue
			}
			// Codex 0.144.x descendant rollouts begin with their own meta and
			// then copy each ancestor's rollout prefix, including ancestor metas.
			// Preserve the first identity and wait for this descendant's trigger
			// boundary instead of interpreting copied parent work as local work.
			if report.ParentThreadID != "" {
				awaitLocalBoundary = true
				resetTelemetry(&report)
			}
			continue
		}

		if awaitLocalBoundary {
			switch envelope.Type {
			case "turn_context":
				_ = json.Unmarshal(envelope.Payload, &pendingContext)
			case "event_msg":
				var payload eventPayload
				if json.Unmarshal(envelope.Payload, &payload) == nil && payload.Type == "task_started" {
					pendingTaskStarted = true
					pendingContext = turnContextPayload{}
				}
			case "inter_agent_communication_metadata":
				var payload interAgentPayload
				if json.Unmarshal(envelope.Payload, &payload) == nil && payload.TriggerTurn {
					awaitLocalBoundary = false
					if report.Supported {
						report.Model = SanitizeSummary(pendingContext.Model)
						report.Effort = SanitizeSummary(pendingContext.Effort)
						if pendingTaskStarted {
							applyEvent(&report, eventPayload{Type: "task_started"})
						}
					}
				}
			}
			continue
		}

		switch envelope.Type {
		case "turn_context":
			if !report.Supported {
				continue
			}
			var payload turnContextPayload
			if json.Unmarshal(envelope.Payload, &payload) != nil {
				continue
			}
			report.Model = SanitizeSummary(payload.Model)
			report.Effort = SanitizeSummary(payload.Effort)
		case "event_msg":
			if !report.Supported {
				continue
			}
			var payload eventPayload
			if json.Unmarshal(envelope.Payload, &payload) != nil {
				continue
			}
			applyEvent(&report, payload)
		case "response_item":
			if !report.Supported {
				continue
			}
			var payload responsePayload
			if json.Unmarshal(envelope.Payload, &payload) != nil {
				continue
			}
			if payload.Type == "function_call" || payload.Type == "custom_tool_call" {
				name := strings.TrimSpace(strings.ReplaceAll(payload.Name, "_", " "))
				if name != "" {
					report.Current = SanitizeSummary("Using " + name)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return report, fmt.Errorf("read rollout: %w", err)
	}
	if report.CLI == "" {
		report.Warnings = append(report.Warnings, "rollout version unavailable; telemetry hidden")
	} else if !report.Supported {
		report.Warnings = append(report.Warnings, fmt.Sprintf("unsupported Codex rollout version %s; telemetry hidden", SanitizeSummary(report.CLI)))
	} else if awaitLocalBoundary {
		resetTelemetry(&report)
		report.Warnings = append(report.Warnings, "descendant rollout boundary unavailable; telemetry hidden")
	}
	return report, nil
}

func resetTelemetry(report *RolloutReport) {
	report.Model = ""
	report.Effort = ""
	report.Active = false
	report.Tokens = 0
	report.HasTokens = false
	report.Current = ""
	report.Recent = nil
	report.ResultExcerpt = ""
	report.Subagents = make(map[string]SubagentActivity)
}

func applyEvent(report *RolloutReport, payload eventPayload) {
	switch payload.Type {
	case "task_started":
		report.Active = true
		if report.Current == "" {
			report.Current = "Working"
		}
	case "user_message":
		if message := SanitizeSummary(payload.Message); message != "" {
			report.Current = message
		}
	case "agent_message":
		if payload.Phase == "commentary" {
			if message := SanitizeSummary(payload.Message); message != "" {
				report.Current = message
			}
		}
	case "task_complete":
		report.Active = false
		if message := SanitizeSummary(payload.LastAgentMessage); message != "" {
			report.ResultExcerpt = message
			report.Recent = appendRecent(report.Recent, message)
			report.Current = "Completed: " + message
		} else {
			report.Current = "Idle"
		}
	case "turn_aborted":
		report.Active = false
		report.Current = "Interrupted"
	case "token_count":
		if total := payload.Info.TotalTokenUsage.TotalTokens; total != nil && *total >= 0 {
			report.Tokens = *total
			report.HasTokens = true
		}
	case "sub_agent_activity":
		id := payload.AgentThreadID
		if id == "" {
			id = payload.AgentPath
		}
		if id == "" {
			return
		}
		activity := report.Subagents[id]
		activity.ID = id
		activity.AgentPath = SanitizeSummary(payload.AgentPath)
		switch payload.Kind {
		case "started":
			activity.Active = true
			if report.HasTokens && !activity.HasSpawnTokens {
				activity.SpawnTokens = report.Tokens
				activity.HasSpawnTokens = true
			}
		case "interacted", "interrupted":
			activity.Active = false
		default:
			return
		}
		report.Subagents[id] = activity
	}
}

func appendRecent(recent []string, value string) []string {
	if len(recent) > 0 && recent[len(recent)-1] == value {
		return recent
	}
	recent = append(recent, value)
	if len(recent) > 3 {
		recent = recent[len(recent)-3:]
	}
	return recent
}
