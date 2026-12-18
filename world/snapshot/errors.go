package snapshot

import "errors"

var (
	// ErrCorrupt reports bytes that are not an intact snapshot: the checksum does not match, the
	// framing is broken, or a section does not decode. A host falls back to the previous retained
	// snapshot.
	ErrCorrupt = errors.New("snapshot: corrupt snapshot")
	// ErrFormat reports a snapshot in a layout this build does not know: a later format version.
	ErrFormat = errors.New("snapshot: unsupported snapshot format")
	// ErrIncompatible reports a snapshot written under a world.lock the running lock does not
	// descend from: a breaking change, a sibling branch's lock, or a later protocol epoch. The
	// snapshot cannot be loaded by this build.
	ErrIncompatible = errors.New("snapshot: the snapshot was written under an incompatible world.lock")
	// ErrNewerSnapshot reports a snapshot written under a lock that descends from the running lock:
	// a later build wrote it and this one is a rollback deploy. Decode refuses it unless
	// [AllowNewer] is given.
	ErrNewerSnapshot = errors.New("snapshot: the snapshot was written by a newer build")
	// ErrNoCodec reports a store whose type has no codec bound in the world, so its values cannot
	// be encoded into or decoded from a snapshot. Bind the catalog's codecs.
	ErrNoCodec = errors.New("snapshot: no codec is bound for a stored type")
	// ErrNotBound reports a world state that holds a type the catalog does not have: the catalog
	// was bound to another schema.
	ErrNotBound = errors.New("snapshot: the catalog does not have a stored type")
	// ErrNoSnapshot reports a directory that holds no snapshot file.
	ErrNoSnapshot = errors.New("snapshot: no snapshot found")
	// ErrWriterFailed is wrapped by the error a [Writer] reports when a write fails. The writer
	// writes nothing after it, and the host must halt.
	ErrWriterFailed = errors.New("snapshot: write failed")
	// ErrCrashLoop reports a snapshot that has halted the shard [MaxHaltsPerSnapshot] times: the
	// host must stay down rather than restart from it again.
	ErrCrashLoop = errors.New("snapshot: crash loop: the shard halted repeatedly from the same snapshot")
)
