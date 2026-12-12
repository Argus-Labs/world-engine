package cardinal_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
)

type vcInner struct{ Tags []string }

type vcSlice struct{ Inner vcInner }

type vcMap struct{ M map[string]int }

type vcPtr struct{ P *int }

type vcIface struct{ V any }

type vcFunc struct{ F func() }

type vcChan struct{ C chan int }

type vcUintptr struct{ U uintptr }

type vcComplex struct{ C complex128 }

type vcInList struct{ Items cardinal.List[vcPtr] }

type vcInMap struct{ Items cardinal.Map[string, vcMap] }

type vcInArray struct{ Arr [2]vcIface }

type vcTime struct{ When time.Time }

type vcNamedInt int32

type vcTree struct {
	Label string
	Kids  cardinal.List[vcTree]
}

// vcGood holds every kind a state type may hold.
type vcGood struct {
	B     bool
	I     int
	I8    int8
	I16   int16
	I32   int32
	I64   int64
	U     uint
	U8    uint8
	U16   uint16
	U32   uint32
	U64   uint64
	F32   float32
	F64   float64
	S     string
	Named vcNamedInt
	E     cardinal.Entity
	ID    cardinal.Identity
	At    cardinal.TickNum
	RNG   cardinal.RNG
	Arr   [3]posComp
	List  cardinal.List[cardinal.List[string]]
	Map   cardinal.Map[string, cardinal.List[posComp]]
	Tree  vcTree
}

// TestValueClosedState: a state or message type may hold only values, so that copying one copies
// everything it means. Anything else is refused at startup with the path to the offending field.
func TestValueClosedState(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		part cardinal.Part
		path string
		why  string
	}{
		{cardinal.Component[vcSlice](), "cardinal_test.vcSlice.Inner.Tags", "use cardinal.List"},
		{cardinal.Component[vcMap](), "cardinal_test.vcMap.M", "use cardinal.Map"},
		{cardinal.Component[vcPtr](), "cardinal_test.vcPtr.P", "a pointer"},
		{cardinal.Singleton[vcIface](), "cardinal_test.vcIface.V", "an interface"},
		{cardinal.Singleton[vcFunc](), "cardinal_test.vcFunc.F", "a func"},
		{cardinal.Signal[vcChan](), "cardinal_test.vcChan.C", "a channel"},
		{cardinal.Command[vcUintptr](), "cardinal_test.vcUintptr.U", "not a supported scalar"},
		{cardinal.Event[vcComplex](), "cardinal_test.vcComplex.C", "not a supported scalar"},
		{cardinal.Component[vcInList](), "cardinal_test.vcInList.Items[].P", "a pointer"},
		{cardinal.Component[vcInMap](), "cardinal_test.vcInMap.Items[].M", "use cardinal.Map"},
		{cardinal.Component[vcInArray](), "cardinal_test.vcInArray.Arr[].V", "an interface"},
		{cardinal.Component[vcTime](), "cardinal_test.vcTime.When.loc", "a pointer"},
	} {
		_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("vc", tc.part))
		require.ErrorIs(t, err, cardinal.ErrNotValueClosed, tc.path)
		require.ErrorIs(t, err, cardinal.ErrInvalidType, tc.path)
		require.ErrorContains(t, err, tc.path+" is ")
		require.ErrorContains(t, err, tc.why)
	}

	// Every allowed kind, in every role.
	_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("vc",
		cardinal.Component[vcGood](),
		cardinal.Singleton[vcTree](),
		cardinal.Signal[vcNamedHolder](cardinal.External),
		cardinal.Event[posComp](),
	))
	require.NoError(t, err)

	// A registered type is a named value type.
	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("vc", cardinal.Component[struct{ X int }]()))
	require.ErrorIs(t, err, cardinal.ErrInvalidType)
	require.ErrorContains(t, err, "named type")

	_, err = cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("vc", cardinal.Singleton[*vcGood]()))
	require.ErrorIs(t, err, cardinal.ErrInvalidType)
	require.NotErrorIs(t, err, cardinal.ErrNotValueClosed)
}

type vcNamedHolder struct{ N vcNamedInt }

