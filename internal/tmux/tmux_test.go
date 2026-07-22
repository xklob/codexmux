package tmux

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestObserverOnMissingDedicatedServerIsEmpty(t *testing.T) {
	requireTmux(t)
	client := New(testSocket(t))
	panes, err := client.Observer().ListPanes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(panes) != 0 {
		t.Fatalf("panes = %#v, want empty", panes)
	}
}

func TestNewSessionAndReadOnlyInspection(t *testing.T) {
	requireTmux(t)
	socket := testSocket(t)
	client := New(socket)
	t.Cleanup(func() { killTestServer(socket) })
	injected := filepath.Join(t.TempDir(), "must-not-exist")
	payload := "hello;touch " + injected
	paneID, err := client.NewSession(context.Background(), NewSessionOptions{
		Name:    "test-session",
		CWD:     t.TempDir(),
		Command: []string{"/bin/sh", "-c", `printf '%s\n' "$1"; printf '\033[1mStyled\033[0m\n'; sleep 5`, "codexmux-test", payload},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(paneID, "%") {
		t.Fatalf("pane ID = %q", paneID)
	}
	exists, err := client.HasSession(context.Background(), "test-session")
	if err != nil || !exists {
		t.Fatalf("HasSession = %v, %v", exists, err)
	}
	var capture string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		capture, err = client.CapturePane(context.Background(), paneID, 0)
		if err == nil && strings.Contains(capture, payload) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(capture, payload) {
		t.Fatalf("capture %q does not contain payload", capture)
	}
	if _, err := os.Stat(injected); !os.IsNotExist(err) {
		t.Fatalf("tmux command arguments were shell-injected: %v", err)
	}
	panes, err := client.Observer().ListPanes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(panes) != 1 || panes[0].Session != "test-session" || panes[0].ID != paneID {
		t.Fatalf("panes = %#v", panes)
	}
	if _, _, err := client.CursorPosition(context.Background(), paneID); err != nil {
		t.Fatal(err)
	}
	physicalRows, err := client.CapturePaneRows(context.Background(), paneID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(physicalRows, "\x1b[1mStyled") {
		t.Fatalf("physical row capture did not preserve SGR: %q", physicalRows)
	}
	if _, err := client.CapturePaneRows(context.Background(), paneID, -1); err == nil {
		t.Fatal("CapturePaneRows accepted negative history")
	}
}

func TestPasteFailureDeletesPrivateBuffer(t *testing.T) {
	requireTmux(t)
	socket := testSocket(t)
	client := New(socket)
	t.Cleanup(func() { killTestServer(socket) })
	if _, err := client.NewSession(context.Background(), NewSessionOptions{
		Name: "test-session", CWD: t.TempDir(), Command: []string{"/bin/sh", "-c", "sleep 5"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.PasteAndSubmit(context.Background(), "missing-target", "hello"); err == nil {
		t.Fatal("PasteAndSubmit succeeded for missing target")
	}
	output, err := client.output(context.Background(), nil, "list-buffers", "-F", "#{buffer_name}")
	if err != nil {
		var commandErr *CommandError
		if !strings.Contains(err.Error(), "no buffers") && !strings.Contains(err.Error(), "unknown command") && !strings.Contains(fmt.Sprint(commandErr), "no buffers") {
			t.Fatal(err)
		}
	}
	if strings.Contains(string(output), "codexmux-") {
		t.Fatalf("private delivery buffer leaked: %s", output)
	}
}

func TestAttachStripsOuterTmuxEnvironment(t *testing.T) {
	output := filepath.Join(t.TempDir(), "environment")
	script := filepath.Join(t.TempDir(), "fake-tmux")
	contents := "#!/bin/sh\nprintf '%s|%s' \"${TMUX-unset}\" \"${TMUX_PANE-unset}\" > \"$TEST_TMUX_ENV_OUTPUT\"\n"
	if err := os.WriteFile(script, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX", "/tmp/outer,1,0")
	t.Setenv("TMUX_PANE", "%9")
	t.Setenv("TEST_TMUX_ENV_OUTPUT", output)
	if err := NewWithBinary(script, "private").Attach(context.Background(), "instance"); err != nil {
		t.Fatal(err)
	}
	result, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(result) != "unset|unset" {
		t.Fatalf("attach environment = %q", result)
	}
}

func requireTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
}

func testSocket(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("codexmux-test-%d-%d", os.Getpid(), time.Now().UnixNano())
}

func killTestServer(socket string) {
	_ = exec.Command("tmux", "-L", socket, "kill-server").Run()
}
