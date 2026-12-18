package world_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/argus-labs/world-engine/world"
)

// Shard addresses the outbox tests post to.
const (
	ioBankA world.Address = "bank.a"
	ioBankB world.Address = "bank.b"
)

type ioTransfer struct{ Amount int }

type ioPing struct{ N int }

type ioBlob struct{ Data string }

// ioBlobCodec encodes an ioBlob as its raw bytes, so a payload is exactly len(Data) long.
type ioBlobCodec struct{}

func (ioBlobCodec) Append(dst []byte, ptr unsafe.Pointer) []byte {
	return append(dst, (*ioBlob)(ptr).Data...)
}

func (ioBlobCodec) Decode(src []byte, ptr unsafe.Pointer) error {
	(*ioBlob)(ptr).Data = string(src)
	return nil
}

// ioBank is one world's outbox handles.
type ioBank struct {
	transfer world.Outbox[ioTransfer]
	ping     world.Outbox[ioPing]
	blob     world.Outbox[ioBlob]
}

// ioNewBank builds a world with the ioBank outboxes, and binds ioBlobCodec.
func ioNewBank(t *testing.T, limits world.OutboxLimits) (*world.World, *ioGame, *ioBank) {
	t.Helper()

	bank := &ioBank{}
	w, g := ioNew(t, func(reg *world.Registry) {
		bank.transfer = world.NewOutbox[ioTransfer](reg, "io.Transfer")
		bank.ping = world.NewOutbox[ioPing](reg, "io.Ping")
		bank.blob = world.NewOutbox[ioBlob](reg, "io.Blob")
	}, world.Options{Outbox: limits, Codecs: map[reflect.Type]world.Codec{reflect.TypeFor[ioBlob](): ioBlobCodec{}}})

	return w, g, bank
}

// ioPost posts msg and fails the test if the post is refused.
func ioPost[T any](t *testing.T, ctx *world.Context, o world.Outbox[T], to world.Address, msg T) {
	t.Helper()

	if err := o.PostDurable(ctx, to, msg); err != nil {
		t.Errorf("PostDurable(%s, %v): %v", to, msg, err)
	}
}

// ioIDs returns the IDs of posted messages.
func ioIDs[T any](posted []world.Posted[T]) []world.OutboxID {
	ids := make([]world.OutboxID, len(posted))
	for i, p := range posted {
		ids[i] = p.ID
	}

	return ids
}

// ioID builds an OutboxID.
func ioID(epoch uint64, tick world.TickNum, seq uint32) world.OutboxID {
	return world.OutboxID{Epoch: epoch, Tick: tick, Seq: seq}
}

func TestOutboxSendLive(t *testing.T) {
	t.Parallel()

	w, g, bank := ioNewBank(t, world.OutboxLimits{Messages: 1, Bytes: 1, MessageBytes: 1})

	g.update = func(ctx *world.Context) {
		if ctx.Tick != 1 {
			return
		}

		for i := range 3 {
			bank.transfer.SendLive(ctx, ioBankA, ioTransfer{Amount: 100 + i})
		}

		bank.ping.SendLive(ctx, ioBankB, ioPing{N: 1})
		bank.blob.SendLive(ctx, ioBankB, ioBlob{Data: "far larger than any limit"})
	}

	res := ioTick(t, w)

	live := res.Changes.LiveOutbox
	if len(live) != 5 {
		t.Fatalf("LiveOutbox has %d messages, want 5: live sends ignore limits", len(live))
	}

	if m := live[0]; m.To != ioBankA || m.Entry.Name != "io.Transfer" || m.Value != (ioTransfer{Amount: 100}) {
		t.Errorf("first live message = %+v", m)
	}

	if m := live[4]; m.Value != nil || string(m.Payload) != "far larger than any limit" {
		t.Errorf("live message with a codec = %+v, want no Value and the codec's payload", m)
	}

	wantSent := []world.Posted[ioTransfer]{
		{To: ioBankA, Body: ioTransfer{Amount: 100}},
		{To: ioBankA, Body: ioTransfer{Amount: 101}},
		{To: ioBankA, Body: ioTransfer{Amount: 102}},
	}
	if got := world.SentOf[ioTransfer](res.Changes); !slices.Equal(got, wantSent) {
		t.Errorf("SentOf = %v, want %v (no IDs)", got, wantSent)
	}

	if res.SnapshotNeeded || len(res.Changes.DurableOutbox) != 0 {
		t.Errorf("live sends: SnapshotNeeded = %v, DurableOutbox = %v; want neither", res.SnapshotNeeded,
			res.Changes.DurableOutbox)
	}

	view := w.View()
	for i := range view.Outboxes() {
		if n := view.Outbox(i).Len(); n != 0 {
			t.Errorf("view outbox %s holds %d messages, want none", view.Outbox(i).Entry().Name, n)
		}
	}

	if got := world.OutboxOf[ioTransfer](w); len(got) != 0 {
		t.Errorf("OutboxOf = %v, want empty", got)
	}

	if next := ioTick(t, w); len(next.Changes.LiveOutbox) != 0 {
		t.Errorf("the next tick lists %d live messages, want none", len(next.Changes.LiveOutbox))
	}
}

