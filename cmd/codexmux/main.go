package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"codexmux/internal/buildinfo"
	"codexmux/internal/command"
	"codexmux/internal/mcp"
	"codexmux/internal/monitor"
	"codexmux/internal/picker"
	"codexmux/internal/relay"
	"codexmux/internal/session"
	"codexmux/internal/state"
	"codexmux/internal/tmux"
)

const maxHumanMessageBytes = 1 << 20

type runtime struct {
	in  io.Reader
	out io.Writer
	err io.Writer
}

func main() {
	runtime := runtime{in: os.Stdin, out: os.Stdout, err: os.Stderr}
	app := command.App{
		Version: buildinfo.Version,
		Commit:  buildinfo.Commit,
		Out:     runtime.out,
		Err:     runtime.err,
		Handlers: command.Handlers{
			Launch:    runtime.launch,
			Resume:    runtime.resume,
			Attach:    runtime.attach,
			Monitor:   runtime.monitor,
			Send:      runtime.send,
			MCPServer: runtime.mcpServer,
			Supervise: runtime.supervise,
		},
	}
	os.Exit(app.Run(context.Background(), os.Args[1:]))
}

func (r runtime) launch(ctx context.Context, args []string) error {
	return r.launchMode(ctx, state.LaunchNew, "", args)
}

func (r runtime) resume(ctx context.Context, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("usage: codexmux resume [SESSION_ID]")
	}
	resumeID := ""
	if len(args) == 1 {
		resumeID = strings.TrimSpace(args[0])
		if resumeID == "" {
			return fmt.Errorf("resume session ID is empty")
		}
	}
	return r.launchMode(ctx, state.LaunchResume, resumeID, nil)
}

func (r runtime) launchMode(ctx context.Context, mode state.LaunchMode, resumeID string, codexArgs []string) error {
	store, err := state.Open()
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	client := tmux.Default()
	if err := reconcileManaged(ctx, store, client, newRelayService(store)); err != nil {
		return fmt.Errorf("finish stale-session maintenance: %w", err)
	}
	instance, err := session.Launch(ctx, session.LaunchOptions{
		Store:     store,
		Tmux:      client,
		Mode:      mode,
		ResumeID:  resumeID,
		CodexArgs: append([]string(nil), codexArgs...),
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Started %s (%s) in %s\n",
		monitor.SanitizeSummary(instance.Name),
		monitor.SanitizeSummary(shortID(instance.ID)),
		monitor.SanitizeSummary(instance.CWD),
	)
	if err := client.Attach(ctx, instance.TmuxSession); err != nil {
		return fmt.Errorf("attach to %s (it remains available through `codexmux attach`): %w", instance.Name, err)
	}
	return nil
}

func (r runtime) attach(ctx context.Context, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("usage: codexmux attach [INSTANCE]")
	}
	store, err := state.Open()
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	client := tmux.Default()
	if err := reconcileManaged(ctx, store, client, newRelayService(store)); err != nil {
		return err
	}
	ref := ""
	if len(args) == 1 {
		ref = strings.TrimSpace(args[0])
	}
	if ref == "" {
		ref, err = r.pickActive(ctx, store, "Attach to which instance?")
		if err != nil {
			return err
		}
	}
	return session.Attach(ctx, store, client, ref)
}

func (r runtime) monitor(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: codexmux monitor")
	}
	registry, err := monitor.OpenPassiveRegistry()
	if err != nil {
		return fmt.Errorf("open passive monitor registry: %w", err)
	}
	tmuxObserver := tmux.NewObserver(tmux.DefaultSocket)
	observer := monitor.NewFileObserver(registry, readOnlyPaneOpener{tmux: tmuxObserver})
	return monitor.Run(ctx, observer, r.in, r.out)
}

func (r runtime) send(ctx context.Context, args []string) error {
	store, err := state.Open()
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	service := newRelayService(store)
	if err := reconcileManaged(ctx, store, tmux.Default(), service); err != nil {
		return err
	}

	target := ""
	if len(args) > 0 {
		target = strings.TrimSpace(args[0])
	}
	if target == "" {
		target, err = r.pickRelayTarget(ctx, service, "Send to which instance?")
		if err != nil {
			return err
		}
	}

	body := ""
	if len(args) > 1 {
		body = strings.Join(args[1:], " ")
	} else {
		body, err = r.readMessage()
		if err != nil {
			return err
		}
	}
	message, err := service.SendHuman(ctx, target, body)
	if err != nil {
		return err
	}
	if message.Status == state.MessageFailed {
		return fmt.Errorf("message %s failed: %s", shortID(message.ID), message.Failure)
	}
	resolved, resolveErr := store.Get(message.ToID)
	if resolveErr == nil {
		target = resolved.Name
	}
	fmt.Fprintf(r.out, "Queued message %s for %s\n", shortID(message.ID), target)
	return nil
}

func (r runtime) mcpServer(ctx context.Context, args []string) error {
	instanceID, err := parseInstanceFlag(args)
	if err != nil {
		return err
	}
	store, err := state.Open()
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	service := newRelayService(store)
	backend := reconcilingBackend{store: store, tmux: tmux.Default(), relay: service}
	return mcp.ServeForInstance(ctx, r.in, r.out, backend, instanceID)
}

