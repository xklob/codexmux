package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"codexmux/internal/state"
)

type BackgroundFunc func(context.Context, state.Instance) error

type SupervisorOptions struct {
	Store                  *state.Store
	InstanceID             string
	CodexmuxExecutable     string
	PollInterval           time.Duration
	ShutdownTimeout        time.Duration
	BackgroundRestartDelay time.Duration
	Background             BackgroundFunc
	Stdin                  io.Reader
	Stdout                 io.Writer
	Stderr                 io.Writer
	Signals                <-chan os.Signal
}

type ProcessExitError struct {
	Code int
	Err  error
}

func (e *ProcessExitError) Error() string {
	return fmt.Sprintf("Codex exited with code %d: %v", e.Code, e.Err)
}

func (e *ProcessExitError) Unwrap() error { return e.Err }

// Supervise runs one Codex process in the foreground of its managed tmux pane,
// updates durable lifecycle state, discovers rollout descriptors, and provides
// an optional background hook for the relay.
func Supervise(ctx context.Context, options SupervisorOptions) error {
	store, err := resolveStore(options.Store)
	if err != nil {
		return err
	}
	if options.InstanceID == "" {
		return fmt.Errorf("instance ID is empty")
	}
	instance, err := store.Get(options.InstanceID)
	if err != nil {
		return fmt.Errorf("load supervised instance: %w", err)
	}
	if instance.Status != state.StatusStarting || instance.PID != 0 {
		return fmt.Errorf("instance %s cannot start a second supervisor from status %s (pid %d)", instance.Name, instance.Status, instance.PID)
	}
	if instance.CodexExecutable == "" {
		err := fmt.Errorf("Codex executable is empty")
		_ = finalizeStartFailure(store, instance.ID, err)
		return err
	}
	childEnvironment := replaceEnvironment(os.Environ(), InstanceIDEnv, instance.ID)
	if environmentFile := os.Getenv(EnvironmentFileEnv); environmentFile != "" {
		snapshot, snapshotErr := loadEnvironmentSnapshot(store.Paths(), instance.ID, environmentFile)
		if snapshotErr != nil {
			_ = finalizeStartFailure(store, instance.ID, snapshotErr)
			return fmt.Errorf("load private launch snapshot: %w", snapshotErr)
		}
		instance.CodexArgs = append([]string(nil), snapshot.CodexArgs...)
		childEnvironment = append([]string(nil), snapshot.Environment...)
		childEnvironment = replaceEnvironment(childEnvironment, InstanceIDEnv, instance.ID)
		for _, key := range []string{"TERM", "TMUX", "TMUX_PANE"} {
			if value, exists := os.LookupEnv(key); exists {
				childEnvironment = replaceEnvironment(childEnvironment, key, value)
			}
		}
	}
	childEnvironment = replaceEnvironment(childEnvironment, "PWD", instance.CWD)
	detectedVersion := instance.CodexVersion
	if detectedVersion == "" {
		versionContext, cancelVersion := context.WithTimeout(context.Background(), 3*time.Second)
		version, versionErr := DetectCodexVersion(versionContext, instance.CodexExecutable)
		cancelVersion()
		if versionErr == nil {
			detectedVersion = version
		}
	}

	codexmuxExecutable := options.CodexmuxExecutable
	if codexmuxExecutable == "" {
		codexmuxExecutable, err = os.Executable()
		if err != nil {
			_ = finalizeStartFailure(store, instance.ID, err)
			return fmt.Errorf("resolve codexmux executable: %w", err)
		}
	}
	stdin := options.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	stdout := options.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := options.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	command := exec.Command(instance.CodexExecutable, BuildCodexArgs(instance, codexmuxExecutable)...)
	command.Dir = instance.CWD
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	command.Env = childEnvironment
	if err := command.Start(); err != nil {
		_ = finalizeStartFailure(store, instance.ID, err)
		return fmt.Errorf("start Codex: %w", err)
	}

	running, err := store.UpdateByID(instance.ID, func(current *state.Instance) error {
		current.PID = command.Process.Pid
		current.Status = state.StatusRunning
		current.EndedAt = nil
		current.ExitCode = nil
		if current.CodexVersion == "" && detectedVersion != "" {
			current.CodexVersion = detectedVersion
		}
		return nil
	})
	if err != nil {
		_ = command.Process.Signal(syscall.SIGTERM)
		_ = command.Wait()
		_ = finalizeStartFailure(store, instance.ID, fmt.Errorf("record running Codex process: %w", err))
		return fmt.Errorf("record running Codex process: %w", err)
	}
	_ = refreshDiscovery(store, instance.ID, command.Process.Pid)
	if refreshed, refreshErr := store.Get(instance.ID); refreshErr == nil {
		running = refreshed
	}

	runContext, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	var backgroundErrors chan error
	backgroundRunning := false
	startBackground := func() {
		backgroundRunning = true
		go func() { backgroundErrors <- options.Background(runContext, running) }()
	}
	if options.Background != nil {
		backgroundErrors = make(chan error, 1)
		startBackground()
	}
	backgroundRestartDelay := options.BackgroundRestartDelay
	if backgroundRestartDelay <= 0 {
		backgroundRestartDelay = time.Second
	}
	const maxBackgroundRestartDelay = 30 * time.Second
	if backgroundRestartDelay > maxBackgroundRestartDelay {
		backgroundRestartDelay = maxBackgroundRestartDelay
	}
	nextBackgroundRestartDelay := backgroundRestartDelay
	var backgroundRestartTimer *time.Timer
	var backgroundRestart <-chan time.Time

	signalChannel := options.Signals
	var ownedSignals chan os.Signal
	if signalChannel == nil {
		ownedSignals = make(chan os.Signal, 4)
		signal.Notify(ownedSignals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
		defer signal.Stop(ownedSignals)
		signalChannel = ownedSignals
	}

	pollInterval := options.PollInterval
	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}
	activePollInterval := pollInterval
	fastResumeDiscovery := running.Mode == state.LaunchResume && running.TokenBaseline == nil
	if fastResumeDiscovery && activePollInterval > 75*time.Millisecond {
		activePollInterval = 75 * time.Millisecond
	}
	ticker := time.NewTicker(activePollInterval)
	defer ticker.Stop()
	shutdownTimeout := options.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = 10 * time.Second
	}

	waitResult := make(chan error, 1)
	go func() { waitResult <- command.Wait() }()
	contextDone := ctx.Done()
	var shutdownTimer *time.Timer
	var shutdownDeadline <-chan time.Time
	requestStop := func(stopErr error, processSignal os.Signal) {
		if processSignal != nil {
			if signalErr := command.Process.Signal(processSignal); signalErr != nil && !errors.Is(signalErr, os.ErrProcessDone) {
				_ = recordRuntimeError(store, instance.ID, fmt.Errorf("forward %s: %w", processSignal, signalErr))
			}
		}
		if shutdownTimer == nil {
			shutdownTimer = time.NewTimer(shutdownTimeout)
			shutdownDeadline = shutdownTimer.C
		}
		if stopErr != nil {
			_ = recordRuntimeError(store, instance.ID, stopErr)
		}
	}

	var waitErr error
