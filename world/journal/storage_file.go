package journal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	segmentSuffix  = ".seg"
	snapshotSuffix = ".snap"
	tempSuffix     = ".tmp"
	// lockName is the file a storage locks to have its directory to itself. It is empty.
	lockName = "LOCK"

	filePerm = 0o600
	dirPerm  = 0o750
)

// ErrLocked is returned by [NewFileStorage] for a directory another storage has open, in this
// process or in another.
var ErrLocked = errors.New("journal: the directory is locked by another file storage")

// FileStorage is a [Storage] in one directory of the local file system. A segment is a file named
// by its id, twenty digits and ".seg"; a snapshot is a file named by its tick, twenty digits and
// ".snap", so that a listing sorted by name is sorted by tick.
//
// What survives a crash, and when:
//
//   - AppendSegment writes to the operating system and does not sync. The bytes survive the
//     death of the process from then on, and the death of the machine from the next SyncSegment.
//   - SyncSegment syncs the file, and the directory too the first time, so that a new segment's
//     name is as durable as its bytes.
//   - WriteSnapshot writes a temporary file, syncs it, renames it over the snapshot's name and
//     syncs the directory. A reader finds the old snapshot or the new one, never part of one.
//     Temporary files a crash left behind are removed when the directory is next opened.
//   - Removing does not sync the directory. A removed file that a crash brings back is removed
//     again by the journal's next retention pass.
//
// A directory belongs to one storage at a time, and so to one journal. [NewFileStorage] takes an
// exclusive flock(2) on a file named LOCK in the directory, without waiting, and fails with
// [ErrLocked] when another storage holds it, whether that one is in another process or in this
// one. The lock is held until [FileStorage.Close], which a journal calls when it is closed, or
// until the process dies, when the kernel gives it up: a start after a crash is not refused. A
// second process cannot read the directory through a storage of its own either, while the first
// has it. The lock is advisory, as flock is: it stops another FileStorage, and nothing else.
//
// After Close every method but Close fails with an error that wraps [os.ErrClosed]: a storage
// that has given up its lock does not touch the directory again.
//
// The contexts are not consulted: a call to the local file system cannot be interrupted, and a
// write abandoned half way would be a write the journal could not reason about.
type FileStorage struct {
	dir string
	// closed is set by Close, under mu. The methods that only read look at it without mu, so
	// that a replay does not wait for a write.
	closed atomic.Bool

	// mu is held by every method that changes the directory, and by Close: a write that has
	// started finishes before the lock is given up.
	mu sync.Mutex
	// lock is the open lock file, which holds the flock. It is nil once the storage is closed.
	lock *os.File
	// active is the segment being appended to, kept open between appends.
	active   *os.File
	activeID uint64
	// named is set once the directory entry of the active segment has been synced.
	named bool
	// hook is called at named points inside a write. Crash tests kill the process from it.
	hook func(point string)
}

var _ Storage = (*FileStorage)(nil)

// NewFileStorage opens a directory as a storage, creating it if it does not exist, and locks it.
// It wraps [ErrLocked] when another storage has the directory, and has then changed nothing in
// it. The caller closes the storage it gets, or the journal it gives the storage to.
func NewFileStorage(dir string) (*FileStorage, error) {
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("journal: create %s: %w", dir, err)
	}

	// The lock comes before anything else is touched: the temporary file removed below may be
	// the snapshot the storage that holds the lock is in the middle of writing.
	lock, err := lockFile(filepath.Join(dir, lockName))
	if err != nil {
		return nil, fmt.Errorf("journal: lock %s: %w", dir, err)
	}

	if err := removeTemporary(dir); err != nil {
		return nil, errors.Join(err, unlockFile(lock))
	}

	return &FileStorage{dir: dir, lock: lock}, nil
}

// removeTemporary removes the temporary files a crash in the middle of a snapshot write left.
func removeTemporary(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("journal: read %s: %w", dir, err)
	}

	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), tempSuffix) {
			continue
		}

		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return fmt.Errorf("journal: remove a leftover temporary file: %w", err)
		}
	}

	return nil
}

// usable returns an error once the storage is closed. A method that changes the directory calls
// it with mu held, so that Close cannot come between the check and the change.
func (s *FileStorage) usable() error {
	if s.closed.Load() {
		return fmt.Errorf("journal: the file storage of %s is closed: %w", s.dir, os.ErrClosed)
	}

	return nil
}

func (s *FileStorage) at(point string) {
	if s.hook != nil {
		s.hook(point)
	}
}

// split returns where a write of n bytes is cut in two. A crash test cuts every write in half, to
// be able to die between the halves and leave a frame half written. Otherwise the write is whole:
// the first part is empty.
func (s *FileStorage) split(n int) int {
	if s.hook == nil {
		return 0
	}

	return n / 2
}

func fileName(n uint64, suffix string) string {
	return fmt.Sprintf("%020d%s", n, suffix)
}

func (s *FileStorage) path(n uint64, suffix string) string {
	return filepath.Join(s.dir, fileName(n, suffix))
}

// list returns the numbers of the files with the given suffix, ascending. A file whose name is
// not one the storage would have given it is not the storage's, and is left out.
func (s *FileStorage) list(suffix string) ([]uint64, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("journal: read %s: %w", s.dir, err)
	}

	var numbers []uint64

	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), suffix)
		if !ok {
			continue
		}

		n, err := strconv.ParseUint(name, 10, 64)
		if err != nil || fileName(n, suffix) != entry.Name() {
			continue
		}

		numbers = append(numbers, n)
	}

	slices.Sort(numbers)

	return numbers, nil
}

