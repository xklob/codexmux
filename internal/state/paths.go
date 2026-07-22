package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type Paths struct {
	StateDir     string
	RuntimeDir   string
	InstancesDir string
	MessagesDir  string
	LocksDir     string
}

func ResolvePaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve home directory: %w", err)
	}
	stateBase := os.Getenv("XDG_STATE_HOME")
	if stateBase == "" {
		stateBase = filepath.Join(home, ".local", "state")
	}
	runtimeBase := os.Getenv("XDG_RUNTIME_DIR")
	runtimeDir := ""
	if runtimeBase == "" {
		// The fallback itself must be the validated private directory. Nesting
		// beneath a predictable unvalidated parent would let that parent's owner
		// swap the child after validation.
		runtimeDir = filepath.Join(os.TempDir(), fmt.Sprintf("codexmux-%d", os.Getuid()))
	} else {
		runtimeDir = filepath.Join(runtimeBase, "codexmux")
	}
	stateDir := filepath.Join(stateBase, "codexmux")
	return Paths{
		StateDir:     stateDir,
		RuntimeDir:   runtimeDir,
		InstancesDir: filepath.Join(stateDir, "instances"),
		MessagesDir:  filepath.Join(stateDir, "messages"),
		LocksDir:     filepath.Join(runtimeDir, "locks"),
	}, nil
}

func (p Paths) Ensure() error {
	for _, dir := range []string{p.StateDir, p.RuntimeDir, p.InstancesDir, p.MessagesDir, p.LocksDir} {
		if err := ensurePrivateDirectory(dir); err != nil {
			return err
		}
	}
	return nil
}

func ensurePrivateDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", path, err)
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("refuse non-directory or symlink state path %s", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("refuse state path %s not owned by uid %d", path, os.Getuid())
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(path, 0o700); err != nil {
			return fmt.Errorf("secure state path %s: %w", path, err)
		}
	}
	return nil
}
