package wire_test

import (
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// fuzzRand is seeded with a constant: a fuzz corpus must not change from run to run.
func fuzzRand() *rand.Rand {
	return rand.New(rand.NewPCG(20261205, 3))
}

// FuzzDecode feeds the row decoder arbitrary bytes. It must answer with a value or an error and
// never panic, and a value it accepts must encode to bytes that decode to the same value.
func FuzzDecode(f *testing.F) {
	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("fuzz", cardinal.Singleton[Everything]()))
	require.NoError(f, err)

	_, catalog := bindShard(f, shard)
	codec, err := wire.CodecFor[Everything](catalog)
	require.NoError(f, err)

	fill := &filler{r: fuzzRand()}

	f.Add([]byte{})

	for range 40 {
		var v Everything

		fill.fill(reflect.ValueOf(&v).Elem())
		f.Add(codec.Append(nil, &v))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var v Everything

		if err := codec.Decode(data, &v); err != nil {
			require.ErrorIs(t, err, wire.ErrMalformed)
			return
		}

		encoded := codec.Append(nil, &v)

		var again Everything

		require.NoError(t, codec.Decode(encoded, &again))
		require.True(t, codec.Equal(&v, &again))
		sameBytesf(t, encoded, codec.Append(nil, &again), "re-encoded")
	})
}

type fuzzOwned struct {
	Score int
	Name  string
	Tags  cardinal.List[string]
}

type fuzzClock struct {
	Now   uint64
	Rates cardinal.Map[string, float64]
}

type fuzzJob struct {
	ID   uint32
	Note string
}

type fuzzMail struct {
	Note string
	Rate float64
}

// fuzzRing has the worker post a message.
type fuzzRing struct {
	To   cardinal.Address
	Note string
}

// fuzzWorker holds the queue, which a shard needs to start, and takes nothing from it. It posts a
// message for every ring: nothing but a system can fill an outbox.
type fuzzWorker struct {
	Jobs  cardinal.Drain[fuzzJob]
	Rings cardinal.Recv[fuzzRing]
	Mail  cardinal.Post[fuzzMail]
}

func (w fuzzWorker) Run(tick cardinal.Tick) {
	for ring := range w.Rings.All() {
		w.Mail.To(ring.To, fuzzMail{Note: ring.Note, Rate: float64(tick.Number) / 8})
	}
}

func fuzzHost(body any) cardinal.Input {
	return cardinal.Input{Sender: cardinal.HostIdentity, Body: body}
}

func newFuzzShard(t testing.TB) *cardinal.Shard {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("fuzz",
		cardinal.Component[fuzzOwned](),
		cardinal.Component[Pair](),
		cardinal.Singleton[fuzzClock](),
		cardinal.Singleton[Everything](),
		cardinal.Queue[fuzzJob](),
		cardinal.Outbox[fuzzMail](),
		cardinal.Signal[fuzzRing](cardinal.External),
		cardinal.System[fuzzWorker](),
	))
	require.NoError(t, err)

	return shard
}