func (s *FileStorage) read(n uint64, suffix string) ([]byte, error) {
	data, err := os.ReadFile(s.path(n, suffix))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, s.path(n, suffix))
	}

	if err != nil {
		return nil, fmt.Errorf("journal: %w", err)
	}

	return data, nil
}

func remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("journal: %w", err)
	}

	return nil
}

// syncDir makes the directory's entries survive a crash.
func (s *FileStorage) syncDir() error {
	dir, err := os.Open(s.dir)
	if err != nil {
		return fmt.Errorf("journal: %w", err)
	}

	err = dir.Sync()

	return errors.Join(err, dir.Close())
}

// Segments implements [Storage].
func (s *FileStorage) Segments(context.Context) ([]uint64, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}

	return s.list(segmentSuffix)
}

// ReadSegment implements [Storage].
func (s *FileStorage) ReadSegment(_ context.Context, id uint64) ([]byte, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}

	return s.read(id, segmentSuffix)
}

// open makes id the active segment. When create is false, a missing segment returns ErrNotFound.
// The caller holds s.mu.
func (s *FileStorage) open(id uint64, create bool) error {
	if s.active != nil && s.activeID == id {
		return nil
	}

	if s.active != nil {
		active := s.active
		s.active = nil

		if err := active.Close(); err != nil {
			return fmt.Errorf("journal: %w", err)
		}
	}

	flags := os.O_WRONLY | os.O_APPEND
	if create {
		flags |= os.O_CREATE
	}

	file, err := os.OpenFile(s.path(id, segmentSuffix), flags, filePerm)
	if err != nil {
		if !create && errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("journal: segment %d: %w", id, ErrNotFound)
		}

		return fmt.Errorf("journal: %w", err)
	}

	s.active, s.activeID, s.named = file, id, false
	s.at("segment:opened")

	return nil
}

// AppendSegment implements [Storage].
func (s *FileStorage) AppendSegment(_ context.Context, id uint64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.usable(); err != nil {
		return err
	}

	if err := s.open(id, true); err != nil {
		return err
	}

	s.at("append:before")

	half := s.split(len(data))
	if half > 0 {
		if _, err := s.active.Write(data[:half]); err != nil {
			return fmt.Errorf("journal: %w", err)
		}

		s.at("append:middle")
	}

	if _, err := s.active.Write(data[half:]); err != nil {
		return fmt.Errorf("journal: %w", err)
	}

	s.at("append:after")

	return nil
}

// SyncSegment implements [Storage].
func (s *FileStorage) SyncSegment(_ context.Context, id uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.usable(); err != nil {
		return err
	}

	if err := s.open(id, false); err != nil {
		return err
	}

	s.at("sync:before")

	if err := s.active.Sync(); err != nil {
		return fmt.Errorf("journal: %w", err)
	}

	if !s.named {
		if err := s.syncDir(); err != nil {
			return err
		}

		s.named = true
	}

	s.at("sync:after")

	return nil
}

// RemoveSegment implements [Storage].
func (s *FileStorage) RemoveSegment(_ context.Context, id uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.usable(); err != nil {
		return err
	}

	if s.active != nil && s.activeID == id {
		err := s.active.Close()
		s.active = nil

		if err != nil {
			return fmt.Errorf("journal: %w", err)
		}
	}

	return remove(s.path(id, segmentSuffix))
}

// Snapshots implements [Storage].
func (s *FileStorage) Snapshots(context.Context) ([]uint64, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}

	return s.list(snapshotSuffix)
}

// ReadSnapshot implements [Storage].
func (s *FileStorage) ReadSnapshot(_ context.Context, tick uint64) ([]byte, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}

	return s.read(tick, snapshotSuffix)
}

// WriteSnapshot implements [Storage].
func (s *FileStorage) WriteSnapshot(_ context.Context, tick uint64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.usable(); err != nil {
		return err
	}

	path := s.path(tick, snapshotSuffix)
	temp := path + tempSuffix

	if err := s.writeTemp(temp, data); err != nil {
		return errors.Join(fmt.Errorf("journal: %w", err), remove(temp))
	}

	s.at("snapshot:synced")

	if err := os.Rename(temp, path); err != nil {
		return errors.Join(fmt.Errorf("journal: %w", err), remove(temp))
	}

	s.at("snapshot:renamed")

	if err := s.syncDir(); err != nil {
		return err
	}

	s.at("snapshot:done")

	return nil
}

// writeTemp writes data to a new file at path and syncs it.
func (s *FileStorage) writeTemp(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, filePerm)
	if err != nil {
		return err
	}

	s.at("snapshot:created")

	half := s.split(len(data))
	if half > 0 {
		_, err = file.Write(data[:half])
		if err == nil {
			s.at("snapshot:middle")
		}
	}

	if err == nil {
		_, err = file.Write(data[half:])
	}

	if err == nil {
		s.at("snapshot:written")

		err = file.Sync()
	}

	return errors.Join(err, file.Close())
}

// RemoveSnapshot implements [Storage].
func (s *FileStorage) RemoveSnapshot(_ context.Context, tick uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.usable(); err != nil {
		return err
	}

	return remove(s.path(tick, snapshotSuffix))
}

// Close implements [Storage]. It closes the open segment and gives up the lock on the directory,
// which another storage can then open. Closing a second time does nothing.
func (s *FileStorage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed.Swap(true) {
		return nil
	}

	var err error

	if s.active != nil {
		err = s.active.Close()
		s.active = nil
	}

	// The lock goes last: until here the directory was this storage's.
	err = errors.Join(err, unlockFile(s.lock))
	s.lock = nil

	if err != nil {
		return fmt.Errorf("journal: close the file storage of %s: %w", s.dir, err)
	}

	return nil
}
