package relay

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"codexmux/internal/state"
)

var testNow = time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)

type fakeStore struct {
	mu                  sync.Mutex
	instances           map[string]state.Instance
	messages            map[string]state.Message
	exitOnCreate        string
	failDeliveredUpdate bool
}

type failingMessageStore struct{ *fakeStore }

func (s failingMessageStore) ListMessages(string, ...state.MessageStatus) ([]state.Message, error) {
	return nil, errors.New("persistent state read failure")
}

func newFakeStore(instances ...state.Instance) *fakeStore {
	store := &fakeStore{
		instances: make(map[string]state.Instance),
		messages:  make(map[string]state.Message),
	}
	for _, instance := range instances {
		store.instances[instance.ID] = instance
	}
	return store
}

func (s *fakeStore) List() ([]state.Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	instances := make([]state.Instance, 0, len(s.instances))
	for _, instance := range s.instances {
		instances = append(instances, instance)
	}
	return instances, nil
}

func (s *fakeStore) Get(ref string) (state.Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if instance, ok := s.instances[ref]; ok {
		return instance, nil
	}
	for _, instance := range s.instances {
		if instance.Name == ref {
			return instance, nil
		}
	}
	return state.Instance{}, errors.New("not found")
}

func (s *fakeStore) CreateMessage(message state.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.messages[message.ID]; exists {
		return errors.New("duplicate message")
	}
	s.messages[message.ID] = message
	if s.exitOnCreate != "" {
		instance := s.instances[s.exitOnCreate]
		instance.Status = state.StatusExited
		s.instances[s.exitOnCreate] = instance
	}
	return nil
}

func (s *fakeStore) ListMessages(toID string, statuses ...state.MessageStatus) ([]state.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	allowed := make(map[state.MessageStatus]bool, len(statuses))
	for _, status := range statuses {
		allowed[status] = true
	}
	var messages []state.Message
	for _, message := range s.messages {
		if message.ToID != toID {
			continue
		}
		if len(allowed) > 0 && !allowed[message.Status] {
			continue
		}
		messages = append(messages, message)
	}
	// Deliberately reverse storage order so relay owns the FIFO guarantee.
	sort.Slice(messages, func(i, j int) bool { return messages[i].ID > messages[j].ID })
	return messages, nil
}

func (s *fakeStore) UpdateMessage(message state.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.messages[message.ID]; !exists {
		return errors.New("message not found")
	}
	if message.Status == state.MessageDelivered && s.failDeliveredUpdate {
		return errors.New("simulated delivered-state write failure")
	}
	s.messages[message.ID] = message
	return nil
}

func (s *fakeStore) putMessage(message state.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages[message.ID] = message
}

func (s *fakeStore) message(id string) state.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.messages[id]
}

func (s *fakeStore) setStatus(id string, status state.InstanceStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	instance := s.instances[id]
	instance.Status = status
	s.instances[id] = instance
}

type fakeTerminal struct {
	mu       sync.Mutex
	screen   string
	screen2  string
	cursorX  int
	cursorY  int
	captures int
	pastes   []string
	targets  []string
	pasteErr error
}

func (t *fakeTerminal) CapturePaneRows(context.Context, string, int) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.captures++
	if t.captures > 1 && t.screen2 != "" {
		return t.screen2, nil
	}
	return t.screen, nil
}

func (t *fakeTerminal) CursorPosition(context.Context, string) (int, int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cursorX, t.cursorY, nil
}

func (t *fakeTerminal) PasteAndSubmit(_ context.Context, target, value string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pasteErr != nil {
		return t.pasteErr
	}
	t.targets = append(t.targets, target)
	t.pastes = append(t.pastes, value)
	return nil
}

func readyTerminal() *fakeTerminal {
	return &fakeTerminal{
		screen:  "history\n\n\x1b[1m›\x1b[0m \x1b[2mSummarize recent commits\x1b[0m\n\n? for shortcuts\n",
		cursorX: 2,
		cursorY: 2,
	}
}

func activeInstance(id, name string) state.Instance {
	return state.Instance{
		ID:           id,
		Name:         name,
		TmuxSession:  name,
		PaneID:       "%" + id,
		CWD:          "/tmp/" + name,
		Status:       state.StatusRunning,
		CodexVersion: "codex-cli 0.144.6",
	}
}

