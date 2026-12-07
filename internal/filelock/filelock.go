package filelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var ErrTimeout = errors.New("file lock timeout")

var errNotRegularLockFile = errors.New("lock path is not a regular file")

var (
	sharedLocksMu sync.Mutex
	sharedLocks   = make(map[string]*Lock)
)

type Lock struct {
	path    string
	timeout time.Duration
	mu      sync.Mutex
}

func Shared(path string, timeout time.Duration) *Lock {
	path = filepath.Clean(path)

	sharedLocksMu.Lock()
	defer sharedLocksMu.Unlock()

	if existing := sharedLocks[path]; existing != nil {
		return existing
	}

	lock := &Lock{path: path, timeout: timeout}
	sharedLocks[path] = lock

	return lock
}

func (l *Lock) WithExclusive(fn func() error) error {
	_, err := l.withLock(false, fn)
	return err
}

// WithExistingShared takes a shared lock through a read-only descriptor.
// It returns false, nil for a missing lock file without running fn. The bool
// distinguishes errors from fn, including os.ErrNotExist, from a missing lock.
func (l *Lock) WithExistingShared(fn func() error) (bool, error) {
	return l.withLock(true, fn)
}

func (l *Lock) withLock(existingShared bool, fn func() error) (bool, error) {
	if l == nil {
		return true, fn()
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	var file *os.File
	var err error

	if existingShared {
		info, statErr := os.Lstat(l.path)
		if errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		}

		if statErr != nil {
			return false, fmt.Errorf("inspect lock file: %w", statErr)
		}

		if info.Mode()&os.ModeSymlink != 0 {
			info, statErr = os.Stat(l.path)
			if statErr != nil {
				return false, fmt.Errorf("inspect lock file target: %w", statErr)
			}
		}

		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("lock file %q: %w", l.path, errNotRegularLockFile)
		}
		file, err = os.Open(l.path)
	} else {
		file, err = os.OpenFile(l.path, os.O_CREATE|os.O_RDWR, 0o600)
	}

	if err != nil {
		return false, fmt.Errorf("open lock file: %w", err)
	}

	defer file.Close()

	if err := l.acquire(file, existingShared); err != nil {
		return false, err
	}

	fnErr := fn()
	unlockErr := unlockFile(file)

	if fnErr != nil {
		return true, fnErr
	}

	if unlockErr != nil {
		return true, fmt.Errorf("unlock file: %w", unlockErr)
	}

	return true, nil
}

func (l *Lock) acquire(file *os.File, shared bool) error {
	timeout := l.timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	deadline := time.Now().Add(timeout)

	for {
		var err error
		if shared {
			err = lockFileShared(file)
		} else {
			err = lockFile(file)
		}

		if err == nil {
			return nil
		}

		if !wouldBlock(err) {
			return fmt.Errorf("lock file: %w", err)
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("%w after %v: %s", ErrTimeout, timeout, l.path)
		}

		sleep := 10 * time.Millisecond
		if remaining < sleep {
			sleep = remaining
		}

		time.Sleep(sleep)
	}
}
