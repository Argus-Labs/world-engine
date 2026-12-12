package journal

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
)

// The hooks below let tests break a recovery on purpose, to show that the tests can tell.

// SetSourceHook wraps every snapshot Recover and Replay decode before the shard loads it.
func (j *Journal) SetSourceHook(f func(cardinal.StateSource) cardinal.StateSource) {
	j.hooks.source = f
}

// TrustSnapshot turns off the check of a loaded snapshot against the digest stored with it.
func (j *Journal) TrustSnapshot() {
	j.hooks.trustSnapshot = true
}

// TrustLog turns off the checks of replayed ticks against the digests in the log.
func (j *Journal) TrustLog() {
	j.hooks.trustLog = true
}

// UnboundedTypes returns, sorted, the wire names of the types the journal takes to be able to
// nest without limit: the ones whose bodies its writer decodes before it writes them.
func (j *Journal) UnboundedTypes() []string {
	return slices.Sorted(maps.Keys(j.unbounded))
}

// UnboundedAmong returns, sorted, the wire names of the types of a schema whose values can nest
// without limit.
func UnboundedAmong(types []wire.Type) []string {
	return slices.Sorted(maps.Keys(unboundedTypes(types)))
}

// The invalidations a replay owes history, for SkipInvalidation.
const (
	SnapshotTickInvalidation = skipSnapshotTick
	AbortInvalidation        = skipAbort
	MarkInvalidation         = skipMark
)

// SkipInvalidation makes Recover and Replay leave out one kind of invalidation.
func (j *Journal) SkipInvalidation(which skipInvalidation) {
	j.hooks.skip |= which
}

// SetHook has the file storage call f at named points inside its writes, and split every write in
// two with a point between the halves. A crash test kills its process from f.
func (s *FileStorage) SetHook(f func(point string)) {
	s.hook = f
}

// TakeSnapshot does what the driver does at a snapshot tick, whether or not the tick the shard is
// at has a snapshot already: it encodes the state and hands it to the writer.
func (d *Driver) TakeSnapshot() error {
	d.j.hasSnap = false

	return d.eng.snapshot(nil)
}

// Commit appends a commit record of a tick that answered no durable command, as the driver does
// after such a tick commits.
func (j *Journal) Commit(tick cardinal.TickNum, digest uint64) error {
	return j.commit(tick, digest, nil, nil)
}

// CommitTick appends the commit record of a tick that ran inputs and gave replies, as the driver
// does after the tick commits.
func (j *Journal) CommitTick(
	tick cardinal.TickNum, digest uint64, inputs []cardinal.Input, replies []cardinal.Reply,
) error {
	return j.commit(tick, digest, inputs, replies)
}

// CommitLen returns the length commitLen gives the payload of a commit record, and the length of
// the payload appendCommit writes.
func CommitLen(tick uint64, durable []int, replies []cardinal.Reply) (int, int) {
	return commitLen(tick, durable, replies), len(appendCommit(nil, tick, 0, durable, replies)) - frameHeaderLen
}

// CommitKind is the first byte of a commit record's payload.
const CommitKind = byte(kindCommit)

// SegmentHeaderLen returns the length the journal takes a segment header's frame to have, and the
// length of one.
func SegmentHeaderLen() (int, int) {
	return segmentHeaderLen, len(appendSegmentHeader(nil, &segmentHeader{}))
}

// Frame returns payload in a frame of its own, with the length and checksum a reader expects.
func Frame(payload []byte) []byte {
	b, start := beginFrame(nil)
	b = append(b, payload...)
	endFrame(b, start)

	return b
}

// RecordFrame returns the frame of a record with no inputs, and AbortFrame the frame of an abort
// marker: what a test needs to write a log that no journal would.
func RecordFrame(tick, prevDigest uint64) []byte {
	b, start := beginRecord(nil, tick, prevDigest, 0)
	endFrame(b, start)

	return b
}

// AbortFrame returns the frame of an abort marker for a tick.
func AbortFrame(tick uint64) []byte {
	return appendMarker(nil, kindAbort, tick, 0)
}

// Payloads returns the payload of every whole frame at the start of data.
func Payloads(data []byte) [][]byte {
	var payloads [][]byte

	for {
		payload, rest, ok := nextFrame(data)
		if !ok {
			return payloads
		}

		payloads = append(payloads, payload)
		data = rest
	}
}

// Seal appends a snapshot envelope's checksum to b.
func Seal(b []byte) []byte {
	return sealEnvelope(b)
}

// SnapshotChecksumLen is the length of the checksum that ends a stored snapshot.
const SnapshotChecksumLen = envelopeCRCLen

// FrameEnds returns the offsets in a run of frames at which a whole frame ends.
func FrameEnds(data []byte) []int {
	var ends []int

	rest := data

	for {
		_, after, ok := nextFrame(rest)
		if !ok {
			return ends
		}

		rest = after
		ends = append(ends, len(data)-len(rest))
	}
}

// LogEntry is one frame of the log, for tests that look at what was journaled.
type LogEntry struct {
	Segment uint64
	Kind    string
	Tick    uint64
	Inputs  int
	// Acks and Unknown count, among a record's inputs, the ones logged as acknowledgements of an
	// outbox message and the ones logged as a body of a type the shard has not registered.
	Acks    int
	Unknown int
	// Replies are a commit record's replies to durable commands, each as "input code message".
	Replies []string
}

// ReadLog returns every whole frame the storage's segments hold, in order.
func ReadLog(ctx context.Context, storage Storage) ([]LogEntry, error) {
	ids, err := storage.Segments(ctx)
	if err != nil {
		return nil, err
	}

	names := map[entryKind]string{
		kindHeader: "header", kindRecord: "record", kindAbort: "abort", kindHalt: "halt", kindReset: "reset",
		kindSnapshot: "snapshot", kindCommit: "commit",
	}

	var entries []LogEntry

	for _, id := range ids {
		data, err := storage.ReadSegment(ctx, id)
		if err != nil {
			return nil, err
		}

		payload, rest, ok := nextFrame(data)
		if !ok {
			continue
		}

		header, err := decodeSegmentHeader(payload)
		if err != nil {
			return nil, err
		}

		entries = append(entries, LogEntry{Segment: id, Kind: "header", Tick: header.base})

		for {
			payload, rest, ok = nextFrame(rest)
			if !ok {
				break
			}

			e, err := decodeEntry(payload)
			if err != nil {
				return nil, err
			}

			entry := LogEntry{Segment: id, Kind: names[e.kind], Tick: e.tick, Inputs: len(e.inputs)}

			for _, r := range e.replies {
				entry.Replies = append(entry.Replies, fmt.Sprintf("%d %s %s", r.input, r.code, r.message))
			}

			for i := range e.inputs {
				switch in := &e.inputs[i]; {
				case in.ack:
					entry.Acks++
				case in.typeID == 0:
					entry.Unknown++
				}
			}

			entries = append(entries, entry)
		}
	}

	return entries, nil
}
