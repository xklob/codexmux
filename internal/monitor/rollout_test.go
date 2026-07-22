package monitor

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseRollout144ActiveAndIgnoresSensitiveRecordClasses(t *testing.T) {
	report, err := ParseRollout("testdata/root-active.jsonl")
	if err != nil {
		t.Fatalf("ParseRollout() error = %v", err)
	}
	if !report.Supported || report.CLI != "0.144.6" {
		t.Fatalf("support = %v, CLI = %q", report.Supported, report.CLI)
	}
	if report.Model != "gpt-current" || report.Effort != "high" {
		t.Fatalf("model/effort = %q/%q", report.Model, report.Effort)
	}
	if !report.Active || !report.HasTokens || report.Tokens != 5000 {
		t.Fatalf("active/tokens = %v/%v/%d", report.Active, report.HasTokens, report.Tokens)
	}
	if report.Current != "Using exec command" {
		t.Fatalf("current = %q", report.Current)
	}
	if len(report.Recent) != 1 || report.Recent[0] != "Prepared the initial plan." {
		t.Fatalf("recent = %#v", report.Recent)
	}
	if len(report.Subagents) != 2 {
		t.Fatalf("subagents = %#v", report.Subagents)
	}
	serialized := fmt.Sprintf("%+v", report)
	for _, forbidden := range []string{"fixture-output-secret", "raw command output", "private reasoning"} {
		if strings.Contains(serialized, forbidden) {
			t.Fatalf("report leaked ignored %q record: %s", forbidden, serialized)
		}
	}
}

func TestParseRolloutRedactsSummarySecrets(t *testing.T) {
	report, err := ParseRollout("testdata/child-completed.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if report.Active {
		t.Fatal("completed rollout reported active")
	}
	if got := report.ResultExcerpt; got != "Child completed with api_key=[REDACTED]" {
		t.Fatalf("result excerpt = %q", got)
	}
}

func TestParseRolloutToleratesPartialAndUnknownRecords(t *testing.T) {
	report, err := ParseRollout("testdata/partial-unknown.jsonl")
	if err != nil {
		t.Fatalf("partial rollout should be tolerated: %v", err)
	}
	if !report.Supported || !report.HasTokens || report.Tokens != 99 {
		t.Fatalf("report = %#v", report)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "incomplete") {
		t.Fatalf("warnings = %#v", report.Warnings)
	}
}

func TestParseRolloutHidesUnsupportedVersionTelemetry(t *testing.T) {
	report, err := ParseRollout("testdata/unsupported.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if report.Supported || report.Model != "" || report.HasTokens || report.Tokens != 0 {
		t.Fatalf("unsupported telemetry was interpreted: %#v", report)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "unsupported Codex rollout version 0.145.0") {
		t.Fatalf("warnings = %#v", report.Warnings)
	}
}

func TestParseRolloutVersionSupportIsStrict(t *testing.T) {
	tests := []struct {
		version   string
		supported bool
	}{
		{version: "0.144.0", supported: true},
		{version: "codex-cli 0.144.6", supported: true},
		{version: "0.144.6.1", supported: true},
		{version: "0.144"},
		{version: "0.144.beta"},
		{version: "0.144.6-beta"},
		{version: "0.144.6 trailing"},
		{version: "0.145.0"},
	}
	for _, test := range tests {
		t.Run(test.version, func(t *testing.T) {
			input := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":\"version\",\"cli_version\":%q}}\n"+
				"{\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"total_token_usage\":{\"total_tokens\":99}}}}\n", test.version)
			report, err := ParseRolloutReader(strings.NewReader(input))
			if err != nil {
				t.Fatal(err)
			}
			if report.Supported != test.supported {
				t.Fatalf("Supported = %v, want %v", report.Supported, test.supported)
			}
			if !test.supported && report.HasTokens {
				t.Fatalf("unsupported version exposed telemetry: %#v", report)
			}
		})
	}
}

func TestParseRolloutPreservesChildIdentityAndSkipsCopiedParentTelemetry(t *testing.T) {
	report, err := ParseRollout("testdata/copied-child.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if report.SessionID != "copy-child" || report.ParentThreadID != "copy-root" || report.AgentPath != "/root/copied-child" {
		t.Fatalf("child identity overwritten by copied parent: %#v", report)
	}
	if report.Model != "gpt-child" || report.Tokens != 1250 || report.Active {
		t.Fatalf("child-local telemetry = %#v", report)
	}
	if len(report.Subagents) != 0 || strings.Contains(report.ResultExcerpt, "parent") {
		t.Fatalf("copied parent activity leaked into child telemetry: %#v", report)
	}
}

func TestParseRolloutNestedChildUnlocksAtFirstLocalTrigger(t *testing.T) {
	report, err := ParseRollout("testdata/copied-grandchild.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if report.SessionID != "copy-grandchild" || report.ParentThreadID != "copy-parent" {
		t.Fatalf("nested identity = %#v", report)
	}
	if !report.Supported || report.Model != "gpt-grandchild" || report.Tokens != 1400 || !report.Active {
		t.Fatalf("first local turn was not interpreted: %#v", report)
	}
}

func TestParseRolloutUnsupportedCopiedChildHidesBoundaryTelemetry(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"future-child","parent_thread_id":"future-root","cli_version":"0.145.0"}}`,
		`{"type":"session_meta","payload":{"id":"future-root","cli_version":"0.145.0"}}`,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"turn_context","payload":{"model":"future-model","effort":"future-effort"}}`,
		`{"type":"inter_agent_communication_metadata","payload":{"trigger_turn":true}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":999}}}}`,
	}, "\n")
	report, err := ParseRolloutReader(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if report.Supported || report.Model != "" || report.Effort != "" || report.Active || report.HasTokens {
		t.Fatalf("unsupported copied telemetry was interpreted: %#v", report)
	}
}

func TestSanitizeSummary(t *testing.T) {
	input := "\x1b[31m password = hunter2\nAuthorization: Bearer bearer-value " +
		"sk-proj-abcdefghijklmnopqrstuvwxyz https://user:pass@example.test/path " +
		"eyJabcdefghijk.abcdefghijk.abcdefghijk \x1b]52;c;clipboard-fixture\x07"
	got := SanitizeSummary(input)
	for _, forbidden := range []string{"\x1b", "[31m", "clipboard-fixture", "hunter2", "bearer-value", "abcdefghijklmnopqrstuvwxyz", "user:pass", "eyJabcdefghijk"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("SanitizeSummary leaked %q in %q", forbidden, got)
		}
	}
	if count := strings.Count(got, "[REDACTED]"); count < 5 {
		t.Fatalf("expected multiple redactions, got %q", got)
	}
}
