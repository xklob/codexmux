package monitor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"codexmux/internal/state"
)

func TestPassiveRegistryMissingStateStaysMissing(t *testing.T) {
	root := t.TempDir()
	paths := state.Paths{
		StateDir:     filepath.Join(root, "state"),
		RuntimeDir:   filepath.Join(root, "runtime"),
		InstancesDir: filepath.Join(root, "state", "instances"),
		MessagesDir:  filepath.Join(root, "state", "messages"),
		LocksDir:     filepath.Join(root, "runtime", "locks"),
	}
	registry := NewPassiveRegistry(paths)
	instances, err := registry.List()
	if err != nil || len(instances) != 0 {
		t.Fatalf("List() = %#v, %v", instances, err)
	}
	if _, err := registry.ListMessages("instance-1", state.MessageQueued); err != nil {
		t.Fatalf("ListMessages() = %v", err)
	}
	for _, path := range []string{paths.StateDir, paths.RuntimeDir, paths.LocksDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("passive read created %s", path)
		}
	}
}

func TestPassiveRegistryReadsAndFiltersAtomicRecords(t *testing.T) {
	root := t.TempDir()
	paths := state.Paths{
		StateDir:     filepath.Join(root, "state"),
		RuntimeDir:   filepath.Join(root, "runtime"),
		InstancesDir: filepath.Join(root, "state", "instances"),
		MessagesDir:  filepath.Join(root, "state", "messages"),
		LocksDir:     filepath.Join(root, "runtime", "locks"),
	}
	if err := os.MkdirAll(paths.InstancesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(paths.MessagesDir, "instance-1")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	writeTestJSON(t, filepath.Join(paths.InstancesDir, "instance-1.json"), state.Instance{
		SchemaVersion: state.SchemaVersion, ID: "instance-1", Name: "codex-1", Status: state.StatusRunning, LaunchedAt: now,
	})
	writeTestJSON(t, filepath.Join(inbox, "queued.json"), state.Message{
		SchemaVersion: state.SchemaVersion, ID: "queued", ToID: "instance-1", Status: state.MessageQueued, CreatedAt: now,
	})
	writeTestJSON(t, filepath.Join(inbox, "delivered.json"), state.Message{
		SchemaVersion: state.SchemaVersion, ID: "delivered", ToID: "instance-1", Status: state.MessageDelivered, CreatedAt: now.Add(time.Second),
	})
	registry := NewPassiveRegistry(paths)
	instances, err := registry.List()
	if err != nil || len(instances) != 1 || instances[0].ID != "instance-1" {
		t.Fatalf("List() = %#v, %v", instances, err)
	}
	messages, err := registry.ListMessages("instance-1", state.MessageQueued)
	if err != nil || len(messages) != 1 || messages[0].ID != "queued" {
		t.Fatalf("ListMessages() = %#v, %v", messages, err)
	}
	if _, err := os.Stat(paths.LocksDir); !os.IsNotExist(err) {
		t.Fatalf("passive registry created lock directory")
	}
}

func writeTestJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