waitLoop:
	for {
		select {
		case waitErr = <-waitResult:
			break waitLoop
		case <-ticker.C:
			_ = refreshDiscovery(store, instance.ID, command.Process.Pid)
			if fastResumeDiscovery {
				if refreshed, refreshErr := store.Get(instance.ID); refreshErr == nil &&
					(refreshed.TokenBaseline != nil || refreshed.CodexSessionID != "") {
					fastResumeDiscovery = false
					if activePollInterval != pollInterval {
						ticker.Reset(pollInterval)
					}
				}
			}
		case backgroundErr := <-backgroundErrors:
			backgroundRunning = false
			if backgroundErr != nil && !errors.Is(backgroundErr, context.Canceled) {
				_ = recordRuntimeError(store, instance.ID, fmt.Errorf("background service: %w", backgroundErr))
				if runContext.Err() == nil {
					backgroundRestartTimer = time.NewTimer(nextBackgroundRestartDelay)
					backgroundRestart = backgroundRestartTimer.C
					if nextBackgroundRestartDelay < maxBackgroundRestartDelay {
						nextBackgroundRestartDelay *= 2
						if nextBackgroundRestartDelay > maxBackgroundRestartDelay {
							nextBackgroundRestartDelay = maxBackgroundRestartDelay
						}
					}
				}
			}
		case <-backgroundRestart:
			backgroundRestart = nil
			if runContext.Err() == nil {
				startBackground()
			}
		case received, open := <-signalChannel:
			if !open {
				signalChannel = nil
				continue
			}
			if received == syscall.SIGINT {
				// Terminal-generated SIGINT already reaches Codex because it shares
				// the foreground process group. Consuming it here keeps the
				// supervisor alive and avoids a duplicate interrupt.
				continue
			}
			requestStop(fmt.Errorf("supervisor received %s", received), received)
		case <-contextDone:
			requestStop(ctx.Err(), syscall.SIGTERM)
			contextDone = nil
		case <-shutdownDeadline:
			_ = command.Process.Kill()
			shutdownDeadline = nil
		}
	}
	if shutdownTimer != nil {
		shutdownTimer.Stop()
	}
	if backgroundRestartTimer != nil {
		backgroundRestartTimer.Stop()
	}
	backgroundRestart = nil
	cancelRun()
	if backgroundRunning {
		backgroundWait := 2 * time.Second
		if shutdownTimeout < backgroundWait {
			backgroundWait = shutdownTimeout
		}
		backgroundTimer := time.NewTimer(backgroundWait)
		select {
		case backgroundErr := <-backgroundErrors:
			if backgroundErr != nil && !errors.Is(backgroundErr, context.Canceled) {
				_ = recordRuntimeError(store, instance.ID, fmt.Errorf("background shutdown: %w", backgroundErr))
			}
		case <-backgroundTimer.C:
			_ = recordRuntimeError(store, instance.ID, fmt.Errorf("background shutdown exceeded %s", backgroundWait))
		}
		if !backgroundTimer.Stop() {
			select {
			case <-backgroundTimer.C:
			default:
			}
		}
	}
	_ = refreshDiscovery(store, instance.ID, command.Process.Pid)

	exitCode := command.ProcessState.ExitCode()
	status := state.StatusExited
	if exitCode != 0 || waitErr != nil {
		status = state.StatusFailed
	}
	_, updateErr := store.UpdateByID(instance.ID, func(current *state.Instance) error {
		now := time.Now().UTC()
		current.Status = status
		current.EndedAt = &now
		current.ExitCode = &exitCode
		if waitErr != nil {
			current.LastError = waitErr.Error()
		}
		return nil
	})
	if updateErr != nil {
		return errors.Join(waitErr, fmt.Errorf("record Codex exit: %w", updateErr))
	}
	if waitErr != nil {
		return &ProcessExitError{Code: exitCode, Err: waitErr}
	}
	return nil
}