// TestOptions: an option that does not apply to the kind it is given to is a startup error, and
// the ones that do apply show up in the schema.
func TestOptions(t *testing.T) {
	t.Parallel()

	about := cardinal.About(func(e didDamage) cardinal.Entity { return e.Target })
	to := cardinal.To(func(didDamage) cardinal.Identity { return cardinal.PlayerIdentity("bob") })

	for name, part := range map[string]cardinal.Part{
		"External on a component":    cardinal.Component[hpComp](cardinal.External),
		"SyncEvery(0)":               cardinal.Component[hpComp](cardinal.SyncEvery(0)),
		"SyncEvery on a singleton":   cardinal.Singleton[counterSingleton](cardinal.SyncEvery(2)),
		"PerShard on a component":    cardinal.Component[hpComp](cardinal.PerShard),
		"visibility on a command":    cardinal.Command[panicCmd](cardinal.Public),
		"visibility on an event":     cardinal.Event[didDamage](cardinal.Owner),
		"From on an internal signal": cardinal.Signal[sigPing](cardinal.From(cardinal.Players)),
		"From on a component":        cardinal.Component[hpComp](cardinal.From(cardinal.Players)),
		"About on a component":       cardinal.Component[hpComp](about),
		"About for another event":    cardinal.Event[sigPing](about),
		"To on a singleton":          cardinal.Singleton[counterSingleton](to),
		"a nil About":                cardinal.Event[didDamage](cardinal.About[didDamage](nil)),
	} {
		_, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("opt", part))
		require.ErrorIs(t, err, cardinal.ErrInvalidOption, name)
	}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("opt",
		cardinal.Component[hpComp](cardinal.Owner, cardinal.SyncEvery(4)),
		cardinal.Component[tagComp](),
		cardinal.Singleton[counterSingleton](cardinal.Public, cardinal.PerShard),
		cardinal.Signal[sigExt](cardinal.External, cardinal.From(cardinal.Shards)),
		cardinal.Event[didDamage](about, to),
	))
	require.NoError(t, err)

	schema := shard.Schema()
	require.Len(t, schema, 5)

	hp, tag, counter, ext, ev := schema[0], schema[1], schema[2], schema[3], schema[4]

	assert.Equal(t, "opt.hpComp", hp.Name)
	assert.Equal(t, "opt", hp.Module)
	assert.Equal(t, cardinal.KindComponent, hp.Kind)
	assert.Equal(t, reflect.TypeFor[hpComp](), hp.Type)
	assert.Equal(t, cardinal.Owner, hp.Visibility)
	assert.Equal(t, 4, hp.SyncEvery)

	assert.Equal(t, cardinal.Private, tag.Visibility, "private unless declared otherwise")
	assert.Zero(t, tag.SyncEvery)

	assert.Equal(t, cardinal.KindSingleton, counter.Kind)
	assert.Equal(t, cardinal.Public, counter.Visibility)
	assert.True(t, counter.PerShard)

	assert.Equal(t, cardinal.KindSignal, ext.Kind)
	assert.True(t, ext.External)
	assert.Equal(t, cardinal.Shards, ext.From)

	assert.Equal(t, cardinal.KindEvent, ev.Kind)

	event := didDamage{Target: 77}
	assert.Equal(t, cardinal.Entity(77), ev.About(reflect.ValueOf(&event).UnsafePointer()))
	assert.Equal(t, cardinal.PlayerIdentity("bob"), ev.To(reflect.ValueOf(&event).UnsafePointer()))

	assert.Equal(t, "public", cardinal.Public.String())
	assert.Equal(t, "owner", cardinal.Owner.String())
	assert.Equal(t, "private", cardinal.Private.String())
}

type goldInner struct {
	A int8
	B int64
	L cardinal.List[uint16]
}

type goldRow struct {
	Name  string
	Pos   [2]float32
	Tags  cardinal.List[string]
	Stats cardinal.Map[string, int64]
	Big   cardinal.Map[uint32, goldInner]
}

type goldWorld struct {
	Seed    cardinal.RNG
	History cardinal.List[int64]
}

