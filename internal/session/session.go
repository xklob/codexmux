package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"codexmux/internal/identity"
	"codexmux/internal/state"
	"codexmux/internal/tmux"
)

const (
	SupervisorSubcommand = "_supervise"
	MCPSubcommand        = "_mcp-server"
	InstanceIDEnv        = "CODEXMUX_INSTANCE_ID"
	EnvironmentFileEnv   = "CODEXMUX_ENV_FILE"
	startingGrace        = 30 * time.Second
)

type LaunchOptions struct {
	Store              *state.Store
	Tmux               *tmux.Client
	CWD                string
	Mode               state.LaunchMode
	ResumeID           string
	CodexArgs          []string
	CodexExecutable    string
	CodexmuxExecutable string
}

// Launch creates the durable starting record and a detached tmux session. The
// caller normally follows it with Attach; terminal disconnection does not stop
// the supervisor running in tmux.
func Launch(ctx context.Context, options LaunchOptions) (state.Instance, error) {
	store, err := resolveStore(options.Store)
	if err != nil {
		return state.Instance{}, err
	}
	client := options.Tmux
	if client == nil {
		client = tmux.Default()
	}
	if _, err := store.Prune(); err != nil {
		return state.Instance{}, fmt.Errorf("prune expired state: %w", err)
	}
	if _, err := Reconcile(ctx, store, client); err != nil {
		return state.Instance{}, fmt.Errorf("reconcile managed sessions: %w", err)
	}

	cwd := options.CWD
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return state.Instance{}, fmt.Errorf("resolve working directory: %w", err)
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return state.Instance{}, fmt.Errorf("resolve working directory %s: %w", cwd, err)
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return state.Instance{}, fmt.Errorf("inspect working directory %s: %w", cwd, err)
	}
	if !info.IsDir() {
		return state.Instance{}, fmt.Errorf("working directory %s is not a directory", cwd)
	}

	mode := options.Mode
	if mode == "" {
		mode = state.LaunchNew
	}
	if mode != state.LaunchNew && mode != state.LaunchResume {
		return state.Instance{}, fmt.Errorf("unsupported launch mode %q", mode)
	}
	if mode == state.LaunchNew && options.ResumeID != "" {
		return state.Instance{}, fmt.Errorf("resume ID requires resume launch mode")
	}

	codexExecutable, err := resolveExecutable(options.CodexExecutable, "codex")
	if err != nil {
		return state.Instance{}, err
	}
	codexmuxExecutable := options.CodexmuxExecutable
	if codexmuxExecutable == "" {
		codexmuxExecutable, err = os.Executable()
		if err != nil {
			return state.Instance{}, fmt.Errorf("resolve codexmux executable: %w", err)
		}
	}
	codexmuxExecutable, err = resolveExecutable(codexmuxExecutable, "")
	if err != nil {
		return state.Instance{}, fmt.Errorf("resolve codexmux executable: %w", err)
	}

	id, err := identity.New()
	if err != nil {
		return state.Instance{}, err
	}
	versionContext, cancelVersion := context.WithTimeout(ctx, 3*time.Second)
	version, versionErr := DetectCodexVersion(versionContext, codexExecutable)
	cancelVersion()
	instance := state.Instance{
		ID:          id,
		TmuxSession: "instance-" + id,
		CWD:         cwd,
		Mode:        mode,
		ResumeID:    options.ResumeID,
		// Raw Codex arguments may contain the initial prompt or secret config
		// overrides. They live only in the one-shot private launch snapshot.
		CodexArgs:       nil,
		CodexExecutable: codexExecutable,
		CodexVersion:    version,
		Status:          state.StatusStarting,
	}
	if mode == state.LaunchNew {
		instance.TokenBaseline = zeroTokenBaseline()
	}
	if versionErr != nil {
		instance.LastError = versionErr.Error()
	}
	if mode == state.LaunchResume && options.ResumeID != "" {
		if path, findErr := FindResumeRollout(options.ResumeID); findErr == nil && path != "" {
			instance.TokenBaseline = ReadTokenBaseline(path)
		}
	}
	instance, err = store.Create(instance)
	if err != nil {
		return state.Instance{}, fmt.Errorf("create instance state: %w", err)
	}
	environmentFile, err := writeEnvironmentSnapshot(store.Paths(), instance.ID, os.Environ(), options.CodexArgs)
	if err != nil {
		markErr := markLaunchFailed(store, instance.ID, err)
		if markErr != nil {
			return state.Instance{}, errors.Join(err, markErr)
		}
		return state.Instance{}, fmt.Errorf("snapshot launch environment: %w", err)
	}

	command := []string{codexmuxExecutable, SupervisorSubcommand, "--instance", instance.ID}
	paneID, err := client.NewSession(ctx, tmux.NewSessionOptions{
		Name:        instance.TmuxSession,
		CWD:         cwd,
		Command:     command,
		Environment: launchEnvironment(instance.ID, environmentFile),
	})
	if err != nil {
		_ = os.Remove(environmentFile)
		markErr := markLaunchFailed(store, instance.ID, err)
		if markErr != nil {
			return state.Instance{}, errors.Join(err, markErr)
		}
		return state.Instance{}, err
	}
	instance, err = store.UpdateByID(instance.ID, func(current *state.Instance) error {
		current.PaneID = paneID
		return nil
	})
	if err != nil {
		return state.Instance{}, fmt.Errorf("record tmux pane %s: %w", paneID, err)
	}
	return instance, nil
}

