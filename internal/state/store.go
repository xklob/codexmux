package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"codexmux/internal/identity"
)

const defaultRetention = 7 * 24 * time.Hour

var (
	ErrNotFound  = errors.New("state record not found")
	ErrConflict  = errors.New("state record already exists")
	ErrAmbiguous = errors.New("state reference is ambiguous")

	managedNamePattern = regexp.MustCompile(`^codex-([1-9][0-9]*)$`)
)

// Store persists codexmux state as individual JSON records. All access is
// coordinated by one process-shared flock, and writes use rename-based atomic
// replacement within the destination directory.
type Store struct {
	paths     Paths
	retention time.Duration
	now       func() time.Time
}

func Open() (*Store, error) {
	paths, err := ResolvePaths()
	if err != nil {
		return nil, err
	}
	return OpenWithPaths(paths)
}

func OpenWithPaths(paths Paths) (*Store, error) {
	if err := ensurePrivateRuntime(paths); err != nil {
		return nil, err
	}
	if err := paths.Ensure(); err != nil {
		return nil, err
	}
	return &Store{
		paths:     paths,
		retention: defaultRetention,
		now:       time.Now,
	}, nil
}

// Paths returns the directories used by this store.
func (s *Store) Paths() Paths { return s.paths }

func (s *Store) List() ([]Instance, error) {
	var instances []Instance
	err := s.withLock(false, func() error {
		var err error
		instances, err = s.readInstancesLocked()
		return err
	})
	if err != nil {
		return nil, err
	}
	sortInstances(instances)
	return instances, nil
}

// Get resolves an exact immutable ID, an unambiguous ID prefix, or a display
// name. Reused display names resolve to the active record, or otherwise to the
// most recently launched historical record.
func (s *Store) Get(ref string) (Instance, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Instance{}, fmt.Errorf("%w: empty instance reference", ErrNotFound)
	}

	var result Instance
	err := s.withLock(false, func() error {
		instances, err := s.readInstancesLocked()
		if err != nil {
			return err
		}
		for _, instance := range instances {
			if instance.ID == ref {
				result = instance
				return nil
			}
		}

		var prefixes []Instance
		for _, instance := range instances {
			if strings.HasPrefix(instance.ID, ref) {
				prefixes = append(prefixes, instance)
			}
		}
		if len(prefixes) == 1 {
			result = prefixes[0]
			return nil
		}
		if len(prefixes) > 1 {
			return fmt.Errorf("%w: instance ID prefix %q matches %d records", ErrAmbiguous, ref, len(prefixes))
		}

		var named []Instance
		for _, instance := range instances {
			if instance.Name == ref || instance.TmuxSession == ref {
				named = append(named, instance)
			}
		}
		if len(named) == 0 {
			return fmt.Errorf("%w: instance %q", ErrNotFound, ref)
		}
		var active []Instance
		for _, instance := range named {
			if instance.Active() {
				active = append(active, instance)
			}
		}
		if len(active) > 1 {
			return fmt.Errorf("%w: active instance name %q matches %d records", ErrAmbiguous, ref, len(active))
		}
		if len(active) == 1 {
			result = active[0]
			return nil
		}
		sort.SliceStable(named, func(i, j int) bool {
			return named[i].LaunchedAt.After(named[j].LaunchedAt)
		})
		result = named[0]
		return nil
	})
	if err != nil {
		return Instance{}, err
	}
	return result, nil
}

// Create writes a new instance. When Name is empty, its lowest-free codex-N
// name is selected under the same exclusive lock as the create operation.
func (s *Store) Create(instance Instance) (Instance, error) {
	if instance.ID == "" {
		id, err := identity.New()
		if err != nil {
			return Instance{}, err
		}
		instance.ID = id
	}
	if err := validateComponent("instance ID", instance.ID); err != nil {
		return Instance{}, err
	}

	err := s.withLock(true, func() error {
		instances, err := s.readInstancesLocked()
		if err != nil {
			return err
		}
		for _, existing := range instances {
			if existing.ID == instance.ID {
				return fmt.Errorf("%w: instance %q", ErrConflict, instance.ID)
			}
		}
		if instance.Name == "" {
			instance.Name = nextName(instances)
		}
		if err := validateActiveName(instance, instances, ""); err != nil {
			return err
		}
		now := s.now().UTC()
		instance.SchemaVersion = SchemaVersion
		if instance.Status == "" {
			instance.Status = StatusStarting
		}
		if instance.LaunchedAt.IsZero() {
			instance.LaunchedAt = now
		}
		instance.UpdatedAt = now
		return writeJSONAtomic(s.instancePath(instance.ID), instance)
	})
	if err != nil {
		return Instance{}, err
	}
	return instance, nil
}