func goldModule(reversed bool) cardinal.ModuleDef {
	parts := []cardinal.Part{
		cardinal.Component[goldRow](),
		cardinal.Component[hpComp](),
		cardinal.Singleton[goldWorld](),
		cardinal.Singleton[counterSingleton](),
	}

	if reversed {
		parts[0], parts[1], parts[2], parts[3] = parts[3], parts[2], parts[1], parts[0]
	}

	return cardinal.Module("gold", parts...)
}

func goldRowFor(i int) goldRow {
	row := goldRow{Name: fmt.Sprintf("row-%d", i), Pos: [2]float32{float32(i), -0.5}}

	for j := range i * 3 {
		row.Tags.Append(fmt.Sprintf("t%d", j))
	}

	// Large enough that the Maps are cut into several chunks.
	for j := range 300 {
		row.Stats.Set(fmt.Sprintf("k%04d", j), int64(i*1000+j))
	}

	for j := range 200 {
		row.Big.Set(
			uint32(j*7),
			goldInner{A: int8(j % 100), B: int64(j) << 20, L: cardinal.ListOf(uint16(j), uint16(i))},
		)
	}

	return row
}

// goldShard builds a fixed state: five entities, two of them destroyed and one slot reused, large
// collections, and three ticks.
func goldShard(t *testing.T, reversed bool) *cardinal.Shard {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, goldModule(reversed))
	require.NoError(t, err)

	entities := make([]cardinal.Entity, 5)

	for i := range entities {
		entities[i], err = shard.Spawn(
			cardinal.PlayerIdentity(fmt.Sprintf("p%d", i)),
			goldRowFor(i),
			hpComp{Current: int32(i), Max: 9},
		)
		require.NoError(t, err)
	}

	shard.Destroy(entities[1])
	shard.Destroy(entities[3])

	_, err = shard.Spawn(cardinal.HostIdentity, hpComp{Current: 50, Max: 50})
	require.NoError(t, err)

	world := goldWorld{Seed: cardinal.NewRNG(1, 2)}
	for range 1100 {
		world.History.Append(world.Seed.Int64N(1 << 40))
	}

	require.NoError(t, cardinal.SetSingleton(shard, world))
	require.NoError(t, cardinal.SetSingleton(shard, counterSingleton{Value: -3}))

	for range 3 {
		_, err = shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	return shard
}

// TestDigestGolden pins the digest of a fixed state. The digest is what replicas compare, so its
// value for a given state is part of the protocol: it must be the same in every process (a Map's
// storage is laid out with a seed drawn per process, which must not show) and must not change by
// accident. A deliberate change to the digest changes this constant.
func TestDigestGolden(t *testing.T) {
	t.Parallel()

	shard := goldShard(t, false)

	assert.Equal(t, uint64(0x4eaea666913d2da4), shard.Digest(), "got %#x", shard.Digest())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	// The digest does not depend on the order the types were registered in.
	assert.Equal(t, shard.Digest(), goldShard(t, true).Digest())
}

