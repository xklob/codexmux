package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codexmux/internal/state"
	"codexmux/internal/tmux"
)

func TestBuildCodexArgsNewAndResume(t *testing.T) {
	base := state.Instance{ID: "instance-id", Mode: state.LaunchNew, CodexArgs: []string{"--model", "gpt-test", "hello"}}
	got := BuildCodexArgs(base, "/tmp/codex mux")
	want := []string{
		"-c", `mcp_servers.codexmux_instanceid.command="/tmp/codex mux"`,
		"-c", `mcp_servers.codexmux_instanceid.args=["_mcp-server","--instance","instance-id"]`,
		"-c", `mcp_servers.codexmux_instanceid.enabled=true`,
		"--model", "gpt-test", "hello",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("new args = %#v, want %#v", got, want)
	}
	base.Mode = state.LaunchResume
	base.ResumeID = "session-id"
	base.CodexArgs = []string{"follow up"}
	got = BuildCodexArgs(base, "/tmp/codexmux")
	if len(got) < 9 || got[6] != "resume" || got[7] != "session-id" || got[8] != "follow up" {
		t.Fatalf("resume args = %#v", got)
	}
}

func TestLaunchEnvironmentRefreshesServerStateAndDropsOuterTmux(t *testing.T) {
	t.Setenv("CODEXMUX_TEST_PROVIDER_TOKEN", "current-token")
	t.Setenv("TMUX", "/tmp/outer,1,0")
	t.Setenv("TMUX_PANE", "%9")
	t.Setenv(InstanceIDEnv, "stale-instance")
	environment := launchEnvironment("new-instance", "/runtime/env/new-instance.json")
	if _, exists := environment["CODEXMUX_TEST_PROVIDER_TOKEN"]; exists {
		t.Fatalf("secret was exposed in tmux arguments: %#v", environment)
	}
	if _, exists := environment["TMUX"]; exists {
		t.Fatal("outer TMUX leaked into managed session")
	}
	if _, exists := environment["TMUX_PANE"]; exists {
		t.Fatal("outer TMUX_PANE leaked into managed session")
	}
	if environment[InstanceIDEnv] != "new-instance" {
		t.Fatalf("instance ID = %q", environment[InstanceIDEnv])
	}
	if environment[EnvironmentFileEnv] != "/runtime/env/new-instance.json" {
		t.Fatalf("environment snapshot path = %q", environment[EnvironmentFileEnv])
	}
}

func TestPrivateLaunchSnapshotIsMode0600OneShotAndCarriesRawArgs(t *testing.T) {
	store := newSessionStore(t)
	path, err := writeEnvironmentSnapshot(store.Paths(), "snapshot-instance", []string{
		"API_TOKEN=secret", "TMUX=/tmp/outer", "TERM=xterm", "PWD=/outer", InstanceIDEnv + "=stale",
	}, []string{"-c", "provider.api_key=secret", "private prompt"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode = %o", info.Mode().Perm())
	}
	snapshot, err := loadEnvironmentSnapshot(store.Paths(), "snapshot-instance", path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshot.CodexArgs, []string{"-c", "provider.api_key=secret", "private prompt"}) {
		t.Fatalf("snapshot args = %#v", snapshot.CodexArgs)
	}
	if !contains(snapshot.Environment, "API_TOKEN=secret") {
		t.Fatalf("snapshot environment = %#v", snapshot.Environment)
	}
	for _, forbidden := range []string{"TMUX=", "TERM=", "PWD=", InstanceIDEnv + "="} {
		for _, entry := range snapshot.Environment {
			if strings.HasPrefix(entry, forbidden) {
				t.Fatalf("snapshot retained managed runtime entry %q", entry)
			}
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot was not deleted after read: %v", err)
	}
}

func TestReadTokenBaselineAndSessionID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-07-21T00-00-00-019f8725-0e2b-7a10-a7bb-f59f570fb186.jsonl")
	contents := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"019f8725-0e2b-7a10-a7bb-f59f570fb186","session_id":"019f8725-0e2b-7a10-a7bb-f59f570fb186","thread_source":"user"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":10,"input_tokens":8}}}}`,
		`{"type":"future_record","payload":{"unknown":true}}`,
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":25,"input_tokens":20}}}}`,
		`{"partial":`,
	}, "\n")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	baseline := ReadTokenBaseline(path)
	if baseline["total_tokens"] != 25 || baseline["input_tokens"] != 20 {
		t.Fatalf("baseline = %#v", baseline)
	}
	if got := SessionIDFromRollout(path); got != "019f8725-0e2b-7a10-a7bb-f59f570fb186" {
		t.Fatalf("session ID = %q", got)
	}
}

