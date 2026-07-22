package monitor

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"codexmux/internal/state"
)

type fakeRegistry struct {
	instances     []state.Instance
	messages      map[string][]state.Message
	listCalls     int
	messageCalls  int
	mutationCalls int
}

func (registry *fakeRegistry) List() ([]state.Instance, error) {
	registry.listCalls++
	return append([]state.Instance(nil), registry.instances...), nil
}

func (registry *fakeRegistry) ListMessages(toID string, statuses ...state.MessageStatus) ([]state.Message, error) {
	registry.messageCalls++
	allowed := make(map[state.MessageStatus]struct{}, len(statuses))
	for _, status := range statuses {
		allowed[status] = struct{}{}
	}
	var messages []state.Message
	for _, message := range registry.messages[toID] {
		if _, ok := allowed[message.Status]; ok {
			messages = append(messages, message)
		}
	}
	return messages, nil
}

// Save is deliberately outside RegistryReader. It proves the observer cannot
// reach a mutation even when the concrete fake happens to expose one.
func (registry *fakeRegistry) Save(state.Instance) error {
	registry.mutationCalls++
	return errors.New("mutation must not be called")
}

type fakePane struct {
	calls     int
	instances []state.Instance
	err       error
}

type fakeLivePane struct {
	fakePane
	live map[string]struct{}
}

func (pane *fakeLivePane) LiveSessions(context.Context) (map[string]struct{}, error) {
	return pane.live, nil
}

func (pane *fakePane) OpenReadOnlyPane(_ context.Context, instance state.Instance) error {
	pane.calls++
	pane.instances = append(pane.instances, instance)
	return pane.err
}

func TestObserverAggregatesPostBaselineTokensAndNestedAgents(t *testing.T) {
	now := time.Date(2026, 7, 21, 14, 0, 0, 0, time.UTC)
	registry := &fakeRegistry{
		instances: []state.Instance{{
			ID:             "instance-1",
			Name:           "codex-1",
			CWD:            "/workspace",
			Mode:           state.LaunchResume,
			CodexSessionID: "root-session",
			Status:         state.StatusRunning,
			LaunchedAt:     now.Add(-2 * time.Hour),
			UpdatedAt:      now,
			RolloutPaths: []string{
				"testdata/root-active.jsonl",
				"testdata/child-completed.jsonl",
				"testdata/child-interrupted.jsonl",
				"testdata/grandchild-active.jsonl",
			},
			TokenBaseline: map[string]int64{
				"total_tokens": 4000,
				"child-1":      800,
				"child-2":      500,
				"grandchild-1": 100,
			},
		}},
		messages: map[string][]state.Message{
			"instance-1": {
				{Status: state.MessageQueued},
				{Status: state.MessageDelivering},
				{Status: state.MessageFailed},
				{Status: state.MessageDelivered},
			},
		},
	}
	observer := NewFileObserver(registry, &fakePane{})
	snapshot, err := observer.Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Instances) != 1 {
		t.Fatalf("instances = %d", len(snapshot.Instances))
	}
	view := snapshot.Instances[0]
	if view.State != "working" || view.Uptime != 2*time.Hour {
		t.Fatalf("state/uptime = %q/%s", view.State, view.Uptime)
	}
	if view.Model != "gpt-current" || view.Effort != "high" {
		t.Fatalf("model/effort = %q/%q", view.Model, view.Effort)
	}
	if !view.Tokens.RunAvailable || view.Tokens.Run != 1650 || view.Tokens.RootRun != 1000 || view.Tokens.DescendantRun != 650 {
		t.Fatalf("run tokens = %#v", view.Tokens)
	}
	if !view.Tokens.LifetimeAvailable || view.Tokens.Lifetime != 5000 {
		t.Fatalf("lifetime tokens = %#v", view.Tokens)
	}
	if view.Agents.Active != 1 || view.Agents.Total != 3 {
		t.Fatalf("agents = %#v", view.Agents)
	}
	if count := view.Agents.ByModel["gpt-small"]; count.Active != 0 || count.Total != 2 {
		t.Fatalf("gpt-small agents = %#v", count)
	}
	if count := view.Agents.ByModel["gpt-tiny"]; count.Active != 1 || count.Total != 1 {
		t.Fatalf("gpt-tiny agents = %#v", count)
	}
	if view.QueuedMessages != 2 || view.FailedMessages != 1 {
		t.Fatalf("message counts = %d/%d", view.QueuedMessages, view.FailedMessages)
	}
	if registry.mutationCalls != 0 {
		t.Fatalf("observer invoked mutation %d times", registry.mutationCalls)
	}
}

