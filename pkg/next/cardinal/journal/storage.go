package journal

import (
	"context"
	"errors"
)

// ErrNotFound reports a segment or snapshot that the storage does not hold.
var ErrNotFound = errors.New("journal: not found")

// Storage holds a journal's bytes: log segments that only grow, and snapshots keyed by the tick
// they were taken at. It knows nothing of what the bytes mean.
//
// A journal calls its storage from one goroutine at a time while it writes, and may read from
// another while it replays, so an implementation must be safe for concurrent use.
type Storage interface {
	// Segments returns the ids of the log segments, in ascending order.
	Segments(ctx context.Context) ([]uint64, error)
	// ReadSegment returns everything appended to a segment so far. It wraps [ErrNotFound] when
	// there is no such segment.
	ReadSegment(ctx context.Context, id uint64) ([]byte, error)
	// AppendSegment adds data at the end of a segment, creating the segment if it does not exist.
	// The bytes need not survive a crash until SyncSegment returns. A new segment's existence must
	// survive one once its first SyncSegment returns.
	AppendSegment(ctx context.Context, id uint64, data []byte) error
	// SyncSegment makes everything appended to the segment so far survive a crash.
	SyncSegment(ctx context.Context, id uint64) error
	// RemoveSegment deletes a segment. Removing one that does not exist is not an error.
	RemoveSegment(ctx context.Context, id uint64) error

	// Snapshots returns the ticks snapshots are stored for, in ascending order.
	Snapshots(ctx context.Context) ([]uint64, error)
	// ReadSnapshot returns the snapshot stored for a tick. It wraps [ErrNotFound] when there is
	// none.
	ReadSnapshot(ctx context.Context, tick uint64) ([]byte, error)
	// WriteSnapshot stores a snapshot for a tick, replacing any stored for it before. The write is
	// atomic: after a crash a reader finds the old bytes, the new bytes or no snapshot, never a
	// mixture. When it returns nil the snapshot survives a crash.
	WriteSnapshot(ctx context.Context, tick uint64, data []byte) error
	// RemoveSnapshot deletes the snapshot stored for a tick. Removing one that does not exist is
	// not an error.
	RemoveSnapshot(ctx context.Context, tick uint64) error

	// Close releases what the storage holds open. The stored bytes stay.
	Close() error
}