type sessionChecker interface {
	HasSession(context.Context, string) (bool, error)
}

// Reconcile marks active records whose private tmux sessions disappeared as
// lost. Very recent starting records receive a grace period so concurrent
// launchers cannot invalidate the record before new-session completes.
func Reconcile(ctx context.Context, store *state.Store, client *tmux.Client) (int, error) {
	resolvedStore, err := resolveStore(store)
	if err != nil {
		return 0, err
	}
	if client == nil {
		client = tmux.Default()
	}
	return reconcileWithChecker(ctx, resolvedStore, client, time.Now().UTC())
}

func reconcileWithChecker(ctx context.Context, store *state.Store, checker sessionChecker, now time.Time) (int, error) {
	instances, err := store.List()
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, instance := range instances {
		if !instance.Active() {
			continue
		}
		if instance.Status == state.StatusStarting && now.Sub(instance.LaunchedAt) < startingGrace {
			continue
		}
		exists, err := checker.HasSession(ctx, instance.TmuxSession)
		if err != nil {
			return changed, fmt.Errorf("inspect tmux session %s: %w", instance.TmuxSession, err)
		}
		if exists {
			continue
		}
		marked := false
		_, err = store.UpdateByID(instance.ID, func(current *state.Instance) error {
			if !current.Active() {
				return nil
			}
			if current.Status == state.StatusStarting && now.Sub(current.LaunchedAt) < startingGrace {
				return nil
			}
			ended := now
			current.Status = state.StatusLost
			current.EndedAt = &ended
			current.LastError = "managed tmux session no longer exists"
			marked = true
			return nil
		})
		if err != nil {
			return changed, fmt.Errorf("mark instance %s lost: %w", instance.Name, err)
		}
		if marked {
			_ = os.Remove(environmentSnapshotPath(store.Paths(), instance.ID))
			changed++
		}
	}
	return changed, nil
}

func Attach(ctx context.Context, store *state.Store, client *tmux.Client, ref string) error {
	resolvedStore, err := resolveStore(store)
	if err != nil {
		return err
	}
	if client == nil {
		client = tmux.Default()
	}
	instance, err := resolvedStore.Get(ref)
	if err != nil {
		return err
	}
	if !instance.Active() {
		return fmt.Errorf("instance %s is %s and cannot be attached", instance.Name, instance.Status)
	}
	exists, err := client.HasSession(ctx, instance.TmuxSession)
	if err != nil {
		return fmt.Errorf("inspect tmux session for %s: %w", instance.Name, err)
	}
	if !exists {
		return fmt.Errorf("tmux session for %s no longer exists", instance.Name)
	}
	return client.Attach(ctx, instance.TmuxSession)
}

