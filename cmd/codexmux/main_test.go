package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"codexmux/internal/state"
)

func TestParseInstanceFlag(t *testing.T) {
	got, err := parseInstanceFlag([]string{"--instance", " instance-id "})
	if err != nil || got != "instance-id" {
		t.Fatalf("parseInstanceFlag = %q, %v", got, err)
	}
	for _, args := range [][]string{nil, {"--instance"}, {"--other", "id"}, {"--instance", ""}, {"--instance", "id", "extra"}} {
		if _, err := parseInstanceFlag(args); err == nil {
			t.Fatalf("parseInstanceFlag(%q) unexpectedly succeeded", args)
		}
	}
}

func TestPickActiveUsesNumberedPickerAndExcludesHistory(t *testing.T) {
	now := time.Now().UTC()
	store := openTestStore(t)
	for _, instance := range []state.Instance{
		{ID: "active-1", TmuxSession: "instance-active-1", Status: state.StatusRunning, CWD: "/one", LaunchedAt: now},
		{ID: "active-2", TmuxSession: "instance-active-2", Status: state.StatusIdle, CWD: "/two", LaunchedAt: now},
		{ID: "exited", TmuxSession: "instance-exited", Status: state.StatusExited, CWD: "/old", LaunchedAt: now},
	} {
		if _, err := store.Create(instance); err != nil {
			t.Fatal(err)
		}
	}
	var output bytes.Buffer
	runtime := runtime{in: strings.NewReader("2\n"), out: &output, err: &output}
	selected, err := runtime.pickActive(context.Background(), store, "Attach")
	if err != nil {
		t.Fatal(err)
	}
	if selected != "active-2" {
		t.Fatalf("selected = %q", selected)
	}
	if strings.Contains(output.String(), "/old") {
		t.Fatalf("picker included exited history:\n%s", output.String())
	}
}

func TestReadMessageFromPipeIsBounded(t *testing.T) {
	runtime := runtime{in: strings.NewReader("first\nsecond\n"), out: &bytes.Buffer{}}
	message, err := runtime.readMessage()
	if err != nil || message != "first\nsecond\n" {
		t.Fatalf("readMessage = %q, %v", message, err)
	}
	runtime.in = strings.NewReader(strings.Repeat("x", maxHumanMessageBytes+1))
	if _, err := runtime.readMessage(); err == nil {
		t.Fatal("oversized message unexpectedly succeeded")
	}
}

func TestShortID(t *testing.T) {
	if got := shortID("1234567890"); got != "12345678" {
		t.Fatalf("shortID = %q", got)
	}
}

func TestInstanceChoiceSanitizesTerminalMetadata(t *testing.T) {
	choice := instanceChoice(state.Instance{
		ID:     "12345678-1234",
		Name:   "codex-1\x1b[31m",
		CWD:    "/tmp/unsafe\x1b]0;title\a",
		Status: state.StatusRunning,
	})
	if strings.ContainsAny(choice.Label, "\x1b\a") {
		t.Fatalf("unsafe picker label = %q", choice.Label)
	}
}

func openTestStore(t *testing.T) *state.Store {
	t.Helper()
	root := t.TempDir()
	store, err := state.OpenWithPaths(state.Paths{
		StateDir: root, RuntimeDir: root + "/runtime", InstancesDir: root + "/instances",
		MessagesDir: root + "/messages", LocksDir: root + "/runtime/locks",
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}
