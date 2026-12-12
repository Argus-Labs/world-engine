package journal

import (
	"context"
	"fmt"
	"slices"
)

// logView reads the segments a storage holds. It keeps one segment's bytes at a time.
type logView struct {
	j *Journal
	// ctx is what the view reads the storage under, each read with the journal's timeout.
	ctx context.Context
	// ids lists every segment in storage, ascending, readable or not.
	ids []uint64
	// torn counts the bytes that followed the last whole frame of the segments read so far.
	torn int
}

// segment is one segment's contents: its header and the frames after it.
type segment struct {
	id uint64
	// size is how many bytes the segment holds, header included.
	size   int
	header segmentHeader
	frames []byte
}

func (j *Journal) view() (*logView, error) {
	return j.viewIn(context.Background())
}

// viewIn is view for a caller with a context of its own: the view's reads end when it does.
func (j *Journal) viewIn(parent context.Context) (*logView, error) {
	ctx, cancel := j.ioContextIn(parent)
	defer cancel()

	ids, err := j.storage.Segments(ctx)
	if err != nil {
		return nil, fmt.Errorf("journal: list segments: %w", err)
	}

	return &logView{j: j, ctx: parent, ids: ids}, nil
}

// load reads segment i. It reports false for a stub: a segment shorter than a header, whose
// creation a crash cut short, and in which nothing can be read. Only the segment's id and size
// are set then.
//
// A segment as long as a header that does not start with a whole one is refused. A journal
// appends the header on its own and syncs it before it appends anything else, and the write a
// crash of the process cuts short leaves fewer bytes than that. A power loss can leave the
// header's length with other bytes in it: then the segment held nothing, but it cannot be told
// from damage. Reading on past it, or reading an empty log, could drop records without a word.
func (v *logView) load(i int) (*segment, bool, error) {
	ctx, cancel := v.j.ioContextIn(v.ctx)
	defer cancel()

	data, err := v.j.storage.ReadSegment(ctx, v.ids[i])
	if err != nil {
		return nil, false, fmt.Errorf("journal: read segment %d: %w", v.ids[i], err)
	}

	payload, rest, ok := nextFrame(data)
	if !ok {
		if len(data) >= segmentHeaderLen {
			return nil, false, fmt.Errorf("%w: segment %d does not start with a header", ErrCorrupt, v.ids[i])
		}

		v.torn += len(data)

		return &segment{id: v.ids[i], size: len(data)}, false, nil
	}

	header, err := decodeSegmentHeader(payload)
	if err != nil {
		return nil, false, fmt.Errorf("segment %d: %w", v.ids[i], err)
	}

	return &segment{id: v.ids[i], size: len(data), header: header, frames: rest}, true, nil
}

// metas returns the id and base of every segment but the stubs, oldest first, and the ids of the
// stubs: segments shorter than a header. A journal syncs a segment's header before it appends
// anything else to it, so a stub is a segment whose creation a crash cut short, and it never held
// a record.
func (v *logView) metas() ([]segmentMeta, []uint64, error) {
	metas := make([]segmentMeta, 0, len(v.ids))
	torn := v.torn

	var stubs []uint64

	for i := range v.ids {
		seg, ok, err := v.load(i)
		if err != nil {
			return nil, nil, err
		}

		if ok {
			metas = append(metas, segmentMeta{id: seg.id, base: seg.header.base})
		} else {
			stubs = append(stubs, seg.id)
		}
	}

	// The bytes are counted when the segments are read for their records.
	v.torn = torn

	return metas, stubs, nil
}

// start returns the index of the segment a replay from the state after tick reads first: the
// last one whose base is at or below tick, so that no record above tick is in a segment before
// it. With no such segment it returns the first segment's index, and the replay finds out from
// the records whether the log reaches back far enough.
func (v *logView) start(tick uint64) (int, error) {
	torn := v.torn
	defer func() { v.torn = torn }()

	for i := range slices.Backward(v.ids) {
		seg, ok, err := v.load(i)
		if err != nil {
			return 0, err
		}

		if ok && seg.header.base <= tick {
			return i, nil
		}
	}

	return 0, nil
}

// end returns the last group of the log: its last record, with the markers that follow it. It
// returns nil for a log that holds no record. It reads the segments from the last one back until
// one holds a record. That is the last one, unless starts that appended nothing came after it:
// each of those left a segment with a header and no record.
func (v *logView) end() (*group, error) {
	for i := range slices.Backward(v.ids) {
		groups := v.groups(i)

		var last *group

		for {
			g, err := groups.read()
			if err != nil {
				return nil, err
			}

			if g == nil {
				break
			}

			last = g
		}

		if last != nil {
			return last, nil
		}
	}

	return nil, nil //nolint:nilnil // a log with no record is not an error
}