func (s *Store) Update(instance Instance) error {
	if err := validateComponent("instance ID", instance.ID); err != nil {
		return err
	}
	_, err := s.UpdateByID(instance.ID, func(current *Instance) error {
		if current.Name != instance.Name {
			return fmt.Errorf("instance name is immutable")
		}
		if current.TmuxSession != instance.TmuxSession {
			return fmt.Errorf("tmux session is immutable")
		}
		*current = instance
		return nil
	})
	return err
}

// UpdateByID updates one record while holding the process-shared exclusive
// lock. The callback must not call another Store method.
func (s *Store) UpdateByID(id string, update func(*Instance) error) (Instance, error) {
	if err := validateComponent("instance ID", id); err != nil {
		return Instance{}, err
	}
	if update == nil {
		return Instance{}, fmt.Errorf("update callback is nil")
	}
	var updated Instance
	err := s.withLock(true, func() error {
		current, err := readInstanceFile(s.instancePath(id))
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: instance %q", ErrNotFound, id)
		}
		if err != nil {
			return err
		}
		originalID := current.ID
		originalName := current.Name
		originalTmux := current.TmuxSession
		if err := update(&current); err != nil {
			return err
		}
		if current.ID != originalID || current.Name != originalName || current.TmuxSession != originalTmux {
			return fmt.Errorf("instance ID, name, and tmux session are immutable")
		}
		instances, err := s.readInstancesLocked()
		if err != nil {
			return err
		}
		if err := validateActiveName(current, instances, current.ID); err != nil {
			return err
		}
		current.SchemaVersion = SchemaVersion
		current.UpdatedAt = s.now().UTC()
		if err := writeJSONAtomic(s.instancePath(id), current); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err != nil {
		return Instance{}, err
	}
	return updated, nil
}

// AllocateName reports the lowest currently free active display name. It is
// advisory; Create with an empty Name performs allocation atomically.
func (s *Store) AllocateName() (string, error) {
	var name string
	err := s.withLock(false, func() error {
		instances, err := s.readInstancesLocked()
		if err != nil {
			return err
		}
		name = nextName(instances)
		return nil
	})
	return name, err
}

// Prune removes inactive instance records older than the retention window,
// along with their target inbox directories.
func (s *Store) Prune() (int, error) {
	removed := 0
	err := s.withLock(true, func() error {
		instances, err := s.readInstancesLocked()
		if err != nil {
			return err
		}
		cutoff := s.now().UTC().Add(-s.retention)
		for _, instance := range instances {
			if instance.Active() {
				continue
			}
			stamp := instance.UpdatedAt
			if instance.EndedAt != nil {
				stamp = *instance.EndedAt
			}
			if stamp.IsZero() || !stamp.Before(cutoff) {
				continue
			}
			if err := os.Remove(s.instancePath(instance.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("prune instance %s: %w", instance.ID, err)
			}
			if err := os.RemoveAll(filepath.Join(s.paths.MessagesDir, instance.ID)); err != nil {
				return fmt.Errorf("prune inbox %s: %w", instance.ID, err)
			}
			removed++
		}
		return nil
	})
	return removed, err
}

func (s *Store) CreateMessage(message Message) error {
	if err := validateComponent("message ID", message.ID); err != nil {
		return err
	}
	if err := validateComponent("target ID", message.ToID); err != nil {
		return err
	}
	return s.withLock(true, func() error {
		path := s.messagePath(message.ToID, message.ID)
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%w: message %q", ErrConflict, message.ID)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect message %q: %w", message.ID, err)
		}
		now := s.now().UTC()
		message.SchemaVersion = SchemaVersion
		if message.Status == "" {
			message.Status = MessageQueued
		}
		if message.CreatedAt.IsZero() {
			message.CreatedAt = now
		}
		// Preserve FIFO order even when multiple senders provide identical or
		// coarse timestamps. The exclusive store lock makes this increment an
		// unambiguous per-target enqueue order.
		existing, err := readMessagesInDir(filepath.Dir(path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, queued := range existing {
			if !message.CreatedAt.After(queued.CreatedAt) {
				message.CreatedAt = queued.CreatedAt.Add(time.Nanosecond)
			}
		}
		message.UpdatedAt = now
		return writeJSONAtomic(path, message)
	})
}

func (s *Store) ListMessages(toID string, statuses ...MessageStatus) ([]Message, error) {
	if toID != "" {
		if err := validateComponent("target ID", toID); err != nil {
			return nil, err
		}
	}
	allowed := make(map[MessageStatus]struct{}, len(statuses))
	for _, status := range statuses {
		allowed[status] = struct{}{}
	}
	var messages []Message
	err := s.withLock(false, func() error {
		targets := []string{toID}
		if toID == "" {
			entries, err := os.ReadDir(s.paths.MessagesDir)
			if err != nil {
				return fmt.Errorf("list message targets: %w", err)
			}
			targets = targets[:0]
			for _, entry := range entries {
				if entry.IsDir() {
					targets = append(targets, entry.Name())
				}
			}
		}
		for _, target := range targets {
			dir := filepath.Join(s.paths.MessagesDir, target)
			entries, err := os.ReadDir(dir)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("list inbox %s: %w", target, err)
			}
			for _, entry := range entries {
				if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
					continue
				}
				message, err := readMessageFile(filepath.Join(dir, entry.Name()))
				if err != nil {
					return err
				}
				if len(allowed) > 0 {
					if _, ok := allowed[message.Status]; !ok {
						continue
					}
				}
				messages = append(messages, message)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(messages, func(i, j int) bool {
		if messages[i].CreatedAt.Equal(messages[j].CreatedAt) {
			return messages[i].ID < messages[j].ID
		}
		return messages[i].CreatedAt.Before(messages[j].CreatedAt)
	})
	return messages, nil
}

func (s *Store) UpdateMessage(message Message) error {
	if err := validateComponent("message ID", message.ID); err != nil {
		return err
	}
	if err := validateComponent("target ID", message.ToID); err != nil {
		return err
	}
	return s.withLock(true, func() error {
		path := s.messagePath(message.ToID, message.ID)
		current, err := readMessageFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: message %q", ErrNotFound, message.ID)
		}
		if err != nil {
			return err
		}
		if current.ID != message.ID || current.ToID != message.ToID || current.FromID != message.FromID {
			return fmt.Errorf("message ID, sender, and target are immutable")
		}
		if current.FromName != message.FromName || current.Body != message.Body {
			return fmt.Errorf("message sender label and body are immutable")
		}
		if !validMessageTransition(current.Status, message.Status) {
			return fmt.Errorf("invalid message status transition %q to %q", current.Status, message.Status)
		}
		message.SchemaVersion = SchemaVersion
		message.CreatedAt = current.CreatedAt
		message.UpdatedAt = s.now().UTC()
		return writeJSONAtomic(path, message)
	})
}

func validMessageTransition(from, to MessageStatus) bool {
	if from == to {
		return true
	}
	switch from {
	case MessageQueued:
		return to == MessageDelivering || to == MessageFailed
	case MessageDelivering:
		return to == MessageDelivered || to == MessageFailed
	default:
		return false
	}
}

func (s *Store) withLock(exclusive bool, action func() error) error {
	lockPath := filepath.Join(s.paths.LocksDir, "store.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open state lock: %w", err)
	}
	defer lock.Close()
	operation := syscall.LOCK_SH
	if exclusive {
		operation = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(lock.Fd()), operation); err != nil {
		return fmt.Errorf("lock state store: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return action()
}

func (s *Store) readInstancesLocked() ([]Instance, error) {
	entries, err := os.ReadDir(s.paths.InstancesDir)
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	instances := make([]Instance, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		instance, err := readInstanceFile(filepath.Join(s.paths.InstancesDir, entry.Name()))
		if err != nil {
			return nil, err
		}
		instances = append(instances, instance)
	}
	return instances, nil
}

func readInstanceFile(path string) (Instance, error) {
	var instance Instance
	if err := readJSON(path, &instance); err != nil {
		return Instance{}, err
	}
	if err := validateComponent("instance ID", instance.ID); err != nil {
		return Instance{}, fmt.Errorf("read %s: %w", path, err)
	}
	if filepath.Base(path) != instance.ID+".json" {
		return Instance{}, fmt.Errorf("read %s: instance ID does not match filename", path)
	}
	return instance, nil
}

func readMessageFile(path string) (Message, error) {
	var message Message
	if err := readJSON(path, &message); err != nil {
		return Message{}, err
	}
	if err := validateComponent("message ID", message.ID); err != nil {
		return Message{}, fmt.Errorf("read %s: %w", path, err)
	}
	if err := validateComponent("target ID", message.ToID); err != nil {
		return Message{}, fmt.Errorf("read %s: %w", path, err)
	}
	if filepath.Base(path) != message.ID+".json" || filepath.Base(filepath.Dir(path)) != message.ToID {
		return Message{}, fmt.Errorf("read %s: message identity does not match path", path)
	}
	return message, nil
}

func readMessagesInDir(dir string) ([]Message, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	messages := make([]Message, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		message, err := readMessageFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, nil
}

func readJSON(path string, target any) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("decode %s: trailing JSON value", path)
		}
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func writeJSONAtomic(path string, value any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory %s: %w", dir, err)
	}
	temp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	tempName := temp.Name()
	defer func() {
		_ = temp.Close()
		_ = os.Remove(tempName)
	}()
	if err := temp.Chmod(0o600); err != nil {
		return fmt.Errorf("secure temporary state file: %w", err)
	}
	encoder := json.NewEncoder(temp)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode temporary state file: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync temporary state file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary state file: %w", err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("replace state file %s: %w", path, err)
	}
	if directory, err := os.Open(dir); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func (s *Store) instancePath(id string) string {
	return filepath.Join(s.paths.InstancesDir, id+".json")
}

func (s *Store) messagePath(targetID, id string) string {
	return filepath.Join(s.paths.MessagesDir, targetID, id+".json")
}

func nextName(instances []Instance) string {
	used := make(map[int]struct{})
	for _, instance := range instances {
		if !instance.Active() {
			continue
		}
		matches := managedNamePattern.FindStringSubmatch(instance.Name)
		if len(matches) != 2 {
			continue
		}
		number, err := strconv.Atoi(matches[1])
		if err == nil {
			used[number] = struct{}{}
		}
	}
	for number := 1; ; number++ {
		if _, exists := used[number]; !exists {
			return fmt.Sprintf("codex-%d", number)
		}
	}
}

func validateActiveName(candidate Instance, instances []Instance, excludeID string) error {
	if candidate.Name == "" {
		return fmt.Errorf("instance name is empty")
	}
	if !candidate.Active() {
		return nil
	}
	for _, existing := range instances {
		if existing.ID != excludeID && existing.Active() && existing.Name == candidate.Name {
			return fmt.Errorf("%w: active instance name %q", ErrConflict, candidate.Name)
		}
	}
	return nil
}

func validateComponent(kind, value string) error {
	if value == "" {
		return fmt.Errorf("%s is empty", kind)
	}
	if value == "." || value == ".." || strings.ContainsAny(value, "/\\\x00") {
		return fmt.Errorf("invalid %s %q", kind, value)
	}
	return nil
}

func sortInstances(instances []Instance) {
	sort.SliceStable(instances, func(i, j int) bool {
		if instances[i].Active() != instances[j].Active() {
			return instances[i].Active()
		}
		leftNumber, leftManaged := managedNameNumber(instances[i].Name)
		rightNumber, rightManaged := managedNameNumber(instances[j].Name)
		if leftManaged && rightManaged && leftNumber != rightNumber {
			return leftNumber < rightNumber
		}
		if instances[i].Name != instances[j].Name {
			return instances[i].Name < instances[j].Name
		}
		return instances[i].LaunchedAt.After(instances[j].LaunchedAt)
	})
}

func managedNameNumber(name string) (int, bool) {
	matches := managedNamePattern.FindStringSubmatch(name)
	if len(matches) != 2 {
		return 0, false
	}
	number, err := strconv.Atoi(matches[1])
	return number, err == nil
}