func refreshDiscovery(store *state.Store, instanceID string, pid int) error {
	paths, err := DiscoverRollouts(pid)
	if err != nil || len(paths) == 0 {
		return err
	}
	snapshot, err := store.Get(instanceID)
	if err != nil {
		return err
	}
	rootPath := ""
	discoveredSessionID := ""
	discoveredCWD := ""
	if snapshot.CodexSessionID == "" || (snapshot.Mode == state.LaunchResume && snapshot.TokenBaseline == nil) {
		metadata := rootRolloutMetadata(paths)
		rootPath, discoveredSessionID, discoveredCWD = metadata.Path, metadata.ID, metadata.CWD
	}
	baseline := snapshot.TokenBaseline
	if baseline == nil && snapshot.Mode == state.LaunchResume && rootPath != "" {
		baseline = ReadTokenBaseline(rootPath)
	}
	mergedPaths := mergeRolloutPaths(snapshot.RolloutPaths, paths, rootPath)
	if slices.Equal(snapshot.RolloutPaths, mergedPaths) &&
		(discoveredSessionID == "" || snapshot.CodexSessionID == discoveredSessionID) &&
		maps.Equal(snapshot.TokenBaseline, baseline) {
		return nil
	}
	_, err = store.UpdateByID(instanceID, func(instance *state.Instance) error {
		instance.RolloutPaths = mergeRolloutPaths(instance.RolloutPaths, paths, rootPath)
		if discoveredSessionID != "" {
			instance.CodexSessionID = discoveredSessionID
		}
		if filepath.IsAbs(discoveredCWD) {
			instance.CWD = filepath.Clean(discoveredCWD)
		}
		if instance.TokenBaseline == nil && baseline != nil {
			instance.TokenBaseline = baseline
		}
		return nil
	})
	return err
}

func replaceEnvironment(environment []string, key, value string) []string {
	prefix := key + "="
	replaced := make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		replaced = append(replaced, entry)
	}
	return append(replaced, prefix+value)
}

func mergeRolloutPaths(existing, discovered []string, rootPath string) []string {
	merged := make([]string, 0, len(existing)+len(discovered))
	seen := make(map[string]struct{}, len(existing)+len(discovered))
	appendPath := func(path string) {
		if path == "" {
			return
		}
		if _, exists := seen[path]; exists {
			return
		}
		seen[path] = struct{}{}
		merged = append(merged, path)
	}
	appendPath(rootPath)
	for _, path := range existing {
		appendPath(path)
	}
	for _, path := range discovered {
		appendPath(path)
	}
	return merged
}

func finalizeStartFailure(store *state.Store, id string, startErr error) error {
	_, err := store.UpdateByID(id, func(instance *state.Instance) error {
		now := time.Now().UTC()
		instance.Status = state.StatusFailed
		instance.EndedAt = &now
		instance.LastError = startErr.Error()
		return nil
	})
	return err
}

func recordRuntimeError(store *state.Store, id string, runtimeErr error) error {
	_, err := store.UpdateByID(id, func(instance *state.Instance) error {
		instance.LastError = runtimeErr.Error()
		return nil
	})
	return err
}
