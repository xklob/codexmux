package monitor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"codexmux/internal/state"
)

const maxRegistryRecord = 4 << 20

// PassiveRegistry reads the state store's atomically replaced JSON files
// without opening a create-capable lock. This is the registry implementation
// intended for `codexmux monitor`.
type PassiveRegistry struct {
	paths state.Paths
}

// OpenPassiveRegistry resolves state paths without ensuring or creating them.
func OpenPassiveRegistry() (*PassiveRegistry, error) {
	paths, err := state.ResolvePaths()
	if err != nil {
		return nil, err
	}
	return NewPassiveRegistry(paths), nil
}

func NewPassiveRegistry(paths state.Paths) *PassiveRegistry {
	return &PassiveRegistry{paths: paths}
}

func (registry *PassiveRegistry) List() ([]state.Instance, error) {
	entries, err := os.ReadDir(registry.paths.InstancesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	instances := make([]state.Instance, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		var instance state.Instance
		path := filepath.Join(registry.paths.InstancesDir, entry.Name())
		if err := readRegistryJSON(path, &instance); errors.Is(err, os.ErrNotExist) {
			// A launcher may prune between the directory listing and open.
			continue
		} else if err != nil {
			return nil, fmt.Errorf("read instance %s: %w", entry.Name(), err)
		}
		if instance.SchemaVersion != state.SchemaVersion {
			return nil, fmt.Errorf("read instance %s: unsupported schema version %d", entry.Name(), instance.SchemaVersion)
		}
		instances = append(instances, instance)
	}
	sort.SliceStable(instances, func(i, j int) bool {
		return instances[i].LaunchedAt.After(instances[j].LaunchedAt)
	})
	return instances, nil
}

func (registry *PassiveRegistry) ListMessages(toID string, statuses ...state.MessageStatus) ([]state.Message, error) {
	if toID == "" || filepath.Base(toID) != toID {
		return nil, fmt.Errorf("invalid target ID")
	}
	directory := filepath.Join(registry.paths.MessagesDir, toID)
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect inbox: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("inbox is not a regular directory")
	}
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list inbox: %w", err)
	}
	allowed := make(map[state.MessageStatus]struct{}, len(statuses))
	for _, status := range statuses {
		allowed[status] = struct{}{}
	}
	var messages []state.Message
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		var message state.Message
		path := filepath.Join(directory, entry.Name())
		if err := readRegistryJSON(path, &message); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("read message %s: %w", entry.Name(), err)
		}
		if message.SchemaVersion != state.SchemaVersion {
			return nil, fmt.Errorf("read message %s: unsupported schema version %d", entry.Name(), message.SchemaVersion)
		}
		if message.ToID != toID {
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[message.Status]; !ok {
				continue
			}
		}
		messages = append(messages, message)
	}
	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].CreatedAt.Before(messages[j].CreatedAt)
	})
	return messages, nil
}

func readRegistryJSON(path string, destination any) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > maxRegistryRecord {
		return fmt.Errorf("record exceeds %d bytes", maxRegistryRecord)
	}
	decoder := json.NewDecoder(io.LimitReader(file, maxRegistryRecord+1))
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	return nil
}
