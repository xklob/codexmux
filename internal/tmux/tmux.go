package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"codexmux/internal/identity"
)

const DefaultSocket = "codexmux"

type Client struct {
	binary string
	socket string
}

type NewSessionOptions struct {
	Name        string
	CWD         string
	Command     []string
	Environment map[string]string
}

type Pane struct {
	Session        string
	ID             string
	PID            int
	Dead           bool
	CurrentCommand string
	CurrentPath    string
}

// Observer is the deliberately narrow tmux surface intended for monitor code.
// It cannot paste, submit, create, stop, or writable-attach to a pane.
type Observer interface {
	ListPanes(context.Context) ([]Pane, error)
	CapturePane(context.Context, string, int) (string, error)
	CapturePaneRows(context.Context, string, int) (string, error)
	CursorPosition(context.Context, string) (int, int, error)
	AttachReadOnly(context.Context, string) error
}

type observer struct{ client *Client }

func Default() *Client { return New(DefaultSocket) }

func New(socket string) *Client { return NewWithBinary("tmux", socket) }

func NewWithBinary(binary, socket string) *Client {
	if binary == "" {
		binary = "tmux"
	}
	if socket == "" {
		socket = DefaultSocket
	}
	return &Client{binary: binary, socket: socket}
}

func NewObserver(socket string) Observer { return New(socket).Observer() }

func (c *Client) Observer() Observer { return observer{client: c} }

func (c *Client) Socket() string { return c.socket }

func (c *Client) NewSession(ctx context.Context, options NewSessionOptions) (string, error) {
	if options.Name == "" {
		return "", fmt.Errorf("tmux session name is empty")
	}
	if options.CWD == "" {
		return "", fmt.Errorf("tmux working directory is empty")
	}
	if len(options.Command) == 0 || options.Command[0] == "" {
		return "", fmt.Errorf("tmux session command is empty")
	}
	args := []string{"new-session", "-d", "-P", "-F", "#{pane_id}", "-s", options.Name, "-c", options.CWD}
	keys := make([]string, 0, len(options.Environment))
	for key := range options.Environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return "", fmt.Errorf("invalid tmux environment key %q", key)
		}
		if strings.ContainsRune(options.Environment[key], '\x00') {
			return "", fmt.Errorf("tmux environment %s contains NUL", key)
		}
		args = append(args, "-e", key+"="+options.Environment[key])
	}
	args = append(args, "--")
	args = append(args, options.Command...)
	output, err := c.output(ctx, nil, args...)
	if err != nil {
		return "", fmt.Errorf("create tmux session %s: %w", options.Name, err)
	}
	paneID := strings.TrimSpace(string(output))
	if paneID == "" {
		return "", fmt.Errorf("create tmux session %s: tmux returned an empty pane ID", options.Name)
	}
	return paneID, nil
}

func (c *Client) HasSession(ctx context.Context, target string) (bool, error) {
	if target == "" {
		return false, fmt.Errorf("tmux target is empty")
	}
	_, err := c.output(ctx, nil, "has-session", "-t", target)
	if err == nil {
		return true, nil
	}
	var commandErr *CommandError
	if errors.As(err, &commandErr) && commandErr.ExitCode == 1 {
		return false, nil
	}
	return false, err
}

func (c *Client) ListPanes(ctx context.Context) ([]Pane, error) {
	const format = "#{session_name}\t#{pane_id}\t#{pane_pid}\t#{pane_dead}\t#{pane_current_command}\t#{pane_current_path}"
	output, err := c.output(ctx, nil, "list-panes", "-a", "-F", format)
	if err != nil {
		if isMissingServer(err) {
			return []Pane{}, nil
		}
		return nil, fmt.Errorf("list tmux panes: %w", err)
	}
	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return []Pane{}, nil
	}
	lines := strings.Split(trimmed, "\n")
	panes := make([]Pane, 0, len(lines))
	for _, line := range lines {
		fields := strings.SplitN(line, "\t", 6)
		if len(fields) != 6 {
			return nil, fmt.Errorf("parse tmux pane record %q", line)
		}
		pid, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, fmt.Errorf("parse tmux pane PID %q: %w", fields[2], err)
		}
		panes = append(panes, Pane{
			Session:        fields[0],
			ID:             fields[1],
			PID:            pid,
			Dead:           fields[3] == "1",
			CurrentCommand: fields[4],
			CurrentPath:    fields[5],
		})
	}
	return panes, nil
}

func (c *Client) CapturePane(ctx context.Context, target string, start int) (string, error) {
	if target == "" {
		return "", fmt.Errorf("tmux target is empty")
	}
	output, err := c.output(ctx, nil, "capture-pane", "-p", "-J", "-S", strconv.Itoa(start), "-t", target)
	if err != nil {
		return "", fmt.Errorf("capture tmux pane %s: %w", target, err)
	}
	return string(output), nil
}

// CapturePaneRows preserves tmux's physical row boundaries. It is intended for
// cursor-sensitive composer detection; CapturePane joins wrapped rows for
// human-readable monitoring.
func (c *Client) CapturePaneRows(ctx context.Context, target string, rows int) (string, error) {
	if target == "" {
		return "", fmt.Errorf("tmux target is empty")
	}
	if rows < 0 {
		return "", fmt.Errorf("tmux row history must not be negative")
	}
	args := []string{"capture-pane", "-p", "-e"}
	if rows > 0 {
		args = append(args, "-S", strconv.Itoa(-rows))
	}
	args = append(args, "-t", target)
	output, err := c.output(ctx, nil, args...)
	if err != nil {
		return "", fmt.Errorf("capture tmux pane rows %s: %w", target, err)
	}
	return string(output), nil
}

