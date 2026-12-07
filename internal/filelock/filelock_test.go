package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithExistingSharedMissingLock(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "missing.lock")

	ran, err := Shared(path, time.Second).WithExistingShared(func() error {
		t.Fatal("missing lock ran the callback")
		return nil
	})
	if ran || err != nil {
		t.Fatalf("missing lock = (%v, %v), want (false, nil)", ran, err)
	}

	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing lock path was created: %v", err)
	}
}

func TestWithExistingSharedLocksReadOnlyFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "readonly.lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	writer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	if chmodErr := os.Chmod(path, 0o400); chmodErr != nil {
		t.Fatal(chmodErr)
	}

	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	other, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	ran, err := Shared(path, time.Second).WithExistingShared(func() error {
		// Check OS modes independently of Shared's in-process mutex.
		if readErr := lockFileShared(other); readErr != nil {
			t.Fatalf("second reader: %v", readErr)
		}

		if unlockErr := unlockFile(other); unlockErr != nil {
			t.Fatal(unlockErr)
		}

		if lockErr := lockFile(writer); !wouldBlock(lockErr) {
			t.Errorf("second descriptor lock = %v, want a lock conflict", lockErr)
		}

		return os.ErrNotExist
	})
	if !ran || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readonly lock = (%v, %v), want (true, callback error)", ran, err)
	}
}

func TestWithExistingSharedRejectsDirectory(t *testing.T) {
	t.Parallel()

	ran, err := Shared(t.TempDir(), time.Second).WithExistingShared(func() error {
		t.Fatal("directory lock ran the callback")
		return nil
	})
	if ran || err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory lock = (%v, %v), want an invalid lock error", ran, err)
	}
}

func TestSharedExclusiveSerializesCallers(t *testing.T) {
	lock := Shared(filepath.Join(t.TempDir(), "test.lock"), time.Second)
	var active atomic.Int32
	var maxActive atomic.Int32

	run := func(done chan<- error) {
		done <- lock.WithExclusive(func() error {
			current := active.Add(1)
			defer active.Add(-1)

			for {
				observedMax := maxActive.Load()
				if current <= observedMax || maxActive.CompareAndSwap(observedMax, current) {
					break
				}
			}

			time.Sleep(20 * time.Millisecond)

			return nil
		})
	}

	done := make(chan error, 2)
	go run(done)
	go run(done)

	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("lock: %v", err)
		}
	}

	if maxActive.Load() != 1 {
		t.Fatalf("max active = %d, want 1", maxActive.Load())
	}
}
