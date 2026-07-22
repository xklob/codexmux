package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"
)

func TestCreateAllocatesNamesConcurrently(t *testing.T) {
	store := newTestStore(t)
	const count = 24
	results := make(chan Instance, count)
	errorsSeen := make(chan error, count)
	var workers sync.WaitGroup
	for index := 0; index < count; index++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			instance, err := store.Create(Instance{ID: fmt.Sprintf("instance-%02d", index), Status: StatusStarting})
			if err != nil {
				errorsSeen <- err
				return
			}
			results <- instance
		}(index)
	}
	workers.Wait()
	close(results)
	close(errorsSeen)
	for err := range errorsSeen {
		t.Errorf("Create: %v", err)
	}
	var names []string
	for instance := range results {
		names = append(names, instance.Name)
	}
	if len(names) != count {
		t.Fatalf("created %d instances, want %d", len(names), count)
	}
	sort.Strings(names)
	seen := make(map[string]bool)
	for _, name := range names {
		if seen[name] {
			t.Fatalf("allocated duplicate name %s", name)
		}
		seen[name] = true
	}
	for number := 1; number <= count; number++ {
		if !seen[fmt.Sprintf("codex-%d", number)] {
			t.Errorf("missing allocated codex-%d", number)
		}
	}
}

func TestExitedNameIsReusedAndResolutionPrefersActive(t *testing.T) {
	store := newTestStore(t)
	first, err := store.Create(Instance{ID: "old", Status: StatusRunning, TmuxSession: "old-tmux"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Name != "codex-1" {
		t.Fatalf("first name = %s", first.Name)
	}
	if _, err := store.UpdateByID(first.ID, func(instance *Instance) error {
		now := time.Now().UTC()
		instance.Status = StatusExited
		instance.EndedAt = &now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	second, err := store.Create(Instance{ID: "new", Status: StatusStarting, TmuxSession: "new-tmux"})
	if err != nil {
		t.Fatal(err)
	}
	if second.Name != "codex-1" {
		t.Fatalf("reused name = %s, want codex-1", second.Name)
	}
	resolved, err := store.Get("codex-1")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ID != second.ID {
		t.Fatalf("resolved %s, want active %s", resolved.ID, second.ID)
	}
}

func TestGetRejectsAmbiguousIDPrefix(t *testing.T) {
	store := newTestStore(t)
	for _, id := range []string{"abc-one", "abc-two"} {
		if _, err := store.Create(Instance{ID: id, Status: StatusExited}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := store.Get("abc")
	if !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("Get error = %v, want ErrAmbiguous", err)
	}
}

func TestPruneRemovesExpiredInactiveRecordAndInbox(t *testing.T) {
	store := newTestStore(t)
	oldEnd := time.Now().UTC().Add(-8 * 24 * time.Hour)
	old, err := store.Create(Instance{ID: "old", Status: StatusExited, EndedAt: &oldEnd})
	if err != nil {
		t.Fatal(err)
	}
	active, err := store.Create(Instance{ID: "active", Status: StatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateMessage(Message{ID: "message", FromID: active.ID, ToID: old.ID, Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	removed, err := store.Prune()
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := store.Get(old.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get old = %v, want not found", err)
	}
	if _, err := store.Get(active.ID); err != nil {
		t.Fatalf("active record was pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.Paths().MessagesDir, old.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old inbox still exists: %v", err)
	}
}

func TestMessagesAreFIFOAndFilterable(t *testing.T) {
	store := newTestStore(t)
	base := time.Now().UTC().Add(-time.Minute)
	messages := []Message{
		{ID: "first", FromID: "sender", ToID: "target", Body: "one", CreatedAt: base},
		{ID: "second", FromID: "sender", ToID: "target", Body: "two", CreatedAt: base},
		{ID: "other", FromID: "sender", ToID: "elsewhere", Body: "other", CreatedAt: base},
	}
	for _, message := range messages {
		if err := store.CreateMessage(message); err != nil {
			t.Fatal(err)
		}
	}
	queued, err := store.ListMessages("target", MessageQueued)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 2 || queued[0].ID != "first" || queued[1].ID != "second" {
		t.Fatalf("FIFO messages = %#v", queued)
	}
	first := queued[0]
	first.Status = MessageDelivering
	if err := store.UpdateMessage(first); err != nil {
		t.Fatal(err)
	}
	first.Status = MessageDelivered
	now := time.Now().UTC()
	first.DeliveredAt = &now
	if err := store.UpdateMessage(first); err != nil {
		t.Fatal(err)
	}
	queued, err = store.ListMessages("target", MessageQueued)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 || queued[0].ID != "second" {
		t.Fatalf("filtered queue = %#v", queued)
	}
	all, err := store.ListMessages("")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("all message count = %d, want 3", len(all))
	}
}

func TestOpenWithPathsRejectsUntrustedRuntimeParentBeforeWriting(t *testing.T) {
	root := t.TempDir()
	insecureParent := filepath.Join(root, "insecure")
	if err := os.Mkdir(insecureParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(insecureParent, 0o777); err != nil {
		t.Fatal(err)
	}
	paths := Paths{
		StateDir: filepath.Join(root, "state"), RuntimeDir: filepath.Join(insecureParent, "runtime"),
		InstancesDir: filepath.Join(root, "state", "instances"), MessagesDir: filepath.Join(root, "state", "messages"),
		LocksDir: filepath.Join(insecureParent, "runtime", "locks"),
	}
	if _, err := OpenWithPaths(paths); err == nil {
		t.Fatal("OpenWithPaths accepted a shared runtime parent")
	}
	if _, err := os.Stat(paths.RuntimeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime was created below untrusted parent: %v", err)
	}
	if _, err := os.Stat(paths.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state was created after runtime validation failed: %v", err)
	}
}

func TestOpenWithPathsRejectsSymlinkedRuntimeParent(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linked")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	paths := Paths{
		StateDir: filepath.Join(root, "state"), RuntimeDir: filepath.Join(link, "runtime"),
		InstancesDir: filepath.Join(root, "state", "instances"), MessagesDir: filepath.Join(root, "state", "messages"),
		LocksDir: filepath.Join(link, "runtime", "locks"),
	}
	if _, err := OpenWithPaths(paths); err == nil {
		t.Fatal("OpenWithPaths accepted a symlinked runtime parent")
	}
}

func TestValidateRuntimeParentAcceptsStickyOwner(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if err := validateOwnedRuntimeParent(parent); err != nil {
		t.Fatalf("sticky owner parent rejected: %v", err)
	}
}

func TestMessageDeliveryTransitionsAreOneWay(t *testing.T) {
	store := newTestStore(t)
	message := Message{ID: "message", FromID: "sender", ToID: "target", Body: "body"}
	if err := store.CreateMessage(message); err != nil {
		t.Fatal(err)
	}
	messages, err := store.ListMessages("target")
	if err != nil || len(messages) != 1 {
		t.Fatalf("ListMessages = %#v, %v", messages, err)
	}
	message = messages[0]
	message.Status = MessageDelivered
	if err := store.UpdateMessage(message); err == nil {
		t.Fatal("queued message transitioned directly to delivered")
	}
	message.Status = MessageDelivering
	if err := store.UpdateMessage(message); err != nil {
		t.Fatal(err)
	}
	message.Status = MessageDelivered
	now := time.Now().UTC()
	message.DeliveredAt = &now
	if err := store.UpdateMessage(message); err != nil {
		t.Fatal(err)
	}
	message.Status = MessageQueued
	if err := store.UpdateMessage(message); err == nil {
		t.Fatal("delivered message returned to queue")
	}
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	root := t.TempDir()
	paths := Paths{
		StateDir:     filepath.Join(root, "state"),
		RuntimeDir:   filepath.Join(root, "runtime"),
		InstancesDir: filepath.Join(root, "state", "instances"),
		MessagesDir:  filepath.Join(root, "state", "messages"),
		LocksDir:     filepath.Join(root, "runtime", "locks"),
	}
	store, err := OpenWithPaths(paths)
	if err != nil {
		t.Fatal(err)
	}
	return store
}