// TestDigestCoversState: the digest moves when anything that is state moves, including things no
// row holds: an owner, the order of the free list, a generation, the order of rows in a table.
func TestDigestCoversState(t *testing.T) {
	t.Parallel()

	mod := cardinal.Module("d", cardinal.Component[hpComp](), cardinal.Singleton[counterSingleton]())

	build := func(edit func(w *cardinaltest.World, e []cardinal.Entity)) uint64 {
		w := cardinaltest.New(t, mod)
		e := make([]cardinal.Entity, 4)

		for i := range e {
			e[i] = w.Spawn("owner", hpComp{Current: int32(i)})
		}

		edit(w, e)

		return w.Digest()
	}

	base := build(func(*cardinaltest.World, []cardinal.Entity) {})
	assert.Equal(t, base, build(func(*cardinaltest.World, []cardinal.Entity) {}), "the same state, the same digest")

	cases := map[string]func(w *cardinaltest.World, e []cardinal.Entity){
		"a row's value": func(w *cardinaltest.World, e []cardinal.Entity) {
			cardinaltest.Set(w, e[2], hpComp{Current: 2, Max: 1})
		},
		"a singleton": func(w *cardinaltest.World, _ []cardinal.Entity) {
			cardinaltest.SetSingleton(w, counterSingleton{Value: 1})
		},
		"the tick number": func(w *cardinaltest.World, _ []cardinal.Entity) { w.Tick() },
		"a row removed":   func(w *cardinaltest.World, e []cardinal.Entity) { cardinaltest.Delete[hpComp](w, e[3]) },
		"an entity with no rows": func(w *cardinaltest.World, _ []cardinal.Entity) {
			w.Spawn("owner")
		},
	}

	seen := map[uint64]string{base: "base"}

	for name, edit := range cases {
		digest := build(edit)
		assert.NotContains(t, seen, digest, "%s gives the digest of %s", name, seen[digest])

		seen[digest] = name
	}

	// Rows in another order: delete the first row, so the last takes its place, then put it back.
	swapped := build(func(w *cardinaltest.World, e []cardinal.Entity) {
		cardinaltest.Delete[hpComp](w, e[0])
		cardinaltest.Set(w, e[0], hpComp{Current: 0})
	})
	assert.NotEqual(t, base, swapped, "the dense order is state")

	// The free list in another order.
	freeAB := build(func(w *cardinaltest.World, e []cardinal.Entity) { w.Destroy(e[1]); w.Destroy(e[2]) })
	freeBA := build(func(w *cardinaltest.World, e []cardinal.Entity) { w.Destroy(e[2]); w.Destroy(e[1]) })
	assert.NotEqual(t, freeAB, freeBA, "the free-list order is state: it decides the next ID")

	// An owner: two worlds that differ only in who owns the last entity.
	owned := func(owner cardinal.Identity) uint64 {
		w := cardinaltest.New(t, mod)
		w.Spawn(owner, hpComp{Current: 1})

		return w.Digest()
	}
	assert.NotEqual(t, owned("p:a"), owned("p:b"))

	// A generation: a slot freed and taken again holds the same rows under a new ID.
	regen := build(func(w *cardinaltest.World, e []cardinal.Entity) {
		w.Destroy(e[3])
		again := w.Spawn("owner", hpComp{Current: 3})
		require.Equal(t, e[3].Index(), again.Index())
		require.Equal(t, uint32(2), again.Generation())
	})
	assert.NotEqual(t, base, regen)
}

// fakeSource is a hand-built state, as a snapshot decoder would produce.
type fakeSource struct {
	tick    cardinal.TickNum
	slots   []cardinal.EntitySlot
	free    []uint32
	rows    map[string][]fakeRow
	singles map[string]any
	fail    error
}

type fakeRow struct {
	e cardinal.Entity
	v any
}

func (f *fakeSource) Tick() cardinal.TickNum               { return f.tick }
func (f *fakeSource) EntitySlots() int                     { return len(f.slots) }
func (f *fakeSource) EntitySlot(i int) cardinal.EntitySlot { return f.slots[i] }
func (f *fakeSource) FreeList() []uint32                   { return f.free }

func (f *fakeSource) LoadTable(entry *cardinal.SchemaEntry, into *cardinal.TableLoader) error {
	if into.Entry() != entry {
		return fmt.Errorf("loader is for %s, not %s", into.Entry().Name, entry.Name) //nolint:err113 // test.
	}

	for _, row := range f.rows[entry.Name] {
		reflect.NewAt(entry.Type, into.Append(row.e)).Elem().Set(reflect.ValueOf(row.v))
	}

	return f.fail
}

func (f *fakeSource) LoadSingleton(entry *cardinal.SchemaEntry, into *cardinal.SingletonLoader) error {
	if v, ok := f.singles[entry.Name]; ok {
		reflect.NewAt(into.Entry().Type, into.Ptr()).Elem().Set(reflect.ValueOf(v))
	}

	return nil
}

func ent(index, gen uint32) cardinal.Entity {
	return cardinal.Entity(uint64(index)<<32 | uint64(gen))
}

func validSource() *fakeSource {
	return &fakeSource{
		tick: 41,
		slots: []cardinal.EntitySlot{
			{Generation: 3, Alive: true, Owner: "p:a"},
			{Generation: 2},
			{Generation: 1, Alive: true, Owner: "p:b"},
			{Generation: 5},
		},
		free: []uint32{3, 1},
		rows: map[string][]fakeRow{
			"ld.hpComp":  {{ent(2, 1), hpComp{Current: 2, Max: 20}}, {ent(0, 3), hpComp{Current: 1, Max: 10}}},
			"ld.tagComp": {{ent(0, 3), tagComp{Label: "zero"}}},
		},
		singles: map[string]any{"ld.counterSingleton": counterSingleton{Value: 12}},
	}
}

