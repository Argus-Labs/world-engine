package journal

import (
	"context"
	"errors"
	"fmt"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// ErrEmpty is returned by [Journal.Range] when the storage holds no tick that [Journal.Replay]
// could reproduce: it holds nothing, as before a journal's first start; or what the first start
// left, a snapshot and no record; or records, none of them after the oldest snapshot.
var ErrEmpty = errors.New("journal: the log holds no tick that can be replayed")

// Range returns the first and the last tick [Journal.Replay] can reproduce from what the storage
// holds now: the bounds of Replay's from and to. With first <= from <= to <= last, Replay has a
// snapshot to start from and a log that reaches to, and returns neither ErrPruned nor ErrPastEnd.
//
// first is the lowest from: one more than the tick of the oldest usable snapshot, because a
// replay starts from the state a snapshot holds. A Replay from a tick below it returns ErrPruned,
// except that Replay takes a from of zero for one. last is the highest to: the tick of the last
// record in the log, or the tick before that when the record is of a tick that halted the shard,
// which did not happen and which a replay passes over. A Replay to a tick above it returns
// ErrPastEnd.
//
// A storage with no such tick returns [ErrEmpty]. A log that has records and no usable snapshot
// returns ErrNoSnapshot, and a storage written under another tick rate or genesis time, which
// Replay refuses, returns ErrConfigMismatch.
//
// Range reads the end of the log, and the stored snapshots from the oldest on until one is
// usable: stored under its own tick, and whole by its checksum. It has no shard to load a
// snapshot into, so it does not decode the state, and it does not read the ticks in between.
// What is wrong there is Replay's to report: a snapshot that passes its checksum and does not
// load is passed over by Replay too, which may then find none and return ErrPruned after all.
//
// Like Replay, Range only reads the storage, and may be called at any time from Open until the
// journal is closed, before Recover too. Close closes the storage, and a [FileStorage] that is
// closed reads nothing. The answer is true of the moment it was read:
//
//   - a record is counted once the writer has written it, so last can be behind the shard, and
//     [Journal.Sync] comes first for a caller that wants everything appended to be counted;
//   - a record is logged before its tick runs, so last can be the tick the shard is running, or
//     the one a process died in; a host that replays the log of a shard it is driving goes no
//     further than the tick the shard has finished;
//   - retention removes the oldest snapshot when a new one is written, and first moves up.
func (j *Journal) Range(ctx context.Context) (cardinal.TickNum, cardinal.TickNum, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, fmt.Errorf("journal: range: %w", err)
	}

	view, err := j.viewIn(ctx)
	if err != nil {
		return 0, 0, err
	}

	end, err := view.end()
	if err != nil {
		return 0, 0, err
	}

	if end == nil {
		return 0, 0, fmt.Errorf("%w: it has no record", ErrEmpty)
	}

	if end.tick == 0 {
		// Ticks are numbered from one, and nothing a journal wrote says otherwise.
		return 0, 0, fmt.Errorf("%w: the log's last record is of tick 0", ErrCorrupt)
	}

	if int(end.header.tickRate) != j.opts.Shard.TickRate || end.header.genesis != j.genesis() {
		return 0, 0, fmt.Errorf("journal: the record of tick %d: %w", end.tick, ErrConfigMismatch)
	}

	last := end.tick
	if end.poison() {
		// The tick halted the shard. A replay does not run it, and ends at the tick before.
		last--
	}

	snapshot, found, err := j.oldestSnapshot(ctx)
	if err != nil {
		return 0, 0, err
	}

	if !found {
		return 0, 0, fmt.Errorf("%w: the log has records through tick %d", ErrNoSnapshot, end.tick)
	}

	if last <= snapshot {
		return 0, 0, fmt.Errorf(
			"%w: it ends at tick %d, and the oldest snapshot is of tick %d", ErrEmpty, last, snapshot,
		)
	}

	return cardinal.TickNum(snapshot + 1), cardinal.TickNum(last), nil
}

// oldestSnapshot returns the tick of the oldest stored snapshot a replay can start from. It
// checks what can be checked without a shard to load the state into: that the snapshot is stored
// under its own tick, passes its checksum, and was written under this journal's tick rate and
// genesis time.
func (j *Journal) oldestSnapshot(parent context.Context) (uint64, bool, error) {
	ctx, cancel := j.ioContextIn(parent)
	defer cancel()

	ticks, err := j.storage.Snapshots(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("journal: list snapshots: %w", err)
	}

	for _, tick := range ticks {
		usable, err := j.usableSnapshot(parent, tick)
		if err != nil {
			return 0, false, err
		}

		if usable {
			return tick, true, nil
		}
	}

	return 0, false, nil
}

func (j *Journal) usableSnapshot(parent context.Context, tick uint64) (bool, error) {
	ctx, cancel := j.ioContextIn(parent)
	defer cancel()

	data, err := j.storage.ReadSnapshot(ctx, tick)
	if errors.Is(err, ErrNotFound) {
		// Retention removed it between the listing and the read.
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("journal: read snapshot %d: %w", tick, err)
	}

	// A snapshot that is damaged, or is not the one its name says, is passed over, as Replay
	// passes over it.
	env, err := decodeEnvelope(data)
	if err != nil || env.tick != tick {
		return false, nil
	}

	if int(env.tickRate) != j.opts.Shard.TickRate || env.genesis != j.genesis() {
		return false, fmt.Errorf("journal: snapshot %d: %w", tick, ErrConfigMismatch)
	}

	return true, nil
}
