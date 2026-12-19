//go:build unix

package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

const lockFileName = "LOCK"

// ErrSnapshotDirInUse is returned by New when another host holds the snapshot directory, in this
// process or in another.
var ErrSnapshotDirInUse = errors.New("host: the snapshot directory is in use by another host")

// heldLocks tracks canonical lock file paths held by this process so a second open in the same
// process is rejected even on filesystems where flock is per-process.
//
//nolint:gochecknoglobals // process-wide directory lock registry
var heldLocks = struct {
	mu   sync.Mutex
	held map[string]bool
}{held: make(map[string]bool)}

type dirLock struct {
	path string
	file *os.File
}

// lockSnapshotDir creates dir if needed and acquires an exclusive non-blocking lock on its LOCK
// file. It returns ErrSnapshotDirInUse when another host holds the lock.
func lockSnapshotDir(dir string) (*dirLock, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("host: open the snapshot directory %s: %w", dir, err)
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("host: resolve the snapshot directory %s: %w", dir, err)
	}

	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		abs = resolved
	}

	lockPath := filepath.Join(abs, lockFileName)

	heldLocks.mu.Lock()
	if heldLocks.held[lockPath] {
		heldLocks.mu.Unlock()
		return nil, fmt.Errorf("%w (%s): one process serves a snapshot directory at a time", ErrSnapshotDirInUse, dir)
	}

	heldLocks.held[lockPath] = true
	heldLocks.mu.Unlock()

	releaseKey := func() {
		heldLocks.mu.Lock()
		delete(heldLocks.held, lockPath)
		heldLocks.mu.Unlock()
	}

	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseKey()
		return nil, fmt.Errorf("host: open %s: %w", lockPath, err)
	}

	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()

		releaseKey()

		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("%w (%s): one process serves a snapshot directory at a time: %w",
				ErrSnapshotDirInUse, dir, err)
		}

		return nil, fmt.Errorf("host: lock %s: %w", lockPath, err)
	}

	return &dirLock{path: lockPath, file: file}, nil
}

// Close releases the directory lock.
func (l *dirLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}

	file := l.file
	l.file = nil

	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()

	heldLocks.mu.Lock()
	delete(heldLocks.held, l.path)
	heldLocks.mu.Unlock()

	return errors.Join(unlockErr, closeErr)
}