func loadModule() cardinal.ModuleDef {
	return cardinal.Module("ld",
		cardinal.Component[hpComp](),
		cardinal.Component[tagComp](),
		cardinal.Component[listComp](), // the source has no rows for this one
		cardinal.Singleton[counterSingleton](),
		cardinal.Singleton[runLog](), // nor a value for this one
	)
}

// TestLoad: Load replaces a shard's whole state with one read from a StateSource, in the source's
// own row order, and the shard then behaves as the shard the state came from.
func TestLoad(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, loadModule())
	require.NoError(t, err)

	// Something to be replaced.
	_, err = shard.Spawn("old", hpComp{Current: 99}, listComp{Items: cardinal.ListOf(1)})
	require.NoError(t, err)
	require.NoError(t, cardinal.SetSingleton(shard, runLog{Lines: cardinal.ListOf("old")}))

	require.NoError(t, shard.Load(validSource()))

	assert.Equal(t, cardinal.TickNum(41), shard.TickNum())
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	view := shard.View()
	assert.Equal(t, cardinal.TickNum(41), view.Tick())
	assert.Equal(t, 3, view.Tables())
	assert.Equal(t, 2, view.Singletons())
	assert.Equal(t, []uint32{3, 1}, view.FreeList())
	assert.Equal(t, cardinal.EntitySlot{Generation: 3, Alive: true, Owner: "p:a"}, view.EntitySlot(0))

	hp, ok := view.TableByName("ld.hpComp")
	require.True(t, ok)
	assert.Equal(t, []cardinal.Entity{ent(2, 1), ent(0, 3)}, hp.Entities(), "the source's row order is kept")
	assert.Equal(t, "ld.hpComp", view.Table(0).Entry().Name)

	got, ok := cardinal.Get[hpComp](shard, ent(0, 3))
	require.True(t, ok)
	assert.Equal(t, hpComp{Current: 1, Max: 10}, got)
	assert.True(t, cardinal.Has[tagComp](shard, ent(0, 3)))
	assert.False(t, cardinal.Has[tagComp](shard, ent(2, 1)))
	assert.False(t, cardinal.Has[hpComp](shard, ent(0, 2)), "an older generation of a live slot")
	assert.Equal(t, cardinal.Identity("p:b"), shard.Owner(ent(2, 1)))

	lists, _ := view.TableByName("ld.listComp")
	assert.Zero(t, lists.Len(), "a table the source has no rows for is empty")

	counter, _ := cardinal.GetSingleton[counterSingleton](shard)
	assert.Equal(t, 12, counter.Value)

	log, _ := cardinal.GetSingleton[runLog](shard)
	assert.Zero(t, log.Lines.Len(), "a singleton the source has no value for is zero")

	// The next spawn takes the slot on top of the loaded free list, at its stored generation.
	next, err := shard.Spawn("new")
	require.NoError(t, err)
	assert.Equal(t, ent(1, 2), next)

	// A second shard loaded from the first one's view is the same shard, and stays the same.
	twin, err := cardinal.NewShard(cardinal.ShardOptions{}, loadModule())
	require.NoError(t, err)
	require.NoError(t, twin.Load(shard.View()))
	assert.Equal(t, shard.Digest(), twin.Digest())

	for _, s := range []*cardinal.Shard{shard, twin} {
		spawned, spawnErr := s.Spawn("later", tagComp{Label: "x"})
		require.NoError(t, spawnErr)
		assert.Equal(t, ent(3, 5), spawned)

		_, tickErr := s.Tick(cardinal.TickInput{})
		require.NoError(t, tickErr)
	}

	assert.Equal(t, shard.Digest(), twin.Digest())
	assert.Equal(t, cardinal.TickNum(42), twin.TickNum())
}