func (c *Client) CursorPosition(ctx context.Context, target string) (int, int, error) {
	if target == "" {
		return 0, 0, fmt.Errorf("tmux target is empty")
	}
	output, err := c.output(ctx, nil, "display-message", "-p", "-t", target, "#{cursor_x} #{cursor_y}")
	if err != nil {
		return 0, 0, fmt.Errorf("read cursor position for tmux pane %s: %w", target, err)
	}
	fields := strings.Fields(string(output))
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("parse cursor position %q", strings.TrimSpace(string(output)))
	}
	x, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, fmt.Errorf("parse cursor x %q: %w", fields[0], err)
	}
	y, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, fmt.Errorf("parse cursor y %q: %w", fields[1], err)
	}
	return x, y, nil
}

// PasteAndSubmit delivers one message using a private tmux buffer, preserving
// newlines and requesting bracketed-paste mode before submitting with Tab.
func (c *Client) PasteAndSubmit(ctx context.Context, target, value string) error {
	if target == "" {
		return fmt.Errorf("tmux target is empty")
	}
	id, err := identity.New()
	if err != nil {
		return err
	}
	buffer := "codexmux-" + id
	loaded := false
	defer func() {
		if loaded {
			cleanupContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = c.output(cleanupContext, nil, "delete-buffer", "-b", buffer)
		}
	}()
	if _, err := c.output(ctx, strings.NewReader(value), "load-buffer", "-b", buffer, "-"); err != nil {
		return fmt.Errorf("load tmux delivery buffer: %w", err)
	}
	loaded = true
	if _, err := c.output(ctx, nil, "paste-buffer", "-r", "-p", "-d", "-b", buffer, "-t", target); err != nil {
		return fmt.Errorf("paste into tmux pane %s: %w", target, err)
	}
	loaded = false
	// Once text has been pasted, finish the submission even if the caller was
	// canceled between tmux commands; otherwise a bridge message could be left
	// as an indistinguishable user draft.
	submitContext, cancelSubmit := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelSubmit()
	if _, err := c.output(submitContext, nil, "send-keys", "-t", target, "Tab"); err != nil {
		return fmt.Errorf("submit tmux pane %s: %w", target, err)
	}
	return nil
}

func (c *Client) Attach(ctx context.Context, target string) error {
	return c.attach(ctx, target, false)
}

func (c *Client) AttachReadOnly(ctx context.Context, target string) error {
	return c.attach(ctx, target, true)
}

func (c *Client) attach(ctx context.Context, target string, readOnly bool) error {
	if target == "" {
		return fmt.Errorf("tmux target is empty")
	}
	args := c.baseArgs()
	args = append(args, "attach-session")
	if readOnly {
		args = append(args, "-r")
	}
	args = append(args, "-t", target)
	command := exec.CommandContext(ctx, c.binary, args...)
	command.Env = environmentWithoutTmux(os.Environ())
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		mode := ""
		if readOnly {
			mode = " read-only"
		}
		return fmt.Errorf("attach%s to tmux target %s: %w", mode, target, err)
	}
	return nil
}

func (o observer) ListPanes(ctx context.Context) ([]Pane, error) {
	return o.client.ListPanes(ctx)
}

func (o observer) CapturePane(ctx context.Context, target string, start int) (string, error) {
	return o.client.CapturePane(ctx, target, start)
}

func (o observer) CapturePaneRows(ctx context.Context, target string, start int) (string, error) {
	return o.client.CapturePaneRows(ctx, target, start)
}

func (o observer) CursorPosition(ctx context.Context, target string) (int, int, error) {
	return o.client.CursorPosition(ctx, target)
}

func (o observer) AttachReadOnly(ctx context.Context, target string) error {
	return o.client.AttachReadOnly(ctx, target)
}

type CommandError struct {
	Args     []string
	ExitCode int
	Stderr   string
}

func (e *CommandError) Error() string {
	if e.Stderr == "" {
		return fmt.Sprintf("tmux exited with code %d", e.ExitCode)
	}
	return fmt.Sprintf("tmux exited with code %d: %s", e.ExitCode, e.Stderr)
}

func (c *Client) output(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	allArgs := append(c.baseArgs(), args...)
	command := exec.CommandContext(ctx, c.binary, allArgs...)
	command.Stdin = stdin
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	exitCode := -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	stderrText := strings.TrimSpace(stderr.String())
	if stderrText == "" && exitCode == -1 {
		stderrText = err.Error()
	}
	return nil, &CommandError{
		Args:     append([]string(nil), args...),
		ExitCode: exitCode,
		Stderr:   stderrText,
	}
}

func (c *Client) baseArgs() []string { return []string{"-L", c.socket, "-f", "/dev/null"} }

func isMissingServer(err error) bool {
	var commandErr *CommandError
	return errors.As(err, &commandErr) &&
		(strings.Contains(commandErr.Stderr, "no server running") ||
			strings.Contains(commandErr.Stderr, "failed to connect to server") ||
			strings.Contains(commandErr.Stderr, "error connecting to"))
}

func environmentWithoutTmux(environment []string) []string {
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		key, _, _ := strings.Cut(entry, "=")
		if key == "TMUX" || key == "TMUX_PANE" {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
