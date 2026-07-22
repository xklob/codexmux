package monitor

import (
	"context"
	"strings"
	"testing"
	"time"

	"codexmux/internal/state"
)

type inertObserver struct{ paneCalls int }

func (observer *inertObserver) Snapshot(context.Context, time.Time) (Snapshot, error) {
	return Snapshot{}, nil
}

func (observer *inertObserver) OpenReadOnlyPane(context.Context, state.Instance) error {
	observer.paneCalls++
	return nil
}

func TestResponsiveTableAndDetailRendering(t *testing.T) {
	observer := &inertObserver{}
	model := newDashboardModel(context.Background(), observer)
	model.snapshot = Snapshot{Instances: []InstanceView{{
		Instance: state.Instance{ID: "id-1", Name: "codex-1", CWD: "/workspace/project", Status: state.StatusRunning},
		State:    "working", Uptime: 90 * time.Minute, Model: "gpt-current", Effort: "high",
		Tokens:  TokenView{Run: 12345, RunAvailable: true, RootRun: 10000, DescendantRun: 2345, Lifetime: 40000, LifetimeAvailable: true},
		Agents:  AgentView{Active: 1, Total: 2, ByModel: map[string]AgentModelCount{"gpt-small": {Active: 1, Total: 2}}},
		Current: "Checking a deterministic result", ResultExcerpt: "Prior work finished.",
	}}}
	model.keepValidSelection()
	model.width = 120
	wide := model.tableView()
	for _, header := range []string{"NAME", "STATE", "CWD", "UP", "MODEL", "TOKENS", "AGENTS", "NOW"} {
		if !strings.Contains(wide, header) {
			t.Fatalf("wide table missing %q:\n%s", header, wide)
		}
	}
	model.width = 60
	narrow := model.tableView()
	if strings.Contains(narrow, "CWD") || strings.Contains(narrow, "MODEL") || strings.Contains(narrow, "TOKENS") {
		t.Fatalf("narrow table did not reduce columns:\n%s", narrow)
	}
	if !strings.Contains(narrow, "NAME") || !strings.Contains(narrow, "NOW") {
		t.Fatalf("narrow table missing essential columns:\n%s", narrow)
	}
	model.detail = true
	detail := model.detailView()
	for _, value := range []string{"detail, read-only", "since launch 12.3k", "1 active / 2 total", "Prior work finished."} {
		if !strings.Contains(detail, value) {
			t.Fatalf("detail missing %q:\n%s", value, detail)
		}
	}
}

func TestObserverExecOnlyOpensReadOnlyPane(t *testing.T) {
	observer := &inertObserver{}
	command := &observerExec{ctx: context.Background(), observer: observer, instance: state.Instance{ID: "id-1"}}
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
	if observer.paneCalls != 1 {
		t.Fatalf("pane calls = %d", observer.paneCalls)
	}
}

func TestViewsSanitizeRegistryMetadata(t *testing.T) {
	model := newDashboardModel(context.Background(), &inertObserver{})
	model.snapshot = Snapshot{Instances: []InstanceView{{
		Instance: state.Instance{ID: "id\x1b[31m", Name: "codex-1\x1b]0;bad\a", CWD: "/tmp/bad\x1b[2J"},
		State:    "running", Model: Unavailable, Current: Unavailable,
	}}}
	model.keepValidSelection()
	for _, rendered := range []string{model.tableView(), func() string { model.detail = true; return model.detailView() }()} {
		if strings.ContainsAny(rendered, "\x1b\a") {
			t.Fatalf("view rendered terminal control: %q", rendered)
		}
	}
}