func TestOutboxPostDurable(t *testing.T) {
	t.Parallel()

	w, g, bank := ioNewBank(t, world.OutboxLimits{})
	w.SetStreamEpoch(7)

	g.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 1:
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 1})
			ioPost(t, ctx, bank.ping, ioBankB, ioPing{N: 2})
			ioPost(t, ctx, bank.transfer, ioBankB, ioTransfer{Amount: 3})
		case 2, 4:
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: int(ctx.Tick) * 10})
		}
	}

	res := ioTick(t, w)
	if !res.SnapshotNeeded {
		t.Error("a tick that posted durably does not ask for a snapshot")
	}

	wantIDs := []world.OutboxID{ioID(7, 1, 0), ioID(7, 1, 1), ioID(7, 1, 2)}

	durable := res.Changes.DurableOutbox
	if len(durable) != 3 {
		t.Fatalf("DurableOutbox has %d messages, want 3", len(durable))
	}

	for i, m := range durable {
		if m.ID != wantIDs[i] {
			t.Errorf("message %d ID = %v, want %v", i, m.ID, wantIDs[i])
		}
	}

	if m := durable[1]; m.To != ioBankB || m.Entry.Name != "io.Ping" || m.Value != (ioPing{N: 2}) {
		t.Errorf("durable message 1 = %+v", m)
	}

	wantPosted := []world.Posted[ioTransfer]{
		{ID: ioID(7, 1, 0), To: ioBankA, Body: ioTransfer{Amount: 1}},
		{ID: ioID(7, 1, 2), To: ioBankB, Body: ioTransfer{Amount: 3}},
	}
	if got := world.PostedOf[ioTransfer](res.Changes); !slices.Equal(got, wantPosted) {
		t.Errorf("PostedOf = %v, want %v", got, wantPosted)
	}

	if got := world.SentOf[ioTransfer](res.Changes); len(got) != 0 {
		t.Errorf("SentOf = %v, want none", got)
	}

	tick2 := ioIDs(world.PostedOf[ioTransfer](ioTick(t, w).Changes))
	if !slices.Equal(tick2, []world.OutboxID{ioID(7, 2, 0)}) {
		t.Errorf("tick 2 IDs = %v, want [7/2/0]", tick2)
	}

	if res = ioTick(t, w); res.SnapshotNeeded || len(res.Changes.DurableOutbox) != 0 {
		t.Errorf("tick 3 posted nothing: SnapshotNeeded = %v, DurableOutbox = %v", res.SnapshotNeeded,
			res.Changes.DurableOutbox)
	}

	w.SetStreamEpoch(8)

	if got := ioIDs(
		world.PostedOf[ioTransfer](ioTick(t, w).Changes),
	); !slices.Equal(
		got,
		[]world.OutboxID{ioID(8, 4, 0)},
	) {
		t.Errorf("tick 4 IDs = %v, want [8/4/0]", got)
	}

	wantHeld := []world.OutboxID{ioID(7, 1, 0), ioID(7, 1, 2), ioID(7, 2, 0), ioID(8, 4, 0)}
	if got := ioIDs(world.OutboxOf[ioTransfer](w)); !slices.Equal(got, wantHeld) {
		t.Errorf("OutboxOf[ioTransfer] IDs = %v, want %v", got, wantHeld)
	}

	if got := world.OutboxOf[ioPing](w); len(got) != 1 || got[0].Body.N != 2 || got[0].To != ioBankB {
		t.Errorf("OutboxOf[ioPing] = %v", got)
	}

	if got := world.OutboxOf[ioStray](w); got != nil {
		t.Errorf("OutboxOf an unregistered type = %v, want nil", got)
	}

	view := w.View()
	if view.StreamEpoch() != 8 || w.StreamEpoch() != 8 {
		t.Errorf("StreamEpoch = %d (view %d), want 8", w.StreamEpoch(), view.StreamEpoch())
	}

	box, ok := view.OutboxByName("io.Transfer")
	if !ok || box.Len() != 4 {
		t.Fatalf("view outbox io.Transfer: ok = %v", ok)
	}

	for i := range box.Len() {
		if m := box.Message(i); m.ID != wantHeld[i] || m.Value != nil || m.Entry.Name != "io.Transfer" {
			t.Errorf("view message %d = %+v, want ID %v and no Value", i, m, wantHeld[i])
		}
	}
}