func AttachReadOnly(ctx context.Context, store *state.Store, client *tmux.Client, ref string) error {
	resolvedStore, err := resolveStore(store)
	if err != nil {
		return err
	}
	if client == nil {
		client = tmux.Default()
	}
	instance, err := resolvedStore.Get(ref)
	if err != nil {
		return err
	}
	if !instance.Active() {
		return fmt.Errorf("instance %s is %s and has no live pane", instance.Name, instance.Status)
	}
	return client.AttachReadOnly(ctx, instance.TmuxSession)
}

// BuildCodexArgs injects the codexmux MCP server into only this Codex process.
// The user's global Codex configuration is never modified.
func BuildCodexArgs(instance state.Instance, codexmuxExecutable string) []string {
	commandValue, _ := json.Marshal(codexmuxExecutable)
	mcpArgsValue, _ := json.Marshal([]string{MCPSubcommand, "--instance", instance.ID})
	serverKey := "mcp_servers." + mcpServerName(instance.ID)
	args := []string{
		"-c", serverKey + ".command=" + string(commandValue),
		"-c", serverKey + ".args=" + string(mcpArgsValue),
		"-c", serverKey + ".enabled=true",
	}
	if instance.Mode == state.LaunchResume {
		args = append(args, "resume")
		if instance.ResumeID != "" {
			args = append(args, instance.ResumeID)
		}
	}
	args = append(args, instance.CodexArgs...)
	return args
}

func mcpServerName(instanceID string) string {
	var suffix strings.Builder
	for _, character := range instanceID {
		switch {
		case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9':
			suffix.WriteRune(character)
		}
	}
	return "codexmux_" + suffix.String()
}

func DetectCodexVersion(ctx context.Context, executable string) (string, error) {
	command := exec.CommandContext(ctx, executable, "--version")
	output, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("detect Codex version: %w", err)
	}
	version := strings.TrimSpace(string(output))
	if version == "" {
		return "", fmt.Errorf("detect Codex version: empty output")
	}
	return version, nil
}

func resolveStore(store *state.Store) (*state.Store, error) {
	if store != nil {
		return store, nil
	}
	opened, err := state.Open()
	if err != nil {
		return nil, fmt.Errorf("open state store: %w", err)
	}
	return opened, nil
}

func resolveExecutable(candidate, fallback string) (string, error) {
	if candidate == "" {
		candidate = fallback
	}
	if candidate == "" {
		return "", fmt.Errorf("executable is empty")
	}
	resolved, err := exec.LookPath(candidate)
	if err != nil {
		return "", fmt.Errorf("find executable %q: %w", candidate, err)
	}
	if filepath.IsAbs(resolved) {
		return filepath.Clean(resolved), nil
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve executable %q: %w", candidate, err)
	}
	return resolved, nil
}

func launchEnvironment(instanceID, environmentFile string) map[string]string {
	environment := map[string]string{
		InstanceIDEnv:      instanceID,
		EnvironmentFileEnv: environmentFile,
	}
	// These non-secret bootstrap values let the hidden supervisor reopen the
	// same state store even when the long-lived tmux server has stale state.
	for _, key := range []string{"HOME", "PATH", "SHELL", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "CODEX_HOME", "TMPDIR"} {
		if value, exists := os.LookupEnv(key); exists {
			environment[key] = value
		}
	}
	return environment
}

func markLaunchFailed(store *state.Store, id string, launchErr error) error {
	_, err := store.UpdateByID(id, func(instance *state.Instance) error {
		now := time.Now().UTC()
		instance.Status = state.StatusFailed
		instance.EndedAt = &now
		instance.LastError = launchErr.Error()
		return nil
	})
	if err != nil {
		return fmt.Errorf("record failed launch: %w", err)
	}
	return nil
}
