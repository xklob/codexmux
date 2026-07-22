package relay

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type Locker interface {
	WithTargetLock(context.Context, string, func() error) error
}

// FileLocker serializes delivery across supervisor processes. Lock filenames
// use a digest so an instance identifier can never escape the lock directory.
type FileLocker struct {
	Dir string
}

func (l FileLocker) WithTargetLock(ctx context.Context, targetID string, action func() error) error {
	if action == nil {
		return fmt.Errorf("relay lock action is nil")
	}
	if l.Dir == "" {
		return fmt.Errorf("relay lock directory is empty")
	}
	if err := os.MkdirAll(l.Dir, 0o700); err != nil {
		return fmt.Errorf("create relay lock directory: %w", err)
	}
	name := fmt.Sprintf("relay-%x.lock", sha256.Sum256([]byte(targetID)))
	file, err := os.OpenFile(filepath.Join(l.Dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open target relay lock: %w", err)
	}
	defer file.Close()

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			return fmt.Errorf("lock target relay: %w", err)
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return action()
}

type memoryLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newMemoryLocker() *memoryLocker {
	return &memoryLocker{locks: make(map[string]*sync.Mutex)}
}

func (l *memoryLocker) WithTargetLock(ctx context.Context, targetID string, action func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	lock := l.locks[targetID]
	if lock == nil {
		lock = &sync.Mutex{}
		l.locks[targetID] = lock
	}
	l.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return action()
}