func queuedMessage(id, target, body string, created time.Time) state.Message {
	return state.Message{
		ID:        id,
		FromID:    "sender-id",
		FromName:  "codex-1",
		ToID:      target,
		Body:      body,
		Status:    state.MessageQueued,
		CreatedAt: created,
		UpdatedAt: created,
	}
}

func TestSanitizeBodyRemovesTerminalControls(t *testing.T) {
	input := "hello\x00\x1b[31m\r\nworld\t\u0085!"
	got := SanitizeBody(input)
	if got != "hello[31m\nworld\t!" {
		t.Fatalf("SanitizeBody() = %q", got)
	}
}

func TestSupportsCodexVersion(t *testing.T) {
	for _, version := range []string{"0.144.0", "codex-cli 0.144.6", "v0.144.12"} {
		if !SupportsCodexVersion(version) {
			t.Errorf("expected %q to be supported", version)
		}
	}
	for _, version := range []string{"", "0.144", "codex-cli 0.143.9", "codex-cli 0.145.0", "0.144.beta"} {
		if SupportsCodexVersion(version) {
			t.Errorf("expected %q to be unsupported", version)
		}
	}
}

func TestInspectComposerFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		screen  string
		x       int
		y       int
		expects ComposerState
	}{
		{"rotating ghost", "work\n\x1b[1m›\x1b[0m \x1b[2mSummarize recent commits\x1b[0m\nfooter\n", 2, 1, ComposerReady},
		{"filename ghost", "work\n\x1b[1m›\x1b[0m \x1b[2mWrite tests for @filename\x1b[0m\nfooter\n", 2, 1, ComposerReady},
		{"ghost with cursor moved", "work\n\x1b[1m›\x1b[0m \x1b[2mExplain this codebase\x1b[0m\nfooter\n", 8, 1, ComposerDraftPresent},
		{"partially normal ghost", "work\n\x1b[1m›\x1b[0m \x1b[2mExplain\x1b[0m this codebase\nfooter\n", 2, 1, ComposerDraftPresent},
		{"approval", "Would you like to run this?\n\x1b[1m›\x1b[0m 1. Yes, proceed (y)\nPress enter to confirm\n", 2, 1, ComposerNotRecognized},
		{"picker", "Select model\n\x1b[1m›\x1b[0m 1. gpt-5.4\n  2. other\n", 2, 1, ComposerNotRecognized},
		{"draft at start", "work\n\x1b[1m›\x1b[0m user draft\nfooter\n", 2, 1, ComposerDraftPresent},
		{"plain ghost fails closed", "work\n› Ask Codex to do anything\nfooter\n", 2, 1, ComposerDraftPresent},
		{"dim disabled prompt", "work\n\x1b[2m› Input disabled.\x1b[0m\nfooter\n", 2, 1, ComposerDraftPresent},
		{"remote image draft", "work\n  [Image #1]\n\x1b[1m›\x1b[0m \x1b[2mExplain this image\x1b[0m\nfooter\n", 2, 2, ComposerDraftPresent},
		{"modal elsewhere with ghost visible", "Would you like to run the following command?\ncommand details\n\x1b[1m›\x1b[0m \x1b[2mExplain this codebase\x1b[0m\n", 2, 2, ComposerNotRecognized},
		{"modal words in conversation", "› Would you like to run tests?\n\x1b[1m›\x1b[0m \x1b[2mExplain this codebase\x1b[0m\n", 2, 1, ComposerReady},
		{"bad cursor row", "\x1b[1m›\x1b[0m \x1b[2mExplain this codebase\x1b[0m\n", 2, 8, ComposerNotRecognized},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := InspectComposer(test.screen, test.x, test.y); got.State != test.expects {
				t.Fatalf("InspectComposer() state = %s, reason = %q", got.State, got.Reason)
			}
		})
	}
}

func TestSendFromPersistsSanitizedImmutableEnvelope(t *testing.T) {
	sender := activeInstance("sender-id", "codex-1")
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(sender, target)
	service := New(store, nil, nil,
		WithClock(func() time.Time { return testNow }),
		WithIDGenerator(func() (string, error) { return "message-id", nil }),
	)

	message, err := service.SendFrom(context.Background(), sender.ID, target.Name, "hello\x1b\x00\nthere")
	if err != nil {
		t.Fatal(err)
	}
	if message.ID != "message-id" || message.FromID != sender.ID || message.FromName != sender.Name || message.ToID != target.ID {
		t.Fatalf("unexpected envelope: %+v", message)
	}
	if message.Body != "hello\nthere" || message.Status != state.MessageQueued {
		t.Fatalf("unexpected message body/status: %+v", message)
	}
	if !message.CreatedAt.Equal(testNow) || !message.UpdatedAt.Equal(testNow) {
		t.Fatalf("unexpected timestamps: %+v", message)
	}
}