func TestObserverHidesAggregateWhenDescendantBaselineMissing(t *testing.T) {
	now := time.Now()
	registry := &fakeRegistry{instances: []state.Instance{{
		ID:             "instance-1",
		Name:           "codex-1",
		Mode:           state.LaunchResume,
		CodexSessionID: "root-session",
		Status:         state.StatusRunning,
		LaunchedAt:     now.Add(-time.Minute),
		UpdatedAt:      now,
		RolloutPaths:   []string{"testdata/root-active.jsonl", "testdata/completed.jsonl"},
		TokenBaseline:  map[string]int64{"total_tokens": 4000},
	}}}
	snapshot, err := NewFileObserver(registry, nil).Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	view := snapshot.Instances[0]
	if view.Tokens.RunAvailable || view.Tokens.Run != 0 || view.Tokens.RootRun != 1000 || view.Tokens.DescendantRun != 0 {
		t.Fatalf("baseline-free descendant aggregate was exposed: %#v", view.Tokens)
	}
	if !containsSubstring(view.Warnings, "descendant token telemetry incomplete") {
		t.Fatalf("warnings = %#v", view.Warnings)
	}
}

func TestObserverHidesAggregateWhenPostLaunchChildRolloutMissing(t *testing.T) {
	now := time.Now()
	registry := &fakeRegistry{instances: []state.Instance{{
		ID: "missing-child", Name: "codex-1", Mode: state.LaunchResume, CodexSessionID: "root-session",
		Status: state.StatusRunning, LaunchedAt: now, UpdatedAt: now,
		RolloutPaths: []string{"testdata/root-active.jsonl"}, TokenBaseline: map[string]int64{"total_tokens": 4000},
	}}}
	snapshot, err := NewFileObserver(registry, nil).Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	view := snapshot.Instances[0]
	if view.Tokens.RunAvailable || !containsSubstring(view.Warnings, "descendant token telemetry incomplete") {
		t.Fatalf("missing post-launch child did not hide aggregate: %#v warnings=%#v", view.Tokens, view.Warnings)
	}
}

func TestObserverIgnoresMissingHistoricalChildAtResumeBaseline(t *testing.T) {
	now := time.Now()
	registry := &fakeRegistry{instances: []state.Instance{{
		ID: "historical-child", Name: "codex-1", Mode: state.LaunchResume, CodexSessionID: "root-session",
		Status: state.StatusRunning, LaunchedAt: now, UpdatedAt: now,
		RolloutPaths: []string{"testdata/root-active.jsonl"}, TokenBaseline: map[string]int64{"total_tokens": 5000},
	}}}
	snapshot, err := NewFileObserver(registry, nil).Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	view := snapshot.Instances[0]
	if !view.Tokens.RunAvailable || view.Tokens.Run != 0 {
		t.Fatalf("historical child affected resumed aggregate: %#v warnings=%#v", view.Tokens, view.Warnings)
	}
}

func TestObserverSubtractsExactParentSpawnBaseline(t *testing.T) {
	now := time.Now()
	registry := &fakeRegistry{instances: []state.Instance{{
		ID: "copy", Name: "codex-1", Mode: state.LaunchNew, CodexSessionID: "copy-root",
		Status: state.StatusRunning, LaunchedAt: now, UpdatedAt: now,
		RolloutPaths: []string{"testdata/copied-root.jsonl", "testdata/copied-child.jsonl"},
	}}}
	snapshot, err := NewFileObserver(registry, nil).Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	view := snapshot.Instances[0]
	if !view.Tokens.RunAvailable || view.Tokens.RootRun != 1100 || view.Tokens.DescendantRun != 250 || view.Tokens.Run != 1350 {
		t.Fatalf("copied-history tokens = %#v, warnings=%#v", view.Tokens, view.Warnings)
	}
	if view.Agents.Total != 1 {
		t.Fatalf("copied-history agents = %#v", view.Agents)
	}
}