// TestLoadRejectsInvalidState: a state that could not have come from a shard is refused, and the
// shard keeps the state it had.
func TestLoadRejectsInvalidState(t *testing.T) {
	t.Parallel()

	cases := map[string]func(src *fakeSource){
		"a row for an entity that is not alive": func(src *fakeSource) {
			src.rows["ld.hpComp"] = append(src.rows["ld.hpComp"], fakeRow{ent(1, 2), hpComp{}})
		},
		"a row for an older generation": func(src *fakeSource) {
			src.rows["ld.tagComp"] = []fakeRow{{ent(0, 2), tagComp{}}}
		},
		"a row for a slot that does not exist": func(src *fakeSource) {
			src.rows["ld.hpComp"] = []fakeRow{{ent(9, 1), hpComp{}}}
		},
		"two rows for one entity": func(src *fakeSource) {
			src.rows["ld.hpComp"] = append(src.rows["ld.hpComp"], fakeRow{ent(2, 1), hpComp{}})
		},
		"a free slot missing from the free list": func(src *fakeSource) { src.free = []uint32{3} },
		"a live slot on the free list":           func(src *fakeSource) { src.free = []uint32{3, 0} },
		"a free-list entry twice":                func(src *fakeSource) { src.free = []uint32{3, 3} },
		"a free-list entry out of range":         func(src *fakeSource) { src.free = []uint32{3, 7} },
		"generation zero":                        func(src *fakeSource) { src.slots[1].Generation = 0 },
		"alive and retired":                      func(src *fakeSource) { src.slots[0].Retired = true },
		"a retired slot on the free list":        func(src *fakeSource) { src.slots[1].Retired = true },
		"the source's own error":                 func(src *fakeSource) { src.fail = cardinal.ErrInvalidState },
	}

	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			shard, err := cardinal.NewShard(cardinal.ShardOptions{}, loadModule())
			require.NoError(t, err)

			kept, err := shard.Spawn("keep", hpComp{Current: 7}, listComp{Items: cardinal.ListOf(1, 2)})
			require.NoError(t, err)
			require.NoError(t, cardinal.SetSingleton(shard, counterSingleton{Value: 5}))

			_, err = shard.Tick(cardinal.TickInput{})
			require.NoError(t, err)

			digest := shard.Digest()
			src := validSource()
			corrupt(src)

			require.ErrorIs(t, shard.Load(src), cardinal.ErrInvalidState)

			assert.Equal(t, digest, shard.Digest())
			assert.Equal(t, digest, shard.RecomputeDigest())
			assert.Equal(t, cardinal.TickNum(1), shard.TickNum())
			assert.True(t, shard.Alive(kept))

			hp, _ := cardinal.Get[hpComp](shard, kept)
			assert.Equal(t, hpComp{Current: 7}, hp)

			counter, _ := cardinal.GetSingleton[counterSingleton](shard)
			assert.Equal(t, 5, counter.Value)

			// And it still works.
			_, err = shard.Tick(cardinal.TickInput{})
			require.NoError(t, err)
		})
	}
}

// TestGenerationRetire: a slot whose generation cannot grow is never used again, so an old ID
// can never come back to life.
func TestGenerationRetire(t *testing.T) {
	t.Parallel()

	src := validSource()
	src.slots[2].Generation = math.MaxUint32
	src.rows["ld.hpComp"] = []fakeRow{{ent(2, math.MaxUint32), hpComp{Current: 2}}}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, loadModule())
	require.NoError(t, err)
	require.NoError(t, shard.Load(src))

	last := ent(2, math.MaxUint32)
	require.True(t, shard.Alive(last))

	shard.Destroy(last)

	slot := shard.View().EntitySlot(2)
	assert.True(t, slot.Retired)
	assert.False(t, slot.Alive)
	assert.Equal(t, uint32(math.MaxUint32), slot.Generation)
	assert.Equal(t, []uint32{3, 1}, shard.View().FreeList(), "a retired slot is not on the free list")
	assert.False(t, shard.Alive(last))
	assert.Equal(t, shard.Digest(), shard.RecomputeDigest())

	// The free slots are used, then new ones: slot 2 is skipped for good.
	for _, want := range []cardinal.Entity{ent(1, 2), ent(3, 5), ent(4, 1)} {
		got, spawnErr := shard.Spawn("next")
		require.NoError(t, spawnErr)
		assert.Equal(t, want, got)
	}

	// A retired slot survives a round trip.
	twin, err := cardinal.NewShard(cardinal.ShardOptions{}, loadModule())
	require.NoError(t, err)
	require.NoError(t, twin.Load(shard.View()))
	assert.True(t, twin.View().EntitySlot(2).Retired)
	assert.Equal(t, shard.Digest(), twin.Digest())
}