func TestFindResumeRollout(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	id := "019f8725-0e2b-7a10-a7bb-f59f570fb186"
	directory := filepath.Join(root, "sessions", "2026", "07", "21")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "rollout-date-"+id+".jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := FindResumeRollout(id)
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("FindResumeRollout = %q, want %q", got, path)
	}
}

func TestRootRolloutUsesParentlessSessionMetadata(t *testing.T) {
	directory := t.TempDir()
	child := filepath.Join(directory, "rollout-child-019f8725-1111-7111-a111-111111111111.jsonl")
	root := filepath.Join(directory, "rollout-root-019f8725-2222-7222-a222-222222222222.jsonl")
	if err := os.WriteFile(child, []byte(`{"type":"session_meta","payload":{"id":"019f8725-1111-7111-a111-111111111111","session_id":"019f8725-2222-7222-a222-222222222222","parent_thread_id":"019f8725-2222-7222-a222-222222222222","thread_source":"subagent"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte(`{"type":"session_meta","payload":{"id":"019f8725-2222-7222-a222-222222222222","session_id":"019f8725-2222-7222-a222-222222222222","thread_source":"user"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rootPath, rootID := RootRollout([]string{child, root})
	if rootPath != root || rootID != "019f8725-2222-7222-a222-222222222222" {
		t.Fatalf("RootRollout = %q, %q", rootPath, rootID)
	}
	merged := mergeRolloutPaths([]string{child}, []string{root}, root)
	if !reflect.DeepEqual(merged, []string{root, child}) {
		t.Fatalf("merged rollouts = %#v", merged)
	}
}

func TestDiscoverRolloutsFindsOpenDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-now-019f8725-0e2b-7a10-a7bb-f59f570fb186.jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	paths, err := DiscoverRollouts(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if !contains(paths, path) {
		t.Fatalf("discovered %#v, want %s", paths, path)
	}
}

func TestSuperviseRecordsLifecycleAndCancelsBackground(t *testing.T) {
	store := newSessionStore(t)
	rollout := filepath.Join(t.TempDir(), "rollout-now-019f8725-0e2b-7a10-a7bb-f59f570fb186.jsonl")
	rolloutContents := `{"type":"session_meta","payload":{"id":"019f8725-0e2b-7a10-a7bb-f59f570fb186","session_id":"019f8725-0e2b-7a10-a7bb-f59f570fb186","thread_source":"user"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":10}}}}` + "\n"
	if err := os.WriteFile(rollout, []byte(rolloutContents), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_ROLLOUT", rollout)
	script := writeExecutable(t, `#!/bin/sh
exec 9<"$TEST_ROLLOUT"
sleep 0.2
exit 0
`)
	instance, err := store.Create(state.Instance{
		ID: "supervised", TmuxSession: "instance-supervised", CWD: t.TempDir(), Mode: state.LaunchNew,
		CodexExecutable: script, CodexVersion: "codex-cli 0.144.6", Status: state.StatusStarting, TokenBaseline: zeroTokenBaseline(),
	})
	if err != nil {
		t.Fatal(err)
	}
	environmentFile, err := writeEnvironmentSnapshot(store.Paths(), instance.ID, os.Environ(), []string{"private test prompt"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvironmentFileEnv, environmentFile)
	started := make(chan struct{})
	canceled := make(chan struct{})
	var output bytes.Buffer
	err = Supervise(context.Background(), SupervisorOptions{
		Store: instanceStore(store), InstanceID: instance.ID, CodexmuxExecutable: "/bin/true",
		PollInterval: 10 * time.Millisecond, Stdout: &output, Stderr: &output,
		Background: func(ctx context.Context, current state.Instance) error {
			close(started)
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	default:
		t.Fatal("background hook did not start")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("background hook was not canceled")
	}
	finished, err := store.Get(instance.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != state.StatusExited || finished.ExitCode == nil || *finished.ExitCode != 0 || finished.PID == 0 {
		t.Fatalf("finished lifecycle = %#v", finished)
	}
	if finished.CodexSessionID != "019f8725-0e2b-7a10-a7bb-f59f570fb186" || !contains(finished.RolloutPaths, rollout) {
		t.Fatalf("rollout discovery = %#v; output = %q", finished, output.String())
	}
	if len(finished.CodexArgs) != 0 {
		t.Fatalf("durable lifecycle leaked Codex args: %#v", finished.CodexArgs)
	}
	if _, err := os.Stat(environmentFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("supervisor did not consume launch snapshot: %v", err)
	}
}

func TestReconcileMarksMissingSessionsLostAfterStartingGrace(t *testing.T) {
	store := newSessionStore(t)
	now := time.Now().UTC()
	records := []state.Instance{
		{ID: "running-missing", TmuxSession: "missing", Status: state.StatusRunning, LaunchedAt: now.Add(-time.Hour)},
		{ID: "starting-old", TmuxSession: "old", Status: state.StatusStarting, LaunchedAt: now.Add(-time.Hour)},
		{ID: "starting-new", TmuxSession: "new", Status: state.StatusStarting, LaunchedAt: now},
		{ID: "running-present", TmuxSession: "present", Status: state.StatusRunning, LaunchedAt: now.Add(-time.Hour)},
	}
	for _, record := range records {
		if _, err := store.Create(record); err != nil {
			t.Fatal(err)
		}
	}
	checker := fakeSessionChecker{"present": true}
	changed, err := reconcileWithChecker(context.Background(), store, checker, now)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 2 {
		t.Fatalf("changed = %d, want 2", changed)
	}
	for _, id := range []string{"running-missing", "starting-old"} {
		instance, err := store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if instance.Status != state.StatusLost || instance.EndedAt == nil {
			t.Fatalf("%s was not marked lost: %#v", id, instance)
		}
	}
	for _, id := range []string{"starting-new", "running-present"} {
		instance, err := store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if !instance.Active() {
			t.Fatalf("%s should remain active: %#v", id, instance)
		}
	}
}

func TestSuperviseRecordsNonzeroExit(t *testing.T) {
	store := newSessionStore(t)
	script := writeExecutable(t, "#!/bin/sh\nexit 7\n")
	instance, err := store.Create(state.Instance{
		ID: "failed", TmuxSession: "instance-failed", CWD: t.TempDir(), Mode: state.LaunchNew,
		CodexExecutable: script, Status: state.StatusStarting,
	})
	if err != nil {
		t.Fatal(err)
	}
	err = Supervise(context.Background(), SupervisorOptions{Store: store, InstanceID: instance.ID, CodexmuxExecutable: "/bin/true"})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("Supervise error = %v, want exit code 7", err)
	}
	failed, err := store.Get(instance.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != state.StatusFailed || failed.ExitCode == nil || *failed.ExitCode != 7 {
		t.Fatalf("failed lifecycle = %#v", failed)
	}
}

func TestSuperviseRestartsFailedBackgroundHook(t *testing.T) {
	store := newSessionStore(t)
	script := writeExecutable(t, "#!/bin/sh\nsleep 0.2\nexit 0\n")
	instance, err := store.Create(state.Instance{
		ID: "background-restart", TmuxSession: "instance-background-restart", CWD: t.TempDir(), Mode: state.LaunchNew,
		CodexExecutable: script, CodexVersion: "codex-cli 0.144.6", Status: state.StatusStarting,
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	restarted := make(chan struct{})
	err = Supervise(context.Background(), SupervisorOptions{
		Store: instanceStore(store), InstanceID: instance.ID, CodexmuxExecutable: "/bin/true",
		BackgroundRestartDelay: 10 * time.Millisecond,
		Background: func(ctx context.Context, current state.Instance) error {
			if calls.Add(1) == 1 {
				return errors.New("temporary relay failure")
			}
			close(restarted)
			<-ctx.Done()
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-restarted:
	default:
		t.Fatalf("background hook ran %d time(s), want restart", calls.Load())
	}
	finished, err := store.Get(instance.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(finished.LastError, "temporary relay failure") {
		t.Fatalf("background failure was not recorded: %#v", finished)
	}
}

func TestResumeSupervisorUsesFastDiscoveryUntilBaseline(t *testing.T) {
	store := newSessionStore(t)
	rollout := filepath.Join(t.TempDir(), "rollout-resume-019f8725-0e2b-7a10-a7bb-f59f570fb186.jsonl")
	contents := `{"type":"session_meta","payload":{"id":"019f8725-0e2b-7a10-a7bb-f59f570fb186","session_id":"019f8725-0e2b-7a10-a7bb-f59f570fb186","thread_source":"user"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":321}}}}` + "\n"
	if err := os.WriteFile(rollout, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_ROLLOUT", rollout)
	script := writeExecutable(t, `#!/bin/sh
sleep 0.05
exec 9<"$TEST_ROLLOUT"
sleep 0.15
exit 0
`)
	instance, err := store.Create(state.Instance{
		ID: "resume-fast", TmuxSession: "instance-resume-fast", CWD: t.TempDir(), Mode: state.LaunchResume,
		CodexExecutable: script, CodexVersion: "codex-cli 0.144.6", Status: state.StatusStarting,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := Supervise(context.Background(), SupervisorOptions{
		Store: store, InstanceID: instance.ID, CodexmuxExecutable: "/bin/true", PollInterval: 500 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	finished, err := store.Get(instance.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.TokenBaseline["total_tokens"] != 321 || finished.CodexSessionID == "" {
		t.Fatalf("resume discovery missed baseline: %#v", finished)
	}
}

func TestSuperviseConsumesSIGINTWithoutStoppingSession(t *testing.T) {
	store := newSessionStore(t)
	script := writeExecutable(t, "#!/bin/sh\ntrap 'exit 9' INT\nsleep 0.2\nexit 0\n")
	instance, err := store.Create(state.Instance{
		ID: "interrupt", TmuxSession: "instance-interrupt", CWD: t.TempDir(), Mode: state.LaunchNew,
		CodexExecutable: script, CodexVersion: "codex-cli 0.144.6", Status: state.StatusStarting,
	})
	if err != nil {
		t.Fatal(err)
	}
	signals := make(chan os.Signal, 1)
	signals <- os.Interrupt
	if err := Supervise(context.Background(), SupervisorOptions{
		Store: store, InstanceID: instance.ID, CodexmuxExecutable: "/bin/true", Signals: signals,
	}); err != nil {
		t.Fatalf("SIGINT stopped supervisor: %v", err)
	}
	finished, err := store.Get(instance.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != state.StatusExited || finished.ExitCode == nil || *finished.ExitCode != 0 {
		t.Fatalf("SIGINT lifecycle = %#v", finished)
	}
}

func TestLaunchFailureLeavesFailedRecord(t *testing.T) {
	store := newSessionStore(t)
	codex := writeExecutable(t, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'codex-cli 0.144.6'; exit 0; fi\nexit 0\n")
	_, err := Launch(context.Background(), LaunchOptions{
		Store: store, Tmux: tmux.NewWithBinary("/bin/false", "unused"), CWD: t.TempDir(),
		CodexExecutable: codex, CodexmuxExecutable: "/bin/true", CodexArgs: []string{"private launch prompt"},
	})
	if err == nil {
		t.Fatal("Launch unexpectedly succeeded")
	}
	instances, listErr := store.List()
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(instances) != 1 || instances[0].Status != state.StatusFailed || instances[0].EndedAt == nil {
		t.Fatalf("launch records = %#v", instances)
	}
	if len(instances[0].CodexArgs) != 0 {
		t.Fatalf("durable record leaked Codex args: %#v", instances[0].CodexArgs)
	}
	durableJSON, readErr := os.ReadFile(filepath.Join(store.Paths().InstancesDir, instances[0].ID+".json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if bytes.Contains(durableJSON, []byte("private launch prompt")) {
		t.Fatal("durable instance JSON contains the private launch prompt")
	}
	envEntries, readErr := os.ReadDir(filepath.Join(store.Paths().RuntimeDir, "env"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	if len(envEntries) != 0 {
		t.Fatalf("failed launch left private snapshots: %#v", envEntries)
	}
}

func TestLaunchCreatesSessionOnIsolatedTmuxServer(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	store := newSessionStore(t)
	codex := writeExecutable(t, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'codex-cli 0.144.6'; exit 0; fi\nexit 0\n")
	marker := filepath.Join(t.TempDir(), "supervisor-environment")
	supervisorScript := fmt.Sprintf("#!/bin/sh\nif [ ! -r \"$CODEXMUX_ENV_FILE\" ]; then exit 3; fi\nprintf '%%s' \"$CODEXMUX_ENV_FILE\" > %s\nsleep 5\n", strconv.Quote(marker))
	supervisorCommand := writeExecutable(t, supervisorScript)
	socket := fmt.Sprintf("codexmux-session-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	client := tmux.New(socket)
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-L", socket, "-f", "/dev/null", "kill-server").Run()
	})
	instance, err := Launch(context.Background(), LaunchOptions{
		Store: store, Tmux: client, CWD: t.TempDir(), CodexExecutable: codex, CodexmuxExecutable: supervisorCommand,
	})
	if err != nil {
		t.Fatal(err)
	}
	if instance.Name != "codex-1" || instance.PaneID == "" || instance.Status != state.StatusStarting {
		t.Fatalf("launched instance = %#v", instance)
	}
	exists, err := client.HasSession(context.Background(), instance.TmuxSession)
	if err != nil || !exists {
		t.Fatalf("managed tmux session exists = %v, err = %v", exists, err)
	}
	var markerContents []byte
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		markerContents, err = os.ReadFile(marker)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("fake supervisor did not receive launch snapshot path: %v", err)
	}
	if string(markerContents) != environmentSnapshotPath(store.Paths(), instance.ID) {
		t.Fatalf("fake supervisor environment path = %q", markerContents)
	}
}

func newSessionStore(t *testing.T) *state.Store {
	t.Helper()
	root := t.TempDir()
	store, err := state.OpenWithPaths(state.Paths{
		StateDir: root, RuntimeDir: filepath.Join(root, "runtime"), InstancesDir: filepath.Join(root, "instances"),
		MessagesDir: filepath.Join(root, "messages"), LocksDir: filepath.Join(root, "runtime", "locks"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func instanceStore(store *state.Store) *state.Store { return store }

func writeExecutable(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

type fakeSessionChecker map[string]bool

func (f fakeSessionChecker) HasSession(_ context.Context, target string) (bool, error) {
	return f[target], nil
}
