//go:build !unix

package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const lockFileName = "LOCK"

// ErrSnapshotDirInUse is returned by New when another host holds the snapshot directory, in this
// process or in another.
var ErrSnapshotDirInUse = errors.New("host: the snapshot directory is in use by another host")

//nolint:gochecknoglobals // process-wide directory lock registry
var heldLocks = struct {
	mu   sync.Mutex
	held map[string]bool
}{held: make(map[string]bool)}

type dirLock struct {
	path string
}

func lockSnapshotDir(dir string) (*dirLock, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("host: open the snapshot directory %s: %w", dir, err)
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("host: resolve the snapshot directory %s: %w", dir, err)
	}

	lockPath := filepath.Join(abs, lockFileName)

	heldLocks.mu.Lock()
	defer heldLocks.mu.Unlock()

	if heldLocks.held[lockPath] {
		return nil, fmt.Errorf("%w (%s): one process serves a snapshot directory at a time", ErrSnapshotDirInUse, dir)
	}

	heldLocks.held[lockPath] = true

	return &dirLock{path: lockPath}, nil
}

func (l *dirLock) Close() error {
	if l == nil || l.path == "" {
		return nil
	}

	heldLocks.mu.Lock()
	delete(heldLocks.held, l.path)
	heldLocks.mu.Unlock()

	l.path = ""

	return nil
}