// TestCheckpointRestore: a checkpoint is a copy nothing later can reach. Restoring it puts the
// shard back exactly, as often as asked.
func TestCheckpointRestore(t *testing.T) {
	t.Parallel()

	h := newFzHarness(t, nil)
	e := h.prefill(t, 20)

	busy := func() {
		_, err := h.run(t, h.d.build(busyTick(e, h.nextSpawns(4))), false)
		require.NoError(t, err)
	}

	busy()

	checkpoint := h.first.Checkpoint()
	at := snapshotOf(t, h.first)
	model := h.d.m.clone()

	assert.Equal(t, h.first.TickNum(), checkpoint.Tick())
	assert.Equal(t, h.first.Digest(), checkpoint.Digest())

	for range 3 {
		// Move on: another tick, and an edit from outside.
		busy()
		h.first.Destroy(e[9])

		require.NotEqual(t, at, snapshotOf(t, h.first))

		require.NoError(t, h.first.Restore(checkpoint))
		require.Equal(t, at, snapshotOf(t, h.first))
		require.Equal(t, checkpoint.Digest(), h.first.Digest())
		require.Equal(t, checkpoint.Digest(), h.first.RecomputeDigest())

		// Put the harness's second shard and model back at the same point.
		require.NoError(t, h.second.Load(h.first.View()))

		h.d.m = model.clone()
		h.check(t)
	}

	// A checkpoint belongs to the shard it was taken from.
	require.ErrorIs(t, h.second.Restore(checkpoint), cardinal.ErrInvalidState)
	require.ErrorIs(t, h.first.Restore(nil), cardinal.ErrInvalidState)
}

type rngState struct{ R cardinal.RNG }

type rollCmd struct{ Fail, Panic bool }

type rolled struct{ N uint64 }

type rollSystem struct {
	Cmds cardinal.Cmds[rollCmd]
	RNG  cardinal.WriteSingleton[rngState]
	Out  cardinal.Emit[rolled]
}

func (s rollSystem) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[rollCmd]) error {
		s.Out.Send(rolled{N: s.RNG.Mut().R.Uint64()})

		switch {
		case c.Body.Panic:
			panic("roll")
		case c.Body.Fail:
			return cardinal.Reject("no roll")
		}

		return nil
	})
}

// TestRNG: the generator is the PCG of math/rand/v2, and its state is ordinary state: a rejected
// command or an aborted tick gives back the numbers it drew.
func TestRNG(t *testing.T) {
	t.Parallel()

	reference := rand.NewPCG(11, 22)
	rng := cardinal.NewRNG(11, 22)

	want := make([]uint64, 6)
	for i := range want {
		want[i] = reference.Uint64()
		assert.Equal(t, want[i], rng.Uint64())
	}

	var zero cardinal.RNG

	assert.Equal(t, rand.NewPCG(0, 0).Uint64(), zero.Uint64(), "the zero value is seeded with zeros")

	rng.Seed(11, 22)
	assert.Equal(t, want[0], rng.Uint64())

	// The helpers stay inside their ranges and are a function of the seed.
	a, b := cardinal.NewRNG(5, 6), cardinal.NewRNG(5, 6)

	for range 2000 {
		n := a.IntN(7)
		require.Equal(t, n, b.IntN(7))
		require.True(t, n >= 0 && n < 7)

		r := a.Range(-3, 3)
		require.Equal(t, r, b.Range(-3, 3))
		require.True(t, r >= -3 && r <= 3)

		f := a.Float64()
		require.InDelta(t, f, b.Float64(), 0)
		require.True(t, f >= 0 && f < 1)

		u := a.Uint64N(10)
		require.Equal(t, u, b.Uint64N(10))
		require.Less(t, u, uint64(10))

		i := a.Int64N(10)
		require.Equal(t, i, b.Int64N(10))
		require.True(t, i >= 0 && i < 10)

		require.Equal(t, a.Chance(0.5), b.Chance(0.5))
	}

	assert.False(t, a.Chance(0))
	assert.True(t, a.Chance(1))

	mod := cardinal.Module("dice",
		cardinal.Singleton[rngState](),
		cardinal.Command[rollCmd](),
		cardinal.Event[rolled](),
		cardinal.System[rollSystem](),
	)

	w := cardinaltest.New(t, mod)
	alice := w.Player("alice")
	cardinaltest.SetSingleton(w, rngState{R: cardinal.NewRNG(11, 22)})

	w.Send(alice, rollCmd{})
	w.Send(alice, rollCmd{Fail: true}) // draws want[1], and gives it back
	w.Send(alice, rollCmd{})
	w.Tick()
	assert.Equal(t, []rolled{{N: want[0]}, {N: want[1]}}, cardinaltest.Events[rolled](w))

	w.Send(alice, rollCmd{})
	w.Send(alice, rollCmd{Panic: true})

	_, err := w.TickErr()
	require.ErrorIs(t, err, cardinal.ErrTickAborted)

	w.Send(alice, rollCmd{})
	w.Tick()
	assert.Equal(t, []rolled{{N: want[2]}}, cardinaltest.Events[rolled](w), "the aborted tick drew nothing")
}