func (r runtime) supervise(ctx context.Context, args []string) error {
	instanceID, err := parseInstanceFlag(args)
	if err != nil {
		return err
	}
	store, err := state.Open()
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	service := newRelayService(store)
	superviseErr := session.Supervise(ctx, session.SupervisorOptions{
		Store:      store,
		InstanceID: instanceID,
		Background: func(backgroundContext context.Context, instance state.Instance) error {
			return service.RunTarget(backgroundContext, instance.ID, 500*time.Millisecond)
		},
		Stdin:  r.in,
		Stdout: r.out,
		Stderr: r.err,
	})
	_, failErr := service.FailQueued(context.Background(), instanceID, "target instance exited before delivery")
	if failErr != nil {
		failErr = fmt.Errorf("fail undelivered messages: %w", failErr)
	}
	return errors.Join(superviseErr, failErr)
}

func newRelayService(store *state.Store) *relay.Service {
	return relay.New(
		store,
		tmux.Default(),
		relay.FileLocker{Dir: store.Paths().LocksDir},
	)
}

func reconcileManaged(ctx context.Context, store *state.Store, client *tmux.Client, service *relay.Service) error {
	if _, err := session.Reconcile(ctx, store, client); err != nil {
		return fmt.Errorf("reconcile managed sessions: %w", err)
	}
	instances, err := store.List()
	if err != nil {
		return fmt.Errorf("list reconciled sessions: %w", err)
	}
	for _, instance := range instances {
		if instance.Status != state.StatusLost {
			continue
		}
		if _, err := service.FailQueued(ctx, instance.ID, "managed tmux session no longer exists"); err != nil {
			return fmt.Errorf("fail messages for lost instance %s: %w", instance.Name, err)
		}
	}
	return nil
}

type reconcilingBackend struct {
	store *state.Store
	tmux  *tmux.Client
	relay *relay.Service
}

func (backend reconcilingBackend) ListInstances(ctx context.Context, excludeID string) ([]state.Instance, error) {
	if err := reconcileManaged(ctx, backend.store, backend.tmux, backend.relay); err != nil {
		return nil, err
	}
	return backend.relay.ListInstances(ctx, excludeID)
}

func (backend reconcilingBackend) SendFrom(ctx context.Context, fromID, target, body string) (state.Message, error) {
	if err := reconcileManaged(ctx, backend.store, backend.tmux, backend.relay); err != nil {
		return state.Message{}, err
	}
	return backend.relay.SendFrom(ctx, fromID, target, body)
}

func (r runtime) pickActive(ctx context.Context, store *state.Store, title string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	instances, err := store.List()
	if err != nil {
		return "", fmt.Errorf("list managed instances: %w", err)
	}
	choices := make([]picker.Choice, 0, len(instances))
	for _, instance := range instances {
		if !instance.Active() {
			continue
		}
		choices = append(choices, instanceChoice(instance))
	}
	if len(choices) == 0 {
		return "", fmt.Errorf("no active managed instances")
	}
	return picker.Select(r.in, r.out, title, choices)
}

func (r runtime) pickRelayTarget(ctx context.Context, service *relay.Service, title string) (string, error) {
	instances, err := service.ListInstances(ctx, "")
	if err != nil {
		return "", err
	}
	choices := make([]picker.Choice, 0, len(instances))
	for _, instance := range instances {
		choices = append(choices, instanceChoice(instance))
	}
	if len(choices) == 0 {
		return "", fmt.Errorf("no active managed instances")
	}
	return picker.Select(r.in, r.out, title, choices)
}

func instanceChoice(instance state.Instance) picker.Choice {
	return picker.Choice{
		Value: instance.ID,
		Label: fmt.Sprintf("%s  %-8s  %s  %s",
			monitor.SanitizeSummary(instance.Name),
			monitor.SanitizeSummary(string(instance.Status)),
			monitor.SanitizeSummary(shortID(instance.ID)),
			monitor.SanitizeSummary(instance.CWD),
		),
	}
}

func (r runtime) readMessage() (string, error) {
	if file, ok := r.in.(*os.File); ok {
		if info, err := file.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(r.out, "Message: ")
			line, readErr := bufio.NewReader(file).ReadString('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return "", fmt.Errorf("read message: %w", readErr)
			}
			return strings.TrimSuffix(line, "\n"), nil
		}
	}
	limited := io.LimitReader(r.in, maxHumanMessageBytes+1)
	contents, err := io.ReadAll(limited)
	if err != nil {
		return "", fmt.Errorf("read message from stdin: %w", err)
	}
	if len(contents) > maxHumanMessageBytes {
		return "", fmt.Errorf("message exceeds %d bytes", maxHumanMessageBytes)
	}
	return string(contents), nil
}

func parseInstanceFlag(args []string) (string, error) {
	if len(args) != 2 || args[0] != "--instance" || strings.TrimSpace(args[1]) == "" {
		return "", fmt.Errorf("internal command requires --instance ID")
	}
	return strings.TrimSpace(args[1]), nil
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

type readOnlyPaneOpener struct {
	tmux tmux.Observer
}

func (opener readOnlyPaneOpener) LiveSessions(ctx context.Context) (map[string]struct{}, error) {
	if opener.tmux == nil {
		return nil, monitor.ErrReadOnlyPaneUnavailable
	}
	panes, err := opener.tmux.ListPanes(ctx)
	if err != nil {
		return nil, err
	}
	sessions := make(map[string]struct{}, len(panes))
	for _, pane := range panes {
		if !pane.Dead {
			sessions[pane.Session] = struct{}{}
		}
	}
	return sessions, nil
}

func (opener readOnlyPaneOpener) OpenReadOnlyPane(ctx context.Context, instance state.Instance) error {
	if opener.tmux == nil {
		return monitor.ErrReadOnlyPaneUnavailable
	}
	if !instance.Active() || instance.TmuxSession == "" {
		return fmt.Errorf("instance %s has no live pane", instance.Name)
	}
	return opener.tmux.AttachReadOnly(ctx, instance.TmuxSession)
}
