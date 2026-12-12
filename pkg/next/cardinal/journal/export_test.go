package journal

import (
	"context"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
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

// TrustInputs turns off the writer's check that every record it writes decodes again. It shows
// what that check costs, and has to be called before Recover.
func (j *Journal) TrustInputs() {
	j.hooks.trustInputs = true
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

	return d.eng.snapshot()
}

// Commit appends a commit record, as the driver does after a tick commits.
func (j *Journal) Commit(tick cardinal.TickNum, digest uint64) error {
	return j.commit(tick, digest)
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

			entries = append(entries, LogEntry{Segment: id, Kind: names[e.kind], Tick: e.tick, Inputs: len(e.inputs)})
		}
	}

	return entries, nil
}
