package snapshot_test

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/wire"
)

// roundTrip encodes w, decodes the bytes into a fresh world of factory and returns it with the
// original bytes.
func roundTrip(t *testing.T, w *world.World, cat *wire.Catalog, factory world.Factory) (*world.World, []byte) {
	t.Helper()

	data, err := snapshot.Encode(w.View(), cat, snapshot.Extra{SessionMemory: []byte("memory")})
	mustNot(t, err)

	fresh, freshCat := newWorld(t, factory)

	snap, err := snapshot.Decode(data, freshCat)
	mustNot(t, err)

	if !snap.SameSchema() || snap.Tick() != w.TickNum() || string(snap.SessionMemory()) != "memory" {
		t.Fatalf("header: same %v, tick %d, memory %q", snap.SameSchema(), snap.Tick(), snap.SessionMemory())
	}

	mustNot(t, fresh.Load(snap))

	again, err := snapshot.Encode(fresh.View(), freshCat, snapshot.Extra{SessionMemory: []byte("memory")})
	mustNot(t, err)

	if !bytes.Equal(data, again) {
		t.Fatalf("the restored world encodes differently: %d bytes, then %d", len(data), len(again))
	}

	return fresh, data
}

func TestRoundTripIsExact(t *testing.T) {
	t.Parallel()

	factory := gameFactory(false)
	w, cat := newWorld(t, factory)

	// A fresh world, with Init pending.
	fresh, _ := roundTrip(t, w, cat, factory)
	if !fresh.InitPending() {
		t.Fatal("init pending was lost")
	}

	run(t, w, 17)
	w.SetStreamEpoch(4)

	fresh, data := roundTrip(t, w, cat, factory)

	if g := fresh.Game().(*game); g.restored != 1 || len(g.custom.data) != 17 {
		t.Fatalf("restore hooks ran %d times, custom section has %d bytes", g.restored, len(g.custom.data))
	}

	if fresh.StreamEpoch() != 4 || len(world.OutboxOf[report](fresh)) == 0 {
		t.Fatalf("stream epoch %d, outbox %v", fresh.StreamEpoch(), world.OutboxOf[report](fresh))
	}

	// The bytes are a Snapshot message under the trailer.
	var msg worldv3.Snapshot
	mustNot(t, proto.Unmarshal(data[:len(data)-8], &msg))

	if msg.GetHeader().GetTick() != 17 || msg.GetHeader().GetFormat() != snapshot.Format ||
		msg.GetHeader().GetLockText() != cat.LockText() || len(msg.GetTables()) == 0 || len(msg.GetCustom()) != 1 {
		t.Fatalf("snapshot message: %v", msg.GetHeader())
	}

	// Both worlds carry on identically.
	run(t, w, 9)
	run(t, fresh, 9)

	a, err := snapshot.Encode(w.View(), cat, snapshot.Extra{})
	mustNot(t, err)

	b, err := snapshot.Encode(fresh.View(), cat, snapshot.Extra{})
	mustNot(t, err)

	if !bytes.Equal(a, b) {
		t.Fatal("the restored world diverged")
	}
}

func TestDecodeRefusesCorruptBytes(t *testing.T) {
	t.Parallel()

	factory := gameFactory(false)
	w, cat := newWorld(t, factory)
	run(t, w, 6)

	data, err := snapshot.Encode(w.View(), cat, snapshot.Extra{})
	mustNot(t, err)

	for _, at := range []int{0, len(data) / 2, len(data) - 6, len(data) - 1} {
		bad := bytes.Clone(data)
		bad[at] ^= 0x40

		_, err := snapshot.Decode(bad, cat)
		mustIs(t, err, snapshot.ErrCorrupt)
	}

	for _, n := range []int{0, 7, len(data) - 1} {
		_, err := snapshot.Decode(data[:n], cat)
		mustIs(t, err, snapshot.ErrCorrupt)
	}

	// A checksummed message that is not a snapshot.
	_, err = snapshot.Decode(snapshot.Seal([]byte{0x0a, 0x05, 0x01}), cat)
	mustIs(t, err, snapshot.ErrCorrupt)

	// No header.
	_, err = snapshot.Decode(snapshot.Seal(nil), cat)
	mustIs(t, err, snapshot.ErrCorrupt)
}

func TestDecodeRefusesALaterFormat(t *testing.T) {
	t.Parallel()

	_, cat := newWorld(t, gameFactory(false))

	header := protowire.AppendTag(nil, 1, protowire.VarintType)
	header = protowire.AppendVarint(header, snapshot.Format+1)
	msg := protowire.AppendTag(nil, 1, protowire.BytesType)
	msg = protowire.AppendBytes(msg, header)

	_, err := snapshot.Decode(snapshot.Seal(msg), cat)
	mustIs(t, err, snapshot.ErrFormat)
}