func TestOutboxDurableSurvivesReset(t *testing.T) {
	t.Parallel()

	w, g, bank := ioNewBank(t, world.OutboxLimits{})

	g.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 1:
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 1})
		case 2:
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 2})
			ctx.Reset()
		}
	}

	ioTick(t, w)

	if res := ioTick(t, w); !res.Changes.Reset || len(res.Changes.DurableOutbox) != 1 {
		t.Errorf("reset tick: Reset = %v, DurableOutbox = %v", res.Changes.Reset, res.Changes.DurableOutbox)
	}

	want := []world.Posted[ioTransfer]{
		{ID: ioID(0, 1, 0), To: ioBankA, Body: ioTransfer{Amount: 1}},
		{ID: ioID(0, 2, 0), To: ioBankA, Body: ioTransfer{Amount: 2}},
	}
	if got := world.OutboxOf[ioTransfer](w); !slices.Equal(got, want) {
		t.Errorf("after the reset OutboxOf = %v, want %v", got, want)
	}
}

func TestOutboxAck(t *testing.T) {
	t.Parallel()

	w, g, bank := ioNewBank(t, world.OutboxLimits{})

	g.update = func(ctx *world.Context) {
		if ctx.Tick == 1 {
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 1})
			ioPost(t, ctx, bank.ping, ioBankA, ioPing{N: 2})
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 3})
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 4})
		}
	}

	ioTick(t, w)

	unknown := ioID(9, 9, 9)
	w.AckOutbox(ioID(0, 1, 3), unknown, ioID(0, 1, 1), ioID(0, 1, 3), ioID(0, 1, 0))
	w.AckOutbox()

	wantLeft := []world.Posted[ioTransfer]{{ID: ioID(0, 1, 2), To: ioBankA, Body: ioTransfer{Amount: 3}}}
	if got := world.OutboxOf[ioTransfer](w); !slices.Equal(got, wantLeft) {
		t.Errorf("after the acks OutboxOf[ioTransfer] = %v, want %v", got, wantLeft)
	}

	if got := world.OutboxOf[ioPing](w); len(got) != 0 {
		t.Errorf("after the acks OutboxOf[ioPing] = %v, want empty", got)
	}

	wantAcked := []world.OutboxID{ioID(0, 1, 0), ioID(0, 1, 1), ioID(0, 1, 3)}
	if got := ioTick(t, w).Changes.OutboxAcked; !slices.Equal(got, wantAcked) {
		t.Errorf("OutboxAcked = %v, want %v (sorted, known IDs only, each once)", got, wantAcked)
	}

	if got := ioTick(t, w).Changes.OutboxAcked; len(got) != 0 {
		t.Errorf("the tick after lists OutboxAcked = %v, want none", got)
	}

	// An acknowledgement between a Do and a tick is still reported by the tick.
	ioDo(t, w, func(*world.Context) {})
	w.AckOutbox(ioID(0, 1, 2))

	if got := ioTick(t, w).Changes.OutboxAcked; !slices.Equal(got, []world.OutboxID{ioID(0, 1, 2)}) {
		t.Errorf("OutboxAcked after a Do = %v, want [0/1/2]", got)
	}
}

func TestOutboxAckInsideTickPanics(t *testing.T) {
	t.Parallel()

	w, g, _ := ioNewBank(t, world.OutboxLimits{})
	g.update = func(*world.Context) { w.AckOutbox(ioID(0, 0, 0)) }

	if _, err := w.Tick(); !errors.Is(err, world.ErrTickPanicked) {
		t.Errorf("AckOutbox inside a tick: err = %v, want ErrTickPanicked", err)
	}
}