// FuzzDecodeState feeds the snapshot decoder arbitrary bytes and loads whatever it accepts. Each
// step must give a result or an error and never panic, not even inside Load, which would turn a
// panic of the snapshot into an error that does not say what was wrong. A failed Load must leave
// the shard untouched, and a state that loads must snapshot and load again to the same digest.
// The seeds hold what a snapshot can: dead and reused slots, owners, children, queued items, and
// posted messages with gaps where some were acknowledged.
func FuzzDecodeState(f *testing.F) {
	source := newFuzzShard(f)
	_, catalog := bindShard(f, source)

	r := fuzzRand()
	fill := &filler{r: r}

	f.Add([]byte{})

	var entities []cardinal.Entity

	for step := range 60 {
		var owned fuzzOwned

		fill.fill(reflect.ValueOf(&owned).Elem())

		e, err := source.Spawn(cardinal.PlayerIdentity(string(rune('a'+step%5))), owned, Pair{X: int32(step), Y: -1})
		require.NoError(f, err)

		entities = append(entities, e)

		if parent := entities[r.IntN(len(entities))]; step%4 == 1 && source.Alive(parent) {
			child, err := source.SpawnChild(parent, Pair{X: -1, Y: int32(step)})
			require.NoError(f, err)

			entities = append(entities, child)
		}

		if step%3 == 2 {
			source.Destroy(entities[r.IntN(len(entities))])
		}

		if step%7 == 0 {
			require.NoError(f, cardinal.PushQueue(source, fuzzJob{ID: uint32(step), Note: owned.Name}))
		}

		if step%6 == 3 {
			in := cardinal.TickInput{Inputs: []cardinal.Input{
				fuzzHost(fuzzRing{To: cardinal.ShardAddress("fuzz", owned.Name), Note: owned.Name}),
				fuzzHost(fuzzRing{Note: "to no one"}),
			}}

			// Every other time the host acknowledges the oldest message but one.
			if held := cardinal.OutboxOf[fuzzMail](source); step%12 == 9 && len(held) > 1 {
				in.Inputs = append(in.Inputs, fuzzHost(cardinal.OutboxAck{ID: held[1].ID}))
			}

			_, err := source.Tick(in)
			require.NoError(f, err)
		}

		if step%10 == 0 {
			var clock fuzzClock

			fill.fill(reflect.ValueOf(&clock).Elem())
			require.NoError(f, cardinal.SetSingleton(source, clock))

			encoded, err := wire.EncodeState(catalog, source.View())
			require.NoError(f, err)
			f.Add(encoded)
		}
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		snapshot, err := wire.DecodeState(catalog, data)
		if err != nil {
			require.ErrorIs(t, err, wire.ErrSnapshot)
			return
		}

		shard := newFuzzShard(t)
		before := shard.Digest()

		if err := shard.Load(snapshot); err != nil {
			require.NotContains(t, err.Error(), "panicked", "the snapshot must fail with an error of its own")
			require.Equal(t, before, shard.Digest(), "a failed Load changed the shard")
			require.Equal(t, before, shard.RecomputeDigest())

			return
		}

		require.Equal(t, shard.Digest(), shard.RecomputeDigest())

		// What loaded is a state like any other: it ticks, snapshots and loads again.
		encoded, err := wire.EncodeState(catalog, shard.View())
		require.NoError(t, err)

		resnapshot, err := wire.DecodeState(catalog, encoded)
		require.NoError(t, err)

		again := newFuzzShard(t)
		require.NoError(t, again.Load(resnapshot))

		// Decoding leaves only canonical NaNs in the state, so its digest survives a snapshot.
		require.Equal(t, shard.Digest(), again.Digest())

		// It posts, and gives up the oldest message it was loaded with when that is acknowledged.
		held := cardinal.OutboxOf[fuzzMail](shard)
		in := cardinal.TickInput{Inputs: []cardinal.Input{fuzzHost(fuzzRing{To: "fuzz.next", Note: "after"})}}

		if len(held) > 0 {
			in.Inputs = append(in.Inputs, fuzzHost(cardinal.OutboxAck{ID: held[0].ID}))
		}

		_, err = shard.Tick(in)
		require.NoError(t, err)
		require.Len(t, cardinal.OutboxOf[fuzzMail](shard), max(len(held), 1))
		require.Equal(t, shard.Digest(), shard.RecomputeDigest())
	})
}

// FuzzGeneratedDecode feeds the generated decoders arbitrary bytes, for every type of the fixture.
// A generated decoder must never panic, and must agree with the reflection decoder: on whether
// the bytes are acceptable, and on the value they hold.
func FuzzGeneratedDecode(f *testing.F) {
	fx := kitchenFixture(f)
	entries := fx.generated.Entries()

	for i := range entries {
		f.Add(uint8(i), []byte{})
	}

	for _, value := range goldenValues() {
		v := reflect.ValueOf(value)

		entry, ok := fx.generated.ByType(v.Type().Elem())
		require.True(f, ok)

		for i := range entries {
			if entries[i].ID == entry.ID {
				f.Add(uint8(i), entry.Codec.Append(nil, v.UnsafePointer()))
			}
		}
	}

	f.Fuzz(func(t *testing.T, which uint8, data []byte) {
		entry := &entries[int(which)%len(entries)]
		gen := entry.Codec

		reflected, _ := fx.catalog.ByID(entry.ID)
		ref := reflected.Codec

		viaGen, viaRef := reflect.New(entry.Type), reflect.New(entry.Type)
		errGen := gen.Decode(data, viaGen.UnsafePointer())
		errRef := ref.Decode(data, viaRef.UnsafePointer())

		require.Equal(t, errRef == nil, errGen == nil,
			"%s: reflection says %v, generated code says %v", entry.Name, errRef, errGen)

		if errGen != nil {
			require.ErrorIs(t, errGen, wire.ErrMalformed)
			return
		}

		require.True(t, gen.Equal(viaGen.UnsafePointer(), viaRef.UnsafePointer()), entry.Name)

		encoded := gen.Append(nil, viaGen.UnsafePointer())
		sameBytesf(t, ref.Append(nil, viaRef.UnsafePointer()), encoded,
			"%s: the decoders read the bytes differently", entry.Name)

		again := reflect.New(entry.Type)
		require.NoError(t, gen.Decode(encoded, again.UnsafePointer()))
		require.True(t, gen.Equal(viaGen.UnsafePointer(), again.UnsafePointer()))
	})
}