type deadWriteSystem struct {
	HP    cardinal.Write[hpComp]
	World cardinal.Entities
}

func (s deadWriteSystem) Run(cardinal.Tick) {
	for e := range s.HP.All() {
		s.World.Destroy(e)
		s.HP.Set(e, hpComp{Current: 1}) // dropped: e is no longer alive
	}

	s.HP.Set(cardinal.Entity(0), hpComp{})    // the zero Entity is never alive
	s.HP.Set(ent(500, 1), hpComp{})           // nor is one that never existed
	s.HP.Delete(ent(500, 1))                  // deleting nothing is fine
	s.HP.Urgent(ent(500, 1))                  // so is marking nothing
	s.World.Destroy(ent(500, 1))              // and destroying nothing
	_ = s.World.Owner(ent(500, 1))            // an owner of nothing is ""
	_, _ = s.HP.Get(cardinal.Entity(1 << 62)) // a wild index is just absent
}

// TestWritesToDeadEntitiesAreDropped: writing to an entity that is not alive does nothing, and is
// counted so a host can report it.
func TestWritesToDeadEntitiesAreDropped(t *testing.T) {
	t.Parallel()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{},
		cardinal.Module("m", cardinal.Component[hpComp](), cardinal.System[deadWriteSystem]()))
	require.NoError(t, err)

	e, err := shard.Spawn("p", hpComp{Current: 5})
	require.NoError(t, err)

	res, err := shard.Tick(cardinal.TickInput{})
	require.NoError(t, err)

	assert.Equal(t, uint64(3), shard.DroppedWrites())
	assert.False(t, shard.Alive(e))
	assert.Equal(t, []cardinal.Entity{e}, res.Changes.Destroyed)
	assert.Equal(t, []cardinal.Entity{e}, changeOf(res, "m.hpComp").Deleted)
	assert.Zero(t, shard.View().Table(0).Len())

	// From outside a tick the caller is told.
	require.ErrorIs(t, cardinal.Set(shard, e, hpComp{}), cardinal.ErrInvalidEntity)
	require.ErrorIs(t, cardinal.Set(shard, e, tagComp{}), cardinal.ErrUnregisteredComponent)
	require.ErrorIs(t, cardinal.Delete[tagComp](shard, e), cardinal.ErrUnregisteredComponent)
	require.ErrorIs(t, cardinal.SetSingleton(shard, counterSingleton{}), cardinal.ErrUnregisteredSingleton)

	_, err = shard.Spawn("p", tagComp{})
	require.ErrorIs(t, err, cardinal.ErrUnregisteredComponent)
	assert.Equal(t, 1, shard.View().EntitySlots(), "a spawn with a bad component leaves no entity behind")

	_, ok := cardinal.GetSingleton[counterSingleton](shard)
	assert.False(t, ok)
}