func TestSendHumanToExitedTargetPersistsFailure(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	target.Status = state.StatusExited
	store := newFakeStore(target)
	service := New(store, nil, nil,
		WithClock(func() time.Time { return testNow }),
		WithIDGenerator(func() (string, error) { return "failed-id", nil }),
	)
	message, err := service.SendHuman(context.Background(), target.Name, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if message.Status != state.MessageFailed || message.Failure != ErrTargetInactive.Error() {
		t.Fatalf("unexpected failed envelope: %+v", message)
	}
}

func TestSendClosesTargetExitRaceAfterEnqueue(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	store.exitOnCreate = target.ID
	service := New(store, nil, nil,
		WithClock(func() time.Time { return testNow }),
		WithIDGenerator(func() (string, error) { return "raced-id", nil }),
	)
	message, err := service.SendHuman(context.Background(), target.Name, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if message.Status != state.MessageFailed || message.Failure != ErrTargetInactive.Error() {
		t.Fatalf("race did not fail envelope: %+v", message)
	}
	if persisted := store.message(message.ID); persisted.Status != state.MessageFailed {
		t.Fatalf("race failure was not persisted: %+v", persisted)
	}
}

func TestSendRejectsEmptyAndSelfTarget(t *testing.T) {
	instance := activeInstance("same-id", "codex-1")
	service := New(newFakeStore(instance), nil, nil)
	if _, err := service.SendFrom(context.Background(), instance.ID, instance.ID, "hello"); !errors.Is(err, ErrSelfTarget) {
		t.Fatalf("expected ErrSelfTarget, got %v", err)
	}
	if _, err := service.SendHuman(context.Background(), instance.ID, "\x1b\x00"); !errors.Is(err, ErrEmptyMessage) {
		t.Fatalf("expected ErrEmptyMessage, got %v", err)
	}
}

func TestListInstancesReturnsActivePeersOnly(t *testing.T) {
	self := activeInstance("self", "codex-2")
	peer := activeInstance("peer", "codex-1")
	exited := activeInstance("old", "codex-3")
	exited.Status = state.StatusExited
	service := New(newFakeStore(self, peer, exited), nil, nil)
	instances, err := service.ListInstances(context.Background(), self.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 1 || instances[0].ID != peer.ID {
		t.Fatalf("unexpected peers: %+v", instances)
	}
}

func TestDeliverOneUsesFIFOAndMarksDelivered(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	store.putMessage(queuedMessage("z-newer", target.ID, "newer", testNow.Add(time.Second)))
	store.putMessage(queuedMessage("a-older", target.ID, "older", testNow))
	terminal := readyTerminal()
	service := New(store, terminal, nil, WithClock(func() time.Time { return testNow.Add(time.Minute) }))

	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryDelivered || result.Message == nil || result.Message.ID != "a-older" {
		t.Fatalf("unexpected delivery result: %+v", result)
	}
	if len(terminal.pastes) != 1 || terminal.targets[0] != target.PaneID {
		t.Fatalf("unexpected terminal calls: targets=%v pastes=%v", terminal.targets, terminal.pastes)
	}
	if terminal.pastes[0] != "[codexmux message a-older from codex-1 (sender-id)]\nolder" {
		t.Fatalf("unexpected pasted body: %q", terminal.pastes[0])
	}
	delivered := store.message("a-older")
	if delivered.Status != state.MessageDelivered || delivered.DeliveredAt == nil {
		t.Fatalf("message was not marked delivered: %+v", delivered)
	}
	if store.message("z-newer").Status != state.MessageQueued {
		t.Fatal("newer message should remain queued")
	}
}

func TestDeliverOneTransitionsWithRealStateStore(t *testing.T) {
	root := t.TempDir()
	store, err := state.OpenWithPaths(state.Paths{
		StateDir: root, RuntimeDir: filepath.Join(root, "runtime"), InstancesDir: filepath.Join(root, "instances"),
		MessagesDir: filepath.Join(root, "messages"), LocksDir: filepath.Join(root, "runtime", "locks"),
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := store.Create(activeInstance("target-id", "codex-2"))
	if err != nil {
		t.Fatal(err)
	}
	message := queuedMessage("message-id", target.ID, "body\x1b", testNow)
	if err := store.CreateMessage(message); err != nil {
		t.Fatal(err)
	}
	terminal := readyTerminal()
	service := New(store, terminal, FileLocker{Dir: store.Paths().LocksDir})
	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryDelivered || len(terminal.pastes) != 1 {
		t.Fatalf("real-store result=%+v pastes=%v", result, terminal.pastes)
	}
	if terminal.pastes[0] != "[codexmux message message-id from codex-1 (sender-id)]\nbody" {
		t.Fatalf("delivery was not sanitized independently: %q", terminal.pastes[0])
	}
	messages, err := store.ListMessages(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Status != state.MessageDelivered || messages[0].Body != "body\x1b" {
		t.Fatalf("real store transition changed immutable envelope: %+v", messages)
	}
}

func TestDeliverOneDefersUnsafeStates(t *testing.T) {
	tests := []struct {
		name     string
		version  string
		screen   string
		cursorX  int
		cursorY  int
		captures int
	}{
		{"unsupported version", "codex-cli 0.145.0", "\x1b[1m›\x1b[0m \x1b[2mExplain this codebase\x1b[0m\n", 2, 0, 0},
		{"approval", "codex-cli 0.144.6", "Would you like to run this?\n\x1b[1m›\x1b[0m 1. Yes, proceed\n", 2, 1, 2},
		{"picker", "codex-cli 0.144.6", "Select model\n\x1b[1m›\x1b[0m 1. gpt-5.4\n", 2, 1, 2},
		{"draft", "codex-cli 0.144.6", "\x1b[1m›\x1b[0m unfinished message\n", 2, 0, 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target := activeInstance("target-id", "codex-2")
			target.CodexVersion = test.version
			store := newFakeStore(target)
			store.putMessage(queuedMessage("message-id", target.ID, "body", testNow))
			terminal := &fakeTerminal{screen: test.screen, cursorX: test.cursorX, cursorY: test.cursorY}
			service := New(store, terminal, nil)
			result, err := service.DeliverOne(context.Background(), target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if result.Outcome != DeliveryDeferred || len(terminal.pastes) != 0 {
				t.Fatalf("unsafe state was not deferred: result=%+v pastes=%v", result, terminal.pastes)
			}
			if terminal.captures != test.captures {
				t.Fatalf("capture count = %d, want %d", terminal.captures, test.captures)
			}
			if store.message("message-id").Status != state.MessageQueued {
				t.Fatal("deferred message did not remain queued")
			}
		})
	}
}

func TestDeliverOneFailsAllQueuedWhenTargetExited(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	target.Status = state.StatusExited
	store := newFakeStore(target)
	store.putMessage(queuedMessage("one", target.ID, "one", testNow))
	claimed := queuedMessage("two", target.ID, "two", testNow.Add(time.Second))
	claimed.Status = state.MessageDelivering
	store.putMessage(claimed)
	service := New(store, readyTerminal(), nil)
	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryTargetExit || result.Failed != 2 {
		t.Fatalf("unexpected exit result: %+v", result)
	}
	if message := store.message("one"); message.Status != state.MessageFailed || message.Failure != ErrTargetInactive.Error() {
		t.Fatalf("queued message not failed: %+v", message)
	}
	if message := store.message("two"); message.Status != state.MessageFailed || message.Failure != uncertainFailure {
		t.Fatalf("claimed message not recovered safely: %+v", message)
	}
}

func TestDeliverOneMarksPasteFailureWithoutRetrying(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	store.putMessage(queuedMessage("message-id", target.ID, "body", testNow))
	terminal := readyTerminal()
	terminal.pasteErr = errors.New("pane disappeared\x1b")
	service := New(store, terminal, nil)
	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryFailed || result.Failed != 1 {
		t.Fatalf("unexpected failure result: %+v", result)
	}
	message := store.message("message-id")
	if message.Status != state.MessageFailed || message.Failure != "pane disappeared" {
		t.Fatalf("paste failure was not persisted safely: %+v", message)
	}
}

func TestDeliverOneRejectsControlOnlyPersistedBody(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	store.putMessage(queuedMessage("message-id", target.ID, "\x00\x1b", testNow))
	terminal := readyTerminal()
	service := New(store, terminal, nil)
	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryFailed || len(terminal.pastes) != 0 {
		t.Fatalf("unsafe persisted body result=%+v pastes=%v", result, terminal.pastes)
	}
	if message := store.message("message-id"); message.Status != state.MessageFailed {
		t.Fatalf("unsafe persisted message was not failed: %+v", message)
	}
}

func TestDeliverOneDefersWhenScreenChangesDuringInspection(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	store.putMessage(queuedMessage("message-id", target.ID, "body", testNow))
	terminal := readyTerminal()
	terminal.screen2 = "Would you like to run this?\n› 1. Yes, proceed\n"
	service := New(store, terminal, nil)
	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryDeferred || len(terminal.pastes) != 0 {
		t.Fatalf("changing screen result=%+v pastes=%v", result, terminal.pastes)
	}
	if message := store.message("message-id"); message.Status != state.MessageQueued {
		t.Fatalf("message did not remain queued: %+v", message)
	}
}

func TestDeliverOneRecoversInterruptedClaimWithoutPasting(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	message := queuedMessage("message-id", target.ID, "body", testNow)
	message.Status = state.MessageDelivering
	store.putMessage(message)
	terminal := readyTerminal()
	service := New(store, terminal, nil)
	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryFailed || result.Failed != 1 || len(terminal.pastes) != 0 {
		t.Fatalf("claim recovery result=%+v pastes=%v", result, terminal.pastes)
	}
	recovered := store.message(message.ID)
	if recovered.Status != state.MessageFailed || recovered.Failure != uncertainFailure {
		t.Fatalf("claim was not recovered as failed: %+v", recovered)
	}
	result, err = service.DeliverOne(context.Background(), target.ID)
	if err != nil || result.Outcome != DeliveryNone || len(terminal.pastes) != 0 {
		t.Fatalf("recovered claim was retried: result=%+v err=%v pastes=%v", result, err, terminal.pastes)
	}
}

func TestPostSubmitStateErrorFailsWithoutAutomaticRetry(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	store.failDeliveredUpdate = true
	store.putMessage(queuedMessage("message-id", target.ID, "body", testNow))
	terminal := readyTerminal()
	service := New(store, terminal, nil)
	result, err := service.DeliverOne(context.Background(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != DeliveryFailed || result.Failed != 1 || len(terminal.pastes) != 1 {
		t.Fatalf("post-submit failure result=%+v pastes=%v", result, terminal.pastes)
	}
	failed := store.message("message-id")
	if failed.Status != state.MessageFailed || !strings.Contains(failed.Failure, "outcome uncertain") {
		t.Fatalf("post-submit failure was not terminal: %+v", failed)
	}
	result, err = service.DeliverOne(context.Background(), target.ID)
	if err != nil || result.Outcome != DeliveryNone || len(terminal.pastes) != 1 {
		t.Fatalf("uncertain message was retried: result=%+v err=%v pastes=%v", result, err, terminal.pastes)
	}
}

func TestConcurrentDeliveryDoesNotDuplicateMessage(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := newFakeStore(target)
	store.putMessage(queuedMessage("message-id", target.ID, "body", testNow))
	terminal := readyTerminal()
	service := New(store, terminal, nil)

	var wg sync.WaitGroup
	results := make(chan DeliveryOutcome, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := service.DeliverOne(context.Background(), target.ID)
			if err != nil {
				t.Errorf("DeliverOne: %v", err)
				return
			}
			results <- result.Outcome
		}()
	}
	wg.Wait()
	close(results)
	counts := map[DeliveryOutcome]int{}
	for outcome := range results {
		counts[outcome]++
	}
	if counts[DeliveryDelivered] != 1 || counts[DeliveryNone] != 1 || len(terminal.pastes) != 1 {
		t.Fatalf("unexpected concurrent outcomes %v with %d pastes", counts, len(terminal.pastes))
	}
}

func TestFileLockerSerializesSeparateLockerValues(t *testing.T) {
	first := FileLocker{Dir: t.TempDir()}
	second := FileLocker{Dir: first.Dir}
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- first.WithTargetLock(context.Background(), "target", func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	err := second.WithTargetLock(ctx, "target", func() error {
		t.Fatal("second lock action ran while first lock was held")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lock error = %v, want deadline exceeded", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunTargetSurfacesPersistentDeliveryErrors(t *testing.T) {
	target := activeInstance("target-id", "codex-2")
	store := failingMessageStore{fakeStore: newFakeStore(target)}
	service := New(store, readyTerminal(), nil)
	err := service.RunTarget(context.Background(), target.ID, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "10 consecutive") || !strings.Contains(err.Error(), "persistent state read failure") {
		t.Fatalf("RunTarget error = %v", err)
	}
}