func TestEncodeNeedsBoundCodecs(t *testing.T) {
	t.Parallel()

	w, err := world.New(gameFactory(false))
	mustNot(t, err)

	defer func() { _ = w.Close() }()

	cat, err := wire.ReflectCatalog(w.Schema(), customNames(w)...)
	mustNot(t, err)

	_, err = snapshot.Encode(w.View(), cat, snapshot.Extra{})
	mustIs(t, err, snapshot.ErrNoCodec)

	// A catalog of another game.
	_, other := newWorld(t, world.MakeFactory(func(reg *world.Registry) *game {
		world.NewTable[pos](reg, "other.Pos")
		return &game{}
	}))

	w2, _ := newWorld(t, gameFactory(false))

	_, err = snapshot.Encode(w2.View(), other, snapshot.Extra{})
	mustIs(t, err, snapshot.ErrNotBound)
}

// locks returns a lock of the base game, a lock descending from it that adds test.Extra, and a
// sibling of the second that adds another table instead.
func locks(t *testing.T) (*wire.Lock, *wire.Lock, *wire.Lock) {
	t.Helper()

	var none *wire.Lock

	base, _ := none.Update(schemaOf(t, gameFactory(false)))
	later, _ := base.Update(schemaOf(t, gameFactory(true)))
	sibling, _ := base.Update(schemaOf(t, siblingFactory()))

	return base, later, sibling
}

type other struct {
	S string
}

func siblingFactory() world.Factory {
	base := gameFactory(false)

	return func(reg *world.Registry) world.Game {
		world.NewTable[other](reg, "test.Other")
		return base(reg)
	}
}

func TestDecodeLineage(t *testing.T) {
	t.Parallel()

	base, later, sibling := locks(t)

	oldWorld, oldCat := newWorldLocked(t, gameFactory(false), base)
	run(t, oldWorld, 8)

	oldData, err := snapshot.Encode(oldWorld.View(), oldCat, snapshot.Extra{})
	mustNot(t, err)

	newWorld, newCat := newWorldLocked(t, gameFactory(true), later)
	run(t, newWorld, 8)
	mustNot(t, newWorld.Do(func(*world.Context) {
		for e := range newWorld.Game().(*game).pos.All() {
			newWorld.Game().(*game).extra.Set(e, extra{V: 7})
		}
	}))

	newData, err := snapshot.Encode(newWorld.View(), newCat, snapshot.Extra{})
	mustNot(t, err)

	t.Run("older snapshot loads", func(t *testing.T) {
		t.Parallel()

		w, cat := newWorldLocked(t, gameFactory(true), later)

		snap, err := snapshot.Decode(oldData, cat)
		mustNot(t, err)

		if snap.SameSchema() || snap.Newer() {
			t.Fatalf("same %v, newer %v", snap.SameSchema(), snap.Newer())
		}

		mustNot(t, w.Load(snap))

		if w.TickNum() != 8 || w.Game().(*game).pos.Len() != oldWorld.Game().(*game).pos.Len() {
			t.Fatal("the older snapshot's state was not loaded")
		}
	})

	t.Run("newer snapshot is refused", func(t *testing.T) {
		t.Parallel()

		_, cat := newWorldLocked(t, gameFactory(false), base)

		_, err := snapshot.Decode(newData, cat)
		mustIs(t, err, snapshot.ErrNewerSnapshot)
	})

	t.Run("newer snapshot loads when allowed", func(t *testing.T) {
		t.Parallel()

		w, cat := newWorldLocked(t, gameFactory(false), base)

		snap, err := snapshot.Decode(newData, cat, snapshot.AllowNewer())
		mustNot(t, err)

		if !snap.Newer() {
			t.Fatal("not marked newer")
		}

		mustNot(t, w.Load(snap))

		if w.Game().(*game).pos.Len() != newWorld.Game().(*game).pos.Len() {
			t.Fatal("the newer snapshot's state was not loaded")
		}
	})

	t.Run("sibling snapshot is refused", func(t *testing.T) {
		t.Parallel()

		_, cat := newWorldLocked(t, siblingFactory(), sibling)

		_, err := snapshot.Decode(newData, cat, snapshot.AllowNewer())
		mustIs(t, err, snapshot.ErrIncompatible)
		mustIs(t, err, wire.ErrLineage)
	})
}
