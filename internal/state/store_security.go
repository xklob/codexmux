package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ensurePrivateRuntime establishes a protected anchor before any lock or
// one-shot secret files are created. A parent is safe when it is private to the
// current user, or when it is a root-owned sticky directory such as /tmp. In
// the latter case atomic mkdir plus the sticky bit prevents another user from
// replacing a current-user-owned child.
func ensurePrivateRuntime(paths Paths) error {
	if paths.RuntimeDir == "" {
		return fmt.Errorf("runtime directory is empty")
	}
	runtimeDir := filepath.Clean(paths.RuntimeDir)
	if !filepath.IsAbs(runtimeDir) {
		return fmt.Errorf("runtime directory must be absolute: %s", runtimeDir)
	}
	parent := filepath.Dir(runtimeDir)
	if parent == runtimeDir {
		return fmt.Errorf("runtime directory must not be a filesystem root")
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create runtime parent %s: %w", parent, err)
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return fmt.Errorf("resolve runtime parent %s: %w", parent, err)
	}
	if filepath.Clean(resolvedParent) != parent {
		return fmt.Errorf("runtime parent %s must not traverse symlinks", parent)
	}
	if err := validateOwnedRuntimeParent(parent); err != nil {
		return err
	}
	created := false
	if err := os.Mkdir(runtimeDir, 0o700); err == nil {
		created = true
	} else if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create runtime directory %s: %w", runtimeDir, err)
	}
	if created {
		if err := os.Chmod(runtimeDir, 0o700); err != nil {
			return fmt.Errorf("secure runtime directory %s: %w", runtimeDir, err)
		}
	}
	if err := validatePrivateDirectory(runtimeDir, "runtime directory"); err != nil {
		return err
	}
	return nil
}

func validatePrivateDirectory(path, label string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect %s %s: %w", label, path, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s %s is not a real directory", label, path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("inspect ownership of %s %s", label, path)
	}
	if int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("%s %s is owned by uid %d, want %d", label, path, stat.Uid, os.Getuid())
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s %s has mode %o, want 700", label, path, info.Mode().Perm())
	}
	return nil
}

func validateOwnedRuntimeParent(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect runtime parent %s: %w", path, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("runtime parent %s is not a real directory", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("inspect ownership of runtime parent %s", path)
	}
	currentUID := os.Getuid()
	ownerUID := int(stat.Uid)
	sharedWritable := info.Mode().Perm()&0o022 != 0
	sticky := info.Mode()&os.ModeSticky != 0
	if ownerUID == currentUID && !sharedWritable {
		return nil
	}
	if sticky && (ownerUID == currentUID || ownerUID == 0) {
		return nil
	}
	return fmt.Errorf("runtime parent %s is not a private user directory or trusted sticky directory (uid %d, mode %s)", path, stat.Uid, info.Mode())
}
