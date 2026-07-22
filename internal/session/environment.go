package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"codexmux/internal/state"
)

const maxEnvironmentSnapshotBytes int64 = 16 << 20

type environmentSnapshot struct {
	SchemaVersion int      `json:"schema_version"`
	InstanceID    string   `json:"instance_id"`
	Environment   []string `json:"environment"`
	CodexArgs     []string `json:"codex_args,omitempty"`
}

func writeEnvironmentSnapshot(paths state.Paths, instanceID string, source, codexArgs []string) (string, error) {
	directory := filepath.Join(paths.RuntimeDir, "env")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", fmt.Errorf("create environment snapshot directory: %w", err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return "", fmt.Errorf("secure environment snapshot directory: %w", err)
	}
	path := environmentSnapshotPath(paths, instanceID)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create environment snapshot: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("secure environment snapshot: %w", err)
	}
	remove := true
	defer func() {
		_ = file.Close()
		if remove {
			_ = os.Remove(path)
		}
	}()
	snapshot := environmentSnapshot{
		SchemaVersion: state.SchemaVersion,
		InstanceID:    instanceID,
		Environment:   filterSnapshotEnvironment(source),
		CodexArgs:     append([]string(nil), codexArgs...),
	}
	if err := json.NewEncoder(file).Encode(snapshot); err != nil {
		return "", fmt.Errorf("encode environment snapshot: %w", err)
	}
	if info, err := file.Stat(); err != nil {
		return "", fmt.Errorf("inspect encoded environment snapshot: %w", err)
	} else if info.Size() > maxEnvironmentSnapshotBytes {
		return "", fmt.Errorf("environment snapshot exceeds %d bytes", maxEnvironmentSnapshotBytes)
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("sync environment snapshot: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close environment snapshot: %w", err)
	}
	remove = false
	return path, nil
}

func loadEnvironmentSnapshot(paths state.Paths, instanceID, path string) (environmentSnapshot, error) {
	expected := environmentSnapshotPath(paths, instanceID)
	if filepath.Clean(path) != filepath.Clean(expected) {
		_ = os.Remove(expected)
		return environmentSnapshot{}, fmt.Errorf("environment snapshot path does not match instance")
	}
	info, err := os.Lstat(expected)
	if err != nil {
		return environmentSnapshot{}, fmt.Errorf("inspect environment snapshot: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		_ = os.Remove(expected)
		return environmentSnapshot{}, fmt.Errorf("environment snapshot is not a private regular file")
	}
	if info.Size() > maxEnvironmentSnapshotBytes {
		_ = os.Remove(expected)
		return environmentSnapshot{}, fmt.Errorf("environment snapshot exceeds %d bytes", maxEnvironmentSnapshotBytes)
	}
	contents, readErr := os.ReadFile(expected)
	removeErr := os.Remove(expected)
	if readErr != nil {
		return environmentSnapshot{}, fmt.Errorf("read environment snapshot: %w", readErr)
	}
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return environmentSnapshot{}, fmt.Errorf("remove environment snapshot: %w", removeErr)
	}
	var snapshot environmentSnapshot
	if err := json.Unmarshal(contents, &snapshot); err != nil {
		return environmentSnapshot{}, fmt.Errorf("decode environment snapshot: %w", err)
	}
	if snapshot.SchemaVersion != state.SchemaVersion || snapshot.InstanceID != instanceID {
		return environmentSnapshot{}, fmt.Errorf("environment snapshot identity or schema does not match")
	}
	for _, entry := range snapshot.Environment {
		key, _, found := strings.Cut(entry, "=")
		if !found || key == "" || strings.ContainsRune(entry, '\x00') {
			return environmentSnapshot{}, fmt.Errorf("environment snapshot contains an invalid entry")
		}
	}
	return snapshot, nil
}

func environmentSnapshotPath(paths state.Paths, instanceID string) string {
	return filepath.Join(paths.RuntimeDir, "env", instanceID+".json")
}

func filterSnapshotEnvironment(source []string) []string {
	values := make(map[string]string)
	for _, entry := range source {
		key, value, found := strings.Cut(entry, "=")
		if !found || key == "" || strings.ContainsRune(entry, '\x00') {
			continue
		}
		switch key {
		case "TMUX", "TMUX_PANE", "TERM", "PWD", InstanceIDEnv, EnvironmentFileEnv:
			continue
		}
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	environment := make([]string, 0, len(keys))
	for _, key := range keys {
		environment = append(environment, key+"="+values[key])
	}
	return environment
}