func TestOutboxLimits(t *testing.T) {
	t.Parallel()

	t.Run("negative limits are invalid", func(t *testing.T) {
		t.Parallel()

		for _, limits := range []world.OutboxLimits{{Messages: -1}, {Bytes: -1}, {MessageBytes: -1}} {
			if _, _, err := ioTryNew(nil, world.Options{Outbox: limits}); !errors.Is(err, world.ErrInvalidLimits) {
				t.Errorf("New with %+v: err = %v, want ErrInvalidLimits", limits, err)
			}
		}
	})

	t.Run("messages per destination", func(t *testing.T) {
		t.Parallel()

		w, g, bank := ioNewBank(t, world.OutboxLimits{Messages: 2})

		var errs []error

		g.update = func(ctx *world.Context) {
			switch ctx.Tick {
			case 1:
				ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 1})
				ioPost(t, ctx, bank.ping, ioBankA, ioPing{N: 2})
				errs = append(errs, bank.transfer.PostDurable(ctx, ioBankA, ioTransfer{Amount: 3}))
				ioPost(t, ctx, bank.transfer, ioBankB, ioTransfer{Amount: 4})
			case 2:
				errs = append(errs, bank.transfer.PostDurable(ctx, ioBankA, ioTransfer{Amount: 5}))
			case 3:
				ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 6})
			}
		}

		// A refused post takes no ID.
		wantIDs := []world.OutboxID{ioID(0, 1, 0), ioID(0, 1, 1), ioID(0, 1, 2)}
		if got := ioTick(t, w).Changes.DurableOutbox; len(got) != 3 || got[2].ID != wantIDs[2] || got[2].To != ioBankB {
			t.Errorf("tick 1 posted %+v, want IDs %v", got, wantIDs)
		}

		ioTick(t, w)
		w.AckOutbox(ioID(0, 1, 0))
		ioTick(t, w)

		if len(errs) != 2 || !errors.Is(errs[0], world.ErrOutboxFull) || !errors.Is(errs[1], world.ErrOutboxFull) {
			t.Errorf("refused posts returned %v, want ErrOutboxFull twice", errs)
		}

		if got := len(world.OutboxOf[ioTransfer](w)); got != 2 {
			t.Errorf("OutboxOf holds %d transfers, want 2", got)
		}
	})

	t.Run("bytes per destination", func(t *testing.T) {
		t.Parallel()

		w, g, bank := ioNewBank(t, world.OutboxLimits{Bytes: 10})

		var errs []error

		g.update = func(ctx *world.Context) {
			switch ctx.Tick {
			case 1:
				ioPost(t, ctx, bank.blob, ioBankA, ioBlob{Data: "aaaaaa"})
				errs = append(errs, bank.blob.PostDurable(ctx, ioBankA, ioBlob{Data: "bbbbb"}))
				ioPost(t, ctx, bank.blob, ioBankA, ioBlob{Data: "cccc"})
				errs = append(errs, bank.blob.PostDurable(ctx, ioBankA, ioBlob{Data: "d"}))
				ioPost(t, ctx, bank.blob, ioBankB, ioBlob{Data: "eeeeeeeeee"})
			case 2:
				ioPost(t, ctx, bank.blob, ioBankA, ioBlob{Data: "ffffff"})
			}
		}

		ioTick(t, w)

		if len(errs) != 2 || !errors.Is(errs[0], world.ErrOutboxFull) || !errors.Is(errs[1], world.ErrOutboxFull) {
			t.Errorf("refused posts returned %v, want ErrOutboxFull twice", errs)
		}

		// Acknowledging the six bytes frees room for six more.
		w.AckOutbox(ioID(0, 1, 0))
		ioTick(t, w)

		var got []string
		for _, p := range world.OutboxOf[ioBlob](w) {
			got = append(got, string(p.To)+":"+p.Body.Data)
		}

		if want := []string{"bank.a:cccc", "bank.b:eeeeeeeeee", "bank.a:ffffff"}; !slices.Equal(got, want) {
			t.Errorf("OutboxOf = %v, want %v", got, want)
		}
	})

	t.Run("message bytes", func(t *testing.T) {
		t.Parallel()

		w, g, bank := ioNewBank(t, world.OutboxLimits{MessageBytes: 4})

		var tooLarge error

		g.update = func(ctx *world.Context) {
			tooLarge = bank.blob.PostDurable(ctx, ioBankA, ioBlob{Data: "12345"})
			ioPost(t, ctx, bank.blob, ioBankA, ioBlob{Data: "1234"})
		}

		res := ioTick(t, w)
		if !errors.Is(tooLarge, world.ErrMessageTooLarge) {
			t.Errorf("a five-byte post returned %v, want ErrMessageTooLarge", tooLarge)
		}

		if got := world.PostedOf[ioBlob](res.Changes); len(got) != 1 || got[0].ID != ioID(0, 1, 0) {
			t.Errorf("posted %v, want only the four-byte message, as 0/1/0", got)
		}
	})

	t.Run("a load recounts what the outboxes hold", func(t *testing.T) {
		t.Parallel()

		src, srcGame, srcBank := ioNewBank(t, world.OutboxLimits{})
		srcGame.update = func(ctx *world.Context) { ioPost(t, ctx, srcBank.transfer, ioBankA, ioTransfer{Amount: 1}) }

		ioTick(t, src)

		w, g, bank := ioNewBank(t, world.OutboxLimits{Messages: 1})
		if err := w.Load(src.View()); err != nil {
			t.Fatalf("Load: %v", err)
		}

		var errA, errB error

		g.update = func(ctx *world.Context) {
			errA = bank.ping.PostDurable(ctx, ioBankA, ioPing{N: 1})
			errB = bank.ping.PostDurable(ctx, ioBankB, ioPing{N: 2})
		}

		ioTick(t, w)

		if !errors.Is(errA, world.ErrOutboxFull) || errB != nil {
			t.Errorf("after the load: post to A = %v, post to B = %v; want ErrOutboxFull and nil", errA, errB)
		}
	})
}

