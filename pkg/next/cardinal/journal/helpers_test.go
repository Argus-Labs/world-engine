package journal_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// outcome is everything a tick produced, reduced to one hash per part so that two runs can be
// compared tick by tick and a difference names the part it is in.
type outcome struct {
	Tick       cardinal.TickNum
	Digest     uint64
	Tables     uint64
	Singletons uint64
	Queues     uint64
	Events     uint64
	// Outbox is the messages the tick posted and the ones its acknowledgements removed.
	Outbox   uint64
	Entities uint64
	Replies  uint64
}

// hasher hashes the parts of a TickResult. Rows, events and messages are hashed by their wire
// encoding.
type hasher struct {
	catalog *wire.Catalog
	buf     []byte
}

func (h *hasher) reset() {
	h.buf = h.buf[:0]
}

func (h *hasher) sum() uint64 {
	f := fnv.New64a()
	_, _ = f.Write(h.buf)
	h.reset()

	return f.Sum64()
}

func (h *hasher) str(s string) {
	h.buf = binary.AppendUvarint(h.buf, uint64(len(s)))
	h.buf = append(h.buf, s...)
}

func (h *hasher) num(v uint64) {
	h.buf = binary.LittleEndian.AppendUint64(h.buf, v)
}

func (h *hasher) entities(list []cardinal.Entity) {
	h.num(uint64(len(list)))

	for _, e := range list {
		h.num(uint64(e))
	}
}

func (h *hasher) value(tb testing.TB, entry *cardinal.SchemaEntry, encode func(codec *wire.RowCodec, b []byte) []byte) {
	tb.Helper()

	bound, ok := h.catalog.ByType(entry.Type)
	require.True(tb, ok, entry.Name)

	at := len(h.buf)
	h.buf = encode(bound.Codec, h.buf)
	h.num(uint64(len(h.buf) - at))
}

// message adds one outbox message: its ID, where it goes and what it says.
func (h *hasher) message(tb testing.TB, msg cardinal.OutboxMessage) {
	tb.Helper()

	h.num(uint64(msg.ID.Tick))
	h.num(uint64(msg.ID.Seq))
	h.str(string(msg.To))
	h.str(msg.Entry.Name)
	h.value(tb, msg.Entry, func(codec *wire.RowCodec, b []byte) []byte { return codec.Append(b, msg.Body) })
}

// outboxOf reduces what a shard's outboxes hold, and returns how many messages that is.
func (h *hasher) outboxOf(tb testing.TB, shard *cardinal.Shard) (uint64, int) {
	tb.Helper()

	view := shard.View()
	held := 0

	h.reset()

	for i := range view.Outboxes() {
		box := view.Outbox(i)
		h.str(box.Entry().Name)
		h.num(uint64(box.Len()))

		for at := range box.Len() {
			h.message(tb, box.Message(at))
		}

		held += box.Len()
	}

	return h.sum(), held
}

// outcomeOf reduces a tick's result.
func (h *hasher) outcomeOf(tb testing.TB, res cardinal.TickResult) outcome {
	tb.Helper()

	out := outcome{Tick: res.Tick, Digest: res.Digest}
	changes := &res.Changes

	h.reset()
	h.num(boolNum(changes.Reset))

	for i := range changes.Tables {
		table := &changes.Tables[i]
		h.str(table.Name)

		for _, rows := range [][]cardinal.Row{table.Inserted, table.Updated} {
			h.num(uint64(len(rows)))

			for _, row := range rows {
				h.num(uint64(row.Entity))
				h.value(tb, table.Entry, func(codec *wire.RowCodec, b []byte) []byte {
					return codec.Append(b, row.Ptr)
				})
			}
		}

		h.entities(table.Deleted)
		h.entities(table.Urgent)
	}

	out.Tables = h.sum()

	for _, single := range changes.Singletons {
		h.str(single.Name)
		h.value(tb, single.Entry, func(codec *wire.RowCodec, b []byte) []byte { return codec.Append(b, single.Ptr) })
	}

	out.Singletons = h.sum()

	for _, queue := range changes.Queues {
		h.str(queue.Name)
		h.num(uint64(queue.Popped))
		h.num(uint64(queue.Pushed))

		for i := range queue.Pushed {
			h.value(tb, queue.Entry, func(codec *wire.RowCodec, b []byte) []byte {
				return codec.Append(b, queue.At(i))
			})
		}
	}

	out.Queues = h.sum()

	for _, batch := range changes.Events {
		h.str(batch.Name)
		h.num(uint64(batch.Count))

		for i := range batch.Count {
			h.value(tb, batch.Entry, func(codec *wire.RowCodec, b []byte) []byte {
				return codec.Append(b, batch.At(i))
			})
		}
	}

	out.Events = h.sum()

	h.num(uint64(len(changes.Outbox)))

	for _, msg := range changes.Outbox {
		h.message(tb, msg)
	}

	h.num(uint64(len(changes.OutboxAcked)))

	for _, id := range changes.OutboxAcked {
		h.num(uint64(id.Tick))
		h.num(uint64(id.Seq))
	}

	out.Outbox = h.sum()

	h.entities(changes.Spawned)
	h.entities(changes.Destroyed)
	out.Entities = h.sum()

	for _, reply := range res.Replies {
		h.num(reply.Seq)
		h.str(string(reply.Sender))
		h.str(string(reply.Code))
		h.str(reply.Message)
		h.str(fmt.Sprint(reply.Err))
	}

	out.Replies = h.sum()

	return out
}

