package state

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathsUsesXDGDirectories(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(t.TempDir(), "runtime"))

	paths, err := ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{paths.StateDir, paths.RuntimeDir, paths.InstancesDir, paths.MessagesDir, paths.LocksDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
	}
}

func TestEnsureSecuresModesAndRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	paths := Paths{
		StateDir: stateDir, RuntimeDir: filepath.Join(root, "runtime"),
		InstancesDir: filepath.Join(stateDir, "instances"), MessagesDir: filepath.Join(stateDir, "messages"),
		LocksDir: filepath.Join(root, "runtime", "locks"),
	}
	if err := paths.Ensure(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("state mode = %o", info.Mode().Perm())
	}

	linkRoot := t.TempDir()
	target := filepath.Join(linkRoot, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkRoot, "state-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	paths.StateDir = link
	if err := paths.Ensure(); err == nil {
		t.Fatal("Ensure accepted a symlink state directory")
	}
}

func TestFallbackRuntimeRejectsSymlink(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	temporaryBase := t.TempDir()
	t.Setenv("TMPDIR", temporaryBase)
	target := filepath.Join(temporaryBase, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	fallback := filepath.Join(temporaryBase, fmt.Sprintf("codexmux-%d", os.Getuid()))
	if err := os.Symlink(target, fallback); err != nil {
		t.Fatal(err)
	}
	paths, err := ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if paths.RuntimeDir != fallback {
		t.Fatalf("fallback runtime = %q, want %q", paths.RuntimeDir, fallback)
	}
	if err := paths.Ensure(); err == nil {
		t.Fatal("Ensure accepted a symlink fallback runtime directory")
	}
}