func TestOutboxIDText(t *testing.T) {
	t.Parallel()

	for _, id := range []world.OutboxID{{}, ioID(3, 10, 2), ioID(1<<64-1, 1<<64-1, 1<<32-1)} {
		got, err := world.ParseOutboxID(id.String())
		if err != nil || got != id {
			t.Errorf("ParseOutboxID(%q) = %v, %v; want %v", id.String(), got, err, id)
		}
	}

	if got := ioID(3, 10, 2).String(); got != "3/10/2" {
		t.Errorf("String() = %q, want %q", got, "3/10/2")
	}

	for _, text := range []string{"", "1/2", "1/2/3/4", "a/2/3", "1/b/3", "1/2/c", "1/2/4294967296", "-1/2/3", "1//3"} {
		if _, err := world.ParseOutboxID(text); !errors.Is(err, world.ErrInvalidOutboxID) {
			t.Errorf("ParseOutboxID(%q): err = %v, want ErrInvalidOutboxID", text, err)
		}
	}

	ordered := []world.OutboxID{
		ioID(0, 0, 0),
		ioID(0, 0, 1),
		ioID(0, 1, 0),
		ioID(0, 2, 5),
		ioID(1, 0, 0),
		ioID(1, 0, 3),
	}
	for i, a := range ordered {
		for j, b := range ordered {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}

			if got := a.Compare(b); got != want {
				t.Errorf("%v.Compare(%v) = %d, want %d", a, b, got, want)
			}
		}
	}
}

func TestOutboxPostsInDo(t *testing.T) {
	t.Parallel()

	w, g, bank := ioNewBank(t, world.OutboxLimits{})

	ioDo(t, w, func(ctx *world.Context) {
		ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 0})
		bank.ping.SendLive(ctx, ioBankA, ioPing{N: 0})
	})

	g.update = func(ctx *world.Context) {
		if ctx.Tick == 1 {
			ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 1})
			ioPost(t, ctx, bank.ping, ioBankA, ioPing{N: 1})
		}
	}

	res := ioTick(t, w)
	if !res.SnapshotNeeded || len(res.Changes.LiveOutbox) != 0 {
		t.Errorf("tick 1: SnapshotNeeded = %v, LiveOutbox = %v; want true and none", res.SnapshotNeeded,
			res.Changes.LiveOutbox)
	}

	if got := ioIDs(world.PostedOf[ioTransfer](res.Changes)); !slices.Equal(got, []world.OutboxID{ioID(0, 1, 0)}) {
		t.Errorf("tick 1 posted %v, want only its own post, 0/1/0", got)
	}

	// Do runs at the last committed tick, so its posts follow the tick's.
	ioDo(t, w, func(ctx *world.Context) { ioPost(t, ctx, bank.ping, ioBankB, ioPing{N: 2}) })
	ioDo(t, w, func(ctx *world.Context) { ioPost(t, ctx, bank.transfer, ioBankB, ioTransfer{Amount: 3}) })

	if res = ioTick(t, w); !res.SnapshotNeeded || len(res.Changes.DurableOutbox) != 0 {
		t.Errorf("tick 2: SnapshotNeeded = %v, DurableOutbox = %v; want true and none", res.SnapshotNeeded,
			res.Changes.DurableOutbox)
	}

	wantTransfers := []world.OutboxID{ioID(0, 0, 0), ioID(0, 1, 0), ioID(0, 1, 3)}
	if got := ioIDs(world.OutboxOf[ioTransfer](w)); !slices.Equal(got, wantTransfers) {
		t.Errorf("transfer IDs = %v, want %v", got, wantTransfers)
	}

	wantPings := []world.OutboxID{ioID(0, 1, 1), ioID(0, 1, 2)}
	if got := ioIDs(world.OutboxOf[ioPing](w)); !slices.Equal(got, wantPings) {
		t.Errorf("ping IDs = %v, want %v", got, wantPings)
	}
}

