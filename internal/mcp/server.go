// Package mcp exposes the two codexmux relay tools over the Model Context
// Protocol's newline-delimited stdio transport.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"codexmux/internal/state"
)

const (
	InstanceIDEnv  = "CODEXMUX_INSTANCE_ID"
	protocolV1     = "2024-11-05"
	serverName     = "codexmux"
	serverVersion  = "0.1.0"
	maxMessageSize = 1024 * 1024
)

type Backend interface {
	ListInstances(context.Context, string) ([]state.Instance, error)
	SendFrom(context.Context, string, string, string) (state.Message, error)
}

// Serve uses CODEXMUX_INSTANCE_ID as the immutable sender identity. The
// supervisor sets it only for the MCP process belonging to that instance.
func Serve(ctx context.Context, input io.Reader, output io.Writer, backend Backend) error {
	return ServeForInstance(ctx, input, output, backend, os.Getenv(InstanceIDEnv))
}

func ServeForInstance(ctx context.Context, input io.Reader, output io.Writer, backend Backend, instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return fmt.Errorf("%s is not set", InstanceIDEnv)
	}
	if environmentID := strings.TrimSpace(os.Getenv(InstanceIDEnv)); environmentID != "" && environmentID != instanceID {
		return fmt.Errorf("--instance does not match %s", InstanceIDEnv)
	}
	if input == nil || output == nil {
		return fmt.Errorf("MCP stdio is nil")
	}
	if backend == nil {
		return fmt.Errorf("MCP backend is nil")
	}
	server := &server{backend: backend, instanceID: instanceID, output: output}
	return server.serve(ctx, input)
}

type server struct {
	backend    Backend
	instanceID string
	output     io.Writer
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *responseError  `json:"error,omitempty"`
}

type responseError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *server) serve(ctx context.Context, input io.Reader) error {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), maxMessageSize)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			if writeErr := s.write(response{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &responseError{Code: -32700, Message: "parse error"},
			}); writeErr != nil {
				return writeErr
			}
			continue
		}
		if req.JSONRPC != "2.0" || req.Method == "" {
			if len(req.ID) == 0 {
				continue
			}
			if err := s.writeError(req.ID, -32600, "invalid request"); err != nil {
				return err
			}
			continue
		}
		if err := s.handle(ctx, req); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read MCP stdio: %w", err)
	}
	return nil
}

func (s *server) handle(ctx context.Context, req request) error {
	// Notifications deliberately have no response.
	if len(req.ID) == 0 {
		return nil
	}
	switch req.Method {
	case "initialize":
		protocolVersion := negotiatedProtocolVersion(req.Params)
		return s.write(response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{"name": serverName, "version": serverVersion},
			},
		})
	case "ping":
		return s.write(response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}})
	case "tools/list":
		return s.write(response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolDefinitions()},
		})
	case "tools/call":
		return s.handleToolCall(ctx, req)
	default:
		return s.writeError(req.ID, -32601, "method not found")
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "list_instances",
			"description": "List active codexmux peers that can receive an explicit bridge message.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			"name":        "send_message",
			"description": "Queue one explicit message for another active codexmux instance.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target":  map[string]any{"type": "string", "description": "Target instance UUID, UUID prefix, or current codex-N name."},
					"message": map[string]any{"type": "string", "description": "Message body to queue for the target's next safe turn."},
				},
				"required":             []string{"target", "message"},
				"additionalProperties": false,
			},
		},
	}
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *server) handleToolCall(ctx context.Context, req request) error {
	var params toolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
		return s.writeError(req.ID, -32602, "invalid tool call parameters")
	}
	switch params.Name {
	case "list_instances":
		var arguments map[string]json.RawMessage
		if len(params.Arguments) != 0 {
			if err := json.Unmarshal(params.Arguments, &arguments); err != nil || len(arguments) != 0 {
				return s.writeToolError(req.ID, "list_instances does not accept arguments")
			}
		}
		instances, err := s.backend.ListInstances(ctx, s.instanceID)
		if err != nil {
			return s.writeToolError(req.ID, err.Error())
		}
		views := make([]instanceView, 0, len(instances))
		for _, instance := range instances {
			views = append(views, viewInstance(instance))
		}
		sort.SliceStable(views, func(i, j int) bool {
			if views[i].Name == views[j].Name {
				return views[i].ID < views[j].ID
			}
			return views[i].Name < views[j].Name
		})
		return s.writeToolResult(req.ID, map[string]any{"instances": views})
	case "send_message":
		var arguments struct {
			Target  string `json:"target"`
			Message string `json:"message"`
		}
		if err := decodeStrict(params.Arguments, &arguments); err != nil {
			return s.writeToolError(req.ID, "invalid send_message arguments: "+err.Error())
		}
		if strings.TrimSpace(arguments.Target) == "" || strings.TrimSpace(arguments.Message) == "" {
			return s.writeToolError(req.ID, "target and message are required")
		}
		message, err := s.backend.SendFrom(ctx, s.instanceID, arguments.Target, arguments.Message)
		if err != nil {
			return s.writeToolError(req.ID, err.Error())
		}
		return s.writeToolResult(req.ID, map[string]any{
			"message_id": message.ID,
			"target_id":  message.ToID,
			"status":     message.Status,
			"failure":    message.Failure,
		})
	default:
		return s.writeToolError(req.ID, fmt.Sprintf("unknown tool %q", params.Name))
	}
}

type instanceView struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	CWD          string               `json:"cwd"`
	State        state.InstanceStatus `json:"state"`
	Model        *string              `json:"model"`
	CodexVersion string               `json:"codex_version,omitempty"`
}

func viewInstance(instance state.Instance) instanceView {
	return instanceView{
		ID:           instance.ID,
		Name:         instance.Name,
		CWD:          instance.CWD,
		State:        instance.Status,
		CodexVersion: instance.CodexVersion,
	}
}

func negotiatedProtocolVersion(raw json.RawMessage) string {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return protocolV1
	}
	switch params.ProtocolVersion {
	case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		return params.ProtocolVersion
	default:
		return protocolV1
	}
}

func decodeStrict(raw json.RawMessage, destination any) error {
	if len(raw) == 0 {
		return errors.New("arguments object is missing")
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple argument values")
		}
		return err
	}
	return nil
}

func (s *server) writeToolResult(id json.RawMessage, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode MCP tool result: %w", err)
	}
	return s.write(response{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"content":           []map[string]any{{"type": "text", "text": string(encoded)}},
			"structuredContent": value,
			"isError":           false,
		},
	})
}

func (s *server) writeToolError(id json.RawMessage, message string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		message = "tool call failed"
	}
	return s.write(response{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"content": []map[string]any{{"type": "text", "text": message}},
			"isError": true,
		},
	})
}

func (s *server) writeError(id json.RawMessage, code int, message string) error {
	return s.write(response{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &responseError{Code: code, Message: message},
	})
}

func (s *server) write(value response) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode MCP response: %w", err)
	}
	encoded = append(encoded, '\n')
	written, err := s.output.Write(encoded)
	if err != nil {
		return fmt.Errorf("write MCP stdio: %w", err)
	}
	if written != len(encoded) {
		return io.ErrShortWrite
	}
	return nil
}
