package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"codexmux/internal/state"
)

type fakeBackend struct {
	instances []state.Instance
	listFrom  string
	sendFrom  string
	sendTo    string
	sendBody  string
	sendErr   error
}

func (b *fakeBackend) ListInstances(_ context.Context, exclude string) ([]state.Instance, error) {
	b.listFrom = exclude
	return b.instances, nil
}

func (b *fakeBackend) SendFrom(_ context.Context, from, target, body string) (state.Message, error) {
	b.sendFrom = from
	b.sendTo = target
	b.sendBody = body
	if b.sendErr != nil {
		return state.Message{}, b.sendErr
	}
	return state.Message{ID: "message-id", ToID: "target-id", Status: state.MessageQueued}, nil
}

func serveLines(t *testing.T, backend Backend, lines ...string) []map[string]any {
	t.Helper()
	t.Setenv(InstanceIDEnv, "")
	var output bytes.Buffer
	input := strings.NewReader(strings.Join(lines, "\n") + "\n")
	if err := ServeForInstance(context.Background(), input, &output, backend, "self-id"); err != nil {
		t.Fatal(err)
	}
	var responses []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}
		var response map[string]any
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			t.Fatalf("invalid response %q: %v", line, err)
		}
		responses = append(responses, response)
	}
	return responses
}

func TestServeInitializeAndToolList(t *testing.T) {
	responses := serveLines(t, &fakeBackend{},
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	)
	if len(responses) != 2 {
		t.Fatalf("got %d responses, want 2: %#v", len(responses), responses)
	}
	initialize := responses[0]["result"].(map[string]any)
	if initialize["protocolVersion"] != "2025-06-18" {
		t.Fatalf("protocol version = %#v", initialize["protocolVersion"])
	}
	toolsResult := responses[1]["result"].(map[string]any)
	tools := toolsResult["tools"].([]any)
	if len(tools) != 2 || tools[0].(map[string]any)["name"] != "list_instances" || tools[1].(map[string]any)["name"] != "send_message" {
		t.Fatalf("unexpected tools: %#v", tools)
	}
}

func TestListInstancesToolReturnsStructuredPeerData(t *testing.T) {
	backend := &fakeBackend{instances: []state.Instance{{
		ID:           "target-id",
		Name:         "codex-2",
		CWD:          "/work",
		Status:       state.StatusRunning,
		CodexVersion: "codex-cli 0.144.6",
	}}}
	responses := serveLines(t, backend,
		`{"jsonrpc":"2.0","id":"list","method":"tools/call","params":{"name":"list_instances","arguments":{}}}`,
	)
	if backend.listFrom != "self-id" {
		t.Fatalf("exclude ID = %q", backend.listFrom)
	}
	result := responses[0]["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("unexpected tool result: %#v", result)
	}
	structured := result["structuredContent"].(map[string]any)
	instances := structured["instances"].([]any)
	peer := instances[0].(map[string]any)
	if peer["id"] != "target-id" || peer["name"] != "codex-2" || peer["model"] != nil {
		t.Fatalf("unexpected peer: %#v", peer)
	}
}

func TestSendMessageToolUsesImmutableEnvironmentSender(t *testing.T) {
	backend := &fakeBackend{}
	responses := serveLines(t, backend,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"send_message","arguments":{"target":"codex-2","message":"please review"}}}`,
	)
	if backend.sendFrom != "self-id" || backend.sendTo != "codex-2" || backend.sendBody != "please review" {
		t.Fatalf("unexpected send call: from=%q to=%q body=%q", backend.sendFrom, backend.sendTo, backend.sendBody)
	}
	result := responses[0]["result"].(map[string]any)
	structured := result["structuredContent"].(map[string]any)
	if structured["message_id"] != "message-id" || structured["target_id"] != "target-id" || structured["status"] != string(state.MessageQueued) {
		t.Fatalf("unexpected send result: %#v", result)
	}
}

func TestToolFailuresUseMCPErrorResult(t *testing.T) {
	backend := &fakeBackend{sendErr: errors.New("target is gone")}
	responses := serveLines(t, backend,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"target":"codex-2","message":"hello"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_message","arguments":{"target":"x","message":"y","extra":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"unknown","arguments":{}}}`,
	)
	if len(responses) != 3 {
		t.Fatalf("responses = %#v", responses)
	}
	for _, response := range responses {
		result := response["result"].(map[string]any)
		if result["isError"] != true {
			t.Fatalf("expected MCP tool error: %#v", response)
		}
	}
}

func TestProtocolErrorsAndMissingIdentity(t *testing.T) {
	responses := serveLines(t, &fakeBackend{},
		`not json`,
		`{"jsonrpc":"2.0","id":9,"method":"missing"}`,
	)
	if len(responses) != 2 {
		t.Fatalf("responses = %#v", responses)
	}
	if responses[0]["error"].(map[string]any)["code"] != float64(-32700) {
		t.Fatalf("unexpected parse error: %#v", responses[0])
	}
	if responses[1]["error"].(map[string]any)["code"] != float64(-32601) {
		t.Fatalf("unexpected method error: %#v", responses[1])
	}

	if err := ServeForInstance(context.Background(), strings.NewReader(""), &bytes.Buffer{}, &fakeBackend{}, ""); err == nil || !strings.Contains(err.Error(), InstanceIDEnv) {
		t.Fatalf("expected missing identity error, got %v", err)
	}
}

func TestExplicitIdentityMustMatchEnvironment(t *testing.T) {
	t.Setenv(InstanceIDEnv, "environment-id")
	err := ServeForInstance(context.Background(), strings.NewReader(""), &bytes.Buffer{}, &fakeBackend{}, "different-id")
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected identity mismatch, got %v", err)
	}
}

func TestUnknownProtocolFallsBackToV1(t *testing.T) {
	if got := negotiatedProtocolVersion(json.RawMessage(`{"protocolVersion":"2099-01-01"}`)); got != protocolV1 {
		t.Fatalf("negotiatedProtocolVersion() = %q", got)
	}
}