func TestOutboxViewLoadKeepsIDs(t *testing.T) {
	t.Parallel()

	src, srcGame, srcBank := ioNewBank(t, world.OutboxLimits{})
	src.SetStreamEpoch(5)

	srcGame.update = func(ctx *world.Context) {
		switch ctx.Tick {
		case 1:
			ioPost(t, ctx, srcBank.transfer, ioBankA, ioTransfer{Amount: 1})
			ioPost(t, ctx, srcBank.ping, ioBankB, ioPing{N: 2})
			ioPost(t, ctx, srcBank.transfer, ioBankB, ioTransfer{Amount: 3})
		case 2:
			ioPost(t, ctx, srcBank.transfer, ioBankA, ioTransfer{Amount: 4})
		}
	}

	ioTick(t, src)
	ioTick(t, src)
	src.AckOutbox(ioID(5, 1, 0))

	w, g, bank := ioNewBank(t, world.OutboxLimits{})
	if err := w.Load(src.View()); err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !slices.Equal(world.OutboxOf[ioTransfer](w), world.OutboxOf[ioTransfer](src)) ||
		!slices.Equal(world.OutboxOf[ioPing](w), world.OutboxOf[ioPing](src)) {
		t.Errorf("loaded outboxes %v %v, want %v %v", world.OutboxOf[ioTransfer](w), world.OutboxOf[ioPing](w),
			world.OutboxOf[ioTransfer](src), world.OutboxOf[ioPing](src))
	}

	if w.StreamEpoch() != 5 || w.TickNum() != 2 {
		t.Errorf("loaded epoch %d at tick %d, want 5 at 2", w.StreamEpoch(), w.TickNum())
	}

	// A Do at the loaded tick numbers its post after the loaded ones.
	ioDo(t, w, func(ctx *world.Context) { ioPost(t, ctx, bank.ping, ioBankA, ioPing{N: 5}) })

	g.update = func(ctx *world.Context) { ioPost(t, ctx, bank.transfer, ioBankA, ioTransfer{Amount: 6}) }

	w.AckOutbox(ioID(5, 1, 1))

	res := ioTick(t, w)
	if got := ioIDs(world.PostedOf[ioTransfer](res.Changes)); !slices.Equal(got, []world.OutboxID{ioID(5, 3, 0)}) {
		t.Errorf("tick 3 posted %v, want [5/3/0]", got)
	}

	if got := res.Changes.OutboxAcked; !slices.Equal(got, []world.OutboxID{ioID(5, 1, 1)}) {
		t.Errorf("OutboxAcked = %v, want [5/1/1]", got)
	}

	if got := ioIDs(world.OutboxOf[ioPing](w)); !slices.Equal(got, []world.OutboxID{ioID(5, 2, 1)}) {
		t.Errorf("ping IDs = %v, want [5/2/1]", got)
	}

	wantTransfers := []world.OutboxID{ioID(5, 1, 2), ioID(5, 2, 0), ioID(5, 3, 0)}
	if got := ioIDs(world.OutboxOf[ioTransfer](w)); !slices.Equal(got, wantTransfers) {
		t.Errorf("transfer IDs = %v, want %v", got, wantTransfers)
	}
}