func TestObserverRetentionSortAndReadOnlyCapabilities(t *testing.T) {
	now := time.Date(2026, 7, 21, 14, 0, 0, 0, time.UTC)
	recentEnd := now.Add(-6 * 24 * time.Hour)
	oldEnd := now.Add(-8 * 24 * time.Hour)
	registry := &fakeRegistry{instances: []state.Instance{
		{ID: "recent", Name: "codex-2", Status: state.StatusExited, LaunchedAt: recentEnd.Add(-time.Hour), UpdatedAt: recentEnd, EndedAt: &recentEnd},
		{ID: "old", Name: "codex-3", Status: state.StatusExited, LaunchedAt: oldEnd.Add(-time.Hour), UpdatedAt: oldEnd, EndedAt: &oldEnd},
		{ID: "active", Name: "codex-1", Status: state.StatusRunning, LaunchedAt: oldEnd, UpdatedAt: now},
	}}
	pane := &fakePane{}
	observer := NewFileObserver(registry, pane)
	snapshot, err := observer.Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Instances) != 2 || snapshot.Instances[0].Instance.ID != "active" || snapshot.Instances[1].Instance.ID != "recent" {
		t.Fatalf("retained/sorted IDs = %#v", snapshot.Instances)
	}
	if registry.listCalls != 1 || registry.messageCalls != 2 || registry.mutationCalls != 0 || pane.calls != 0 {
		t.Fatalf("unexpected calls: list=%d messages=%d mutations=%d pane=%d", registry.listCalls, registry.messageCalls, registry.mutationCalls, pane.calls)
	}
	if err := observer.OpenReadOnlyPane(context.Background(), snapshot.Instances[0].Instance); err != nil {
		t.Fatal(err)
	}
	if pane.calls != 1 || registry.mutationCalls != 0 {
		t.Fatalf("pane/mutation calls = %d/%d", pane.calls, registry.mutationCalls)
	}

	observerType := reflect.TypeOf((*Observer)(nil)).Elem()
	if observerType.NumMethod() != 2 || observerType.Method(0).Name != "OpenReadOnlyPane" || observerType.Method(1).Name != "Snapshot" {
		t.Fatalf("Observer capability surface changed: %v", observerType)
	}
	registryType := reflect.TypeOf((*RegistryReader)(nil)).Elem()
	if registryType.NumMethod() != 2 {
		t.Fatalf("RegistryReader has %d methods", registryType.NumMethod())
	}
}

func TestObserverUnsupportedVersionUsesUnavailableFields(t *testing.T) {
	now := time.Now()
	registry := &fakeRegistry{instances: []state.Instance{{
		ID: "future", Name: "codex-1", Mode: state.LaunchNew, Status: state.StatusRunning,
		LaunchedAt: now, UpdatedAt: now, RolloutPaths: []string{"testdata/unsupported.jsonl"},
	}}}
	snapshot, err := NewFileObserver(registry, nil).Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	view := snapshot.Instances[0]
	if view.Model != Unavailable || view.Effort != Unavailable || view.Current != Unavailable || view.Tokens.RunAvailable {
		t.Fatalf("unsupported view guessed fields: %#v", view)
	}
	if !containsSubstring(view.Warnings, "unsupported Codex rollout version") {
		t.Fatalf("warnings = %#v", view.Warnings)
	}
}

func TestObserverPassivelyOverlaysMissingTmuxSessionAsLost(t *testing.T) {
	now := time.Now()
	registry := &fakeRegistry{instances: []state.Instance{
		{ID: "live", Name: "codex-1", TmuxSession: "instance-live", Status: state.StatusRunning, LaunchedAt: now, UpdatedAt: now},
		{ID: "missing", Name: "codex-2", TmuxSession: "instance-missing", Status: state.StatusRunning, LaunchedAt: now, UpdatedAt: now},
		{ID: "starting", Name: "codex-3", TmuxSession: "instance-starting", Status: state.StatusStarting, LaunchedAt: now, UpdatedAt: now},
	}}
	pane := &fakeLivePane{live: map[string]struct{}{"instance-live": {}}}
	snapshot, err := NewFileObserver(registry, pane).Snapshot(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	states := make(map[string]string)
	for _, instance := range snapshot.Instances {
		states[instance.Instance.ID] = instance.State
	}
	if states["live"] == "lost" || states["missing"] != "lost" {
		t.Fatalf("passive liveness states = %#v", states)
	}
	if states["starting"] == "lost" {
		t.Fatalf("recent starting record was overlaid lost: %#v", states)
	}
	if registry.mutationCalls != 0 {
		t.Fatalf("passive overlay mutated registry %d times", registry.mutationCalls)
	}
}

func containsSubstring(values []string, needle string) bool {
	for _, value := range values {
		if strings.Contains(value, needle) {
			return true
		}
	}
	return false
}