// group is everything the log holds about one record: the record, the markers that follow it,
// and what the next record says about the state it left.
type group struct {
	tick       uint64
	prevDigest uint64
	inputs     []rawInput
	// header is the header of the segment the record is in.
	header *segmentHeader

	// aborts counts the abort markers: the attempts at the tick that panicked.
	aborts int
	halt   bool
	reset  bool
	// marks counts the on-demand snapshot markers.
	marks int

	// post is the digest the log records for the state after the tick, when it records one: the
	// tick's commit record's, the next record's, or an on-demand snapshot marker's. postHeader is
	// the header it was written under.
	post       uint64
	postHeader *segmentHeader
	hasPost    bool
	// commit is set when the log holds the tick's commit record: the tick finished, and post is
	// the digest it left. replies are the replies to durable commands that the record holds.
	commit  bool
	replies []loggedReply

	// nextTick is the tick of the record after this one, when there is one.
	nextTick uint64
	hasNext  bool
}

// poison reports whether both attempts at the tick aborted: the tick did not happen.
func (g *group) poison() bool {
	return g.aborts >= 2
}

// superseded reports whether the record was logged again: a crash cut its tick short, and the
// recovery that followed wrote the record anew and ran it. Only the later copy counts.
func (g *group) superseded() bool {
	return g.hasNext && g.nextTick == g.tick && !g.poison()
}

// unfinished reports whether the log holds nothing that says how the tick ended: neither its
// commit record nor the markers of a halt.
func (g *group) unfinished() bool {
	return !g.commit && !g.poison()
}

// last reports whether nothing follows the group in the log.
func (g *group) last() bool {
	return !g.hasNext
}

// groupReader walks the log from a segment on and returns its groups in order.
type groupReader struct {
	view *logView
	// next is the index of the segment to read after the current one.
	next int
	seg  *segment
	rest []byte
	// cur is the group whose record has been read and whose markers may still follow.
	cur *group
	// done is set once the log's last group has been returned.
	done bool
}

func (v *logView) groups(from int) *groupReader {
	return &groupReader{view: v, next: from}
}

// read returns the next group, or nil at the end of the log.
func (r *groupReader) read() (*group, error) {
	if r.done {
		return nil, nil //nolint:nilnil // the end of the log is not an error
	}

	for {
		e, ok, err := r.entry()
		if err != nil {
			return nil, err
		}

		if !ok {
			r.done = true

			return r.cur, nil
		}

		if e.kind != kindRecord {
			if err := r.attach(&e); err != nil {
				return nil, err
			}

			continue
		}

		g := r.cur
		r.cur = &group{tick: e.tick, prevDigest: e.digest, inputs: e.inputs, header: &r.seg.header}

		if g == nil {
			continue
		}

		g.nextTick, g.hasNext = e.tick, true
		if e.tick == g.tick+1 && !g.commit {
			g.post, g.postHeader, g.hasPost = e.digest, &r.seg.header, true
		}

		return g, nil
	}
}

// attach adds a marker to the group it follows. Markers before the first record read belong to a
// record the reader did not see, and are dropped.
func (r *groupReader) attach(e *entry) error {
	g := r.cur
	if g == nil {
		return nil
	}

	if e.kind == kindSnapshot {
		g.marks++

		// The marker was written between ticks, so its digest is the state its tick left.
		if e.tick == g.tick && !g.poison() && !g.commit {
			g.post, g.postHeader, g.hasPost = e.digest, &r.seg.header, true
		}

		return nil
	}

	if e.tick != g.tick {
		return fmt.Errorf("%w: a marker of tick %d follows the record of tick %d", ErrCorrupt, e.tick, g.tick)
	}

	switch e.kind {
	case kindAbort:
		g.aborts++
	case kindHalt:
		g.halt = true
	case kindReset:
		g.reset = true
	case kindCommit:
		g.commit, g.replies = true, e.replies
		g.post, g.postHeader, g.hasPost = e.digest, &r.seg.header, true
	case kindHeader, kindRecord, kindSnapshot:
	}

	return nil
}

// entry returns the next entry of the log, moving on to the next segment when the current one
// ends. A frame that is cut short or fails its checksum ends its segment.
func (r *groupReader) entry() (entry, bool, error) {
	for {
		if r.seg != nil {
			payload, rest, ok := nextFrame(r.rest)
			if ok {
				r.rest = rest

				e, err := decodeEntry(payload)
				if err != nil {
					return e, false, fmt.Errorf("segment %d: %w", r.seg.id, err)
				}

				return e, true, nil
			}

			r.view.torn += len(r.rest)
			r.seg = nil
		}

		if r.next >= len(r.view.ids) {
			return entry{}, false, nil
		}

		seg, ok, err := r.view.load(r.next)
		if err != nil {
			return entry{}, false, err
		}

		r.next++

		if ok {
			r.seg, r.rest = seg, seg.frames
		}
	}
}

// lastKept returns the highest id in ids that is not in removed, and whether there is one. Both
// are ascending.
func lastKept(ids, removed []uint64) (uint64, bool) {
	for _, id := range slices.Backward(ids) {
		if _, gone := slices.BinarySearch(removed, id); !gone {
			return id, true
		}
	}

	return 0, false
}
