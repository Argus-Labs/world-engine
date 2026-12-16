package journal

import (
	"errors"
	"fmt"

	"github.com/argus-labs/world-engine/world"
)

var (
	// ErrFailed is returned once the journal has stopped because its storage failed. The cause is
	// wrapped with it. A failed journal accepts nothing more: the host stops the shard.
	ErrFailed = errors.New("journal: the journal has failed")
	// ErrClosed is returned by a journal that has been closed.
	ErrClosed = errors.New("journal: the journal is closed")
	// ErrNotRecovered is returned by a call that needs Recover to have run first.
	ErrNotRecovered = errors.New("journal: Recover has not run")
	// ErrRecovered is returned by a second call to Recover.
	ErrRecovered = errors.New("journal: Recover has already run")
	// ErrOptions reports options that cannot be used.
	ErrOptions = errors.New("journal: invalid options")
	// ErrFrameTooLarge is returned by Append when an encoded tick record exceeds the frame size
	// limit that recovery will read.
	ErrFrameTooLarge = errors.New("journal: record exceeds maximum frame length")
	// ErrNoSnapshot reports a storage that holds snapshots none of which can be loaded, or a log
	// with records and no snapshot to replay them from. A journal writes a snapshot before its
	// first record, so this is damaged storage, and starting the shard afresh would drop its
	// history.
	ErrNoSnapshot = errors.New("journal: no usable snapshot")
	// ErrConfigMismatch reports a log or snapshot written under another tick rate or genesis
	// time than the shard's. It is another shard's storage, or the shard's options changed.
	ErrConfigMismatch = errors.New("journal: written under another tick rate or genesis time")
	// ErrBuildMismatch reports, under Options.Strict or during versioned recovery, a record from a build
	// whose schema hash, config hash or simulation version differs from this one.
	ErrBuildMismatch = errors.New("journal: written by another build")
	// ErrDigest reports a snapshot that loaded into a state with another digest than the one it
	// was written at: the snapshot does not hold the state its shard had.
	ErrDigest = errors.New("journal: a snapshot does not load to the state it was written at")
	// ErrPruned reports a Replay of ticks the storage no longer holds the snapshot or the records
	// for: retention dropped them. See Options.KeepSnapshots.
	ErrPruned = errors.New("journal: the ticks asked for are no longer in storage")
	// ErrPastEnd reports a Replay asked to go beyond the last tick the log holds.
	ErrPastEnd = errors.New("journal: the log ends before the tick asked for")
	// ErrSimVersion reports a Recover, by a build that knows its simulation version
	// (Options.SimVersion), of a log whose unapplied history another version wrote: records after
	// the snapshot the recovery starts from, which this build would run in place of the build
	// that wrote them. The error is a *SimVersionError, whose message says what to do.
	ErrSimVersion = errors.New("journal: the log holds history another simulation version has to replay")
	// ErrLockRevision reports a stored snapshot written under a world.lock revision that is
	// not in the history of this build's lock: the lock that wrote it was generated separately
	// from this build's (a sibling, which may give one type ID to another type of the same
	// shape), or descends from it. Nothing in the state tells such a snapshot apart, so it is
	// not loaded, and the recovery or replay stops.
	ErrLockRevision = errors.New("journal: a snapshot was written under a lock this build's lock does not descend from")
	// ErrOpenTail reports a Replay that reached the log's last record, found no outcome of its
	// tick after it (neither the tick's commit record nor the markers of a halt), and saw the tick
	// abort. A record is logged before its tick runs and the marker of an abort after, so this is
	// what a process leaves that stopped in between, and the log of a shard that is running such
	// a tick. It is not a divergence: the log says nothing the replay contradicts. Every tick
	// before that one was reproduced, the tick itself is counted in none of the Checks, and a
	// recovery of the storage runs the tick again and logs how it ends. The error wraps the
	// abort.
	ErrOpenTail = errors.New("journal: the log's last tick aborts, and the log ends before saying how the tick ended")
	// ErrLoggedReply marks a reply restored from a legacy commit record when replaying
	// another build's tick. The record carries the code and message but no Go error.
	ErrLoggedReply = errors.New("journal: reply restored from a legacy commit record")
)

// SimVersionError is the error Recover returns when the history it would replay was written by
// another simulation version. It matches ErrSimVersion. Recover has replayed and written nothing.
//
// The way through is the one an upgrade takes: start the build that wrote the history on the same
// storage, let it recover and stop it cleanly. Its stop writes a snapshot, after which the log
// holds nothing to replay, and a build of any version may start from a snapshot.
type SimVersionError struct {
	// Tick is the first tick after the snapshot whose record another version wrote, and Snapshot
	// the tick of the snapshot the recovery would start from.
	Tick     world.TickNum
	Snapshot world.TickNum
	// Logged is the version that wrote the record, and Running this build's. A zero Logged is a
	// build that did not know its version.
	Logged  [32]byte
	Running [32]byte
}

// Error implements error.
func (e *SimVersionError) Error() string {
	return fmt.Sprintf(
		"journal: tick %d, after the snapshot of tick %d, was logged by simulation version %x and this "+
			"build is version %x: a build replays only the history it wrote. Start the build that wrote "+
			"the log on this storage, let it recover and stop it cleanly, which writes a snapshot that "+
			"leaves nothing to replay; then start this build",
		e.Tick, e.Snapshot, e.Logged[:8], e.Running[:8],
	)
}

// Is makes [errors.Is] match ErrSimVersion.
func (e *SimVersionError) Is(target error) bool {
	return target == ErrSimVersion
}