func boolNum(b bool) uint64 {
	if b {
		return 1
	}

	return 0
}

// tape records every write a journal makes to its storage, in order, so that a test can rebuild
// the storage as it was at any moment of the run, and as it would have been had the process died
// part way through a write.
type tape struct {
	*journal.MemStorage

	mu     sync.Mutex
	events []tapeEvent
}

type tapeKind uint8

const (
	tapeAppend tapeKind = iota + 1
	tapeSync
	tapeSnapshot
	tapeRemoveSegment
	tapeRemoveSnapshot
	// tapeNote is not a write: it records what the journal claimed at that moment.
	tapeNote
)

type tapeEvent struct {
	kind tapeKind
	id   uint64
	data []byte
	// durable is the watermark a tapeNote recorded, and tick the tick the shard was at.
	durable cardinal.TickNum
	tick    cardinal.TickNum
}

func newTape() *tape {
	return &tape{MemStorage: journal.NewMemStorage()}
}

func (t *tape) record(e tapeEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.events = append(t.events, e)
}

func (t *tape) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	t.record(tapeEvent{kind: tapeAppend, id: id, data: slices.Clone(data)})

	return t.MemStorage.AppendSegment(ctx, id, data)
}

func (t *tape) SyncSegment(ctx context.Context, id uint64) error {
	t.record(tapeEvent{kind: tapeSync, id: id})

	return t.MemStorage.SyncSegment(ctx, id)
}

func (t *tape) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	t.record(tapeEvent{kind: tapeSnapshot, id: tick, data: slices.Clone(data)})

	return t.MemStorage.WriteSnapshot(ctx, tick, data)
}

func (t *tape) RemoveSegment(ctx context.Context, id uint64) error {
	t.record(tapeEvent{kind: tapeRemoveSegment, id: id})

	return t.MemStorage.RemoveSegment(ctx, id)
}

func (t *tape) RemoveSnapshot(ctx context.Context, tick uint64) error {
	t.record(tapeEvent{kind: tapeRemoveSnapshot, id: tick})

	return t.MemStorage.RemoveSnapshot(ctx, tick)
}

// note records the journal's watermark and the shard's tick between two writes.
func (t *tape) note(durable, tick cardinal.TickNum) {
	t.record(tapeEvent{kind: tapeNote, durable: durable, tick: tick})
}

func (t *tape) snapshot() []tapeEvent {
	t.mu.Lock()
	defer t.mu.Unlock()

	return slices.Clone(t.events)
}

// rebuild returns a storage holding the first n events, and of event n, when it is an append,
// its first cut bytes.
func rebuild(tb testing.TB, events []tapeEvent, n, cut int) *journal.MemStorage {
	tb.Helper()

	return replayOnto(tb, journal.NewMemStorage(), events, n, cut)
}

// replayOnto makes the first n events happen to a storage, and of event n, when it is an append,
// its first cut bytes. It returns the storage.
func replayOnto(tb testing.TB, storage *journal.MemStorage, events []tapeEvent, n, cut int) *journal.MemStorage {
	tb.Helper()

	ctx := context.Background()

	apply := func(e tapeEvent, data []byte) {
		var err error

		switch e.kind {
		case tapeAppend:
			err = storage.AppendSegment(ctx, e.id, data)
		case tapeSync:
			err = storage.SyncSegment(ctx, e.id)
		case tapeSnapshot:
			err = storage.WriteSnapshot(ctx, e.id, data)
		case tapeRemoveSegment:
			err = storage.RemoveSegment(ctx, e.id)
		case tapeRemoveSnapshot:
			err = storage.RemoveSnapshot(ctx, e.id)
		case tapeNote:
		}

		require.NoError(tb, err)
	}

	for _, e := range events[:n] {
		apply(e, e.data)
	}

	if cut > 0 && n < len(events) && events[n].kind == tapeAppend {
		apply(events[n], events[n].data[:cut])
	}

	return storage
}

// cutLastCommit removes the commit record that ends the storage's last segment and returns its
// tick. The storage is then as a crash leaves it that comes after a tick's record was written and
// before its commit record was, which waits for the next tick's batch: the log does not say how
// the last tick ended.
func cutLastCommit(tb testing.TB, storage *journal.MemStorage) cardinal.TickNum {
	tb.Helper()

	ctx := testContext(tb)

	ids, err := storage.Segments(ctx)
	require.NoError(tb, err)
	require.NotEmpty(tb, ids)

	id := ids[len(ids)-1]

	data, err := storage.ReadSegment(ctx, id)
	require.NoError(tb, err)

	ends, payloads := journal.FrameEnds(data), journal.Payloads(data)
	require.GreaterOrEqual(tb, len(payloads), 2, "segment %d holds nothing after its header", id)

	last := payloads[len(payloads)-1]
	require.Equal(tb, journal.CommitKind, last[0], "segment %d does not end with a commit record", id)

	tick, n := binary.Uvarint(last[1:])
	require.Positive(tb, n)

	require.NoError(tb, storage.RemoveSegment(ctx, id))
	require.NoError(tb, storage.AppendSegment(ctx, id, data[:ends[len(ends)-2]]))
	require.NoError(tb, storage.SyncSegment(ctx, id))

	return cardinal.TickNum(tick)
}
