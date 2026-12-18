package world_test

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"unsafe"

	"github.com/argus-labs/world-engine/world"
)

// notes is a Snapshotter that keeps a list of strings.
type notes struct {
	items []string
	loads []uint32
}

func (n *notes) SaveSnapshot() (uint32, []byte, error) {
	var out []byte
	for _, s := range n.items {
		out = append(append(out, s...), 0)
	}

	return 2, out, nil
}

func (n *notes) LoadSnapshot(version uint32, data []byte) error {
	n.loads = append(n.loads, version)
	n.items = nil

	for len(data) > 0 {
		i := slices.Index(data, 0)
		n.items = append(n.items, string(data[:i]))
		data = data[i+1:]
	}

	return nil
}

type roundTrip struct {
	pos    world.Table[Pos]
	bags   world.Table[Bag]
	score  world.Var[Score]
	timers world.Timers[Counter]
	out    world.Outbox[Score2]
	run    *notes
	keep   *notes
}

type Score2 struct {
	V string
}

func buildRoundTrip(rt *roundTrip) func(reg *world.Registry, g *game) {
	return func(reg *world.Registry, _ *game) {
		rt.pos = world.NewTable[Pos](reg, "rt.Pos", world.Public)
		rt.bags = world.NewTable[Bag](reg, "rt.Bag", world.Public)
		rt.score = world.NewVar[Score](reg, "rt.Score")
		rt.timers = world.NewTimers[Counter](reg, "rt.Timers")
		rt.out = world.NewOutbox[Score2](reg, "rt.Out")
		rt.run = &notes{}
		rt.keep = &notes{}
		world.RegisterSnapshotter(reg, "rt.Run", rt.run)
		world.RegisterSnapshotter(reg, "rt.Keep", rt.keep, world.PerWorld)
	}
}

func TestViewLoadRoundTrip(t *testing.T) {
	t.Parallel()

	var src roundTrip

	a, ga := newWorld(t, buildRoundTrip(&src))
	a.SetStreamEpoch(7)

	ga.update = func(ctx *world.Context) {
		en := ctx.Entities
		root := en.Spawn("p:a")
		child := en.SpawnChild(root)
		gone := en.Spawn("p:b")

		src.pos.Set(root, Pos{X: 1})
		src.pos.Set(child, Pos{X: 2})
		src.bags.Set(child, Bag{Items: []int{1, 2}, Tags: map[string]int{"k": 1}})
		src.score.Set(Score{N: 42})
		src.timers.After(ctx, 5, Counter{N: 1})
		src.timers.After(ctx, 2, Counter{N: 2})

		if err := src.out.PostDurable(ctx, "game.lobby", Score2{V: "hi"}); err != nil {
			t.Error(err)
		}

		src.run.items = []string{"a", "b"}
		src.keep.items = []string{"z"}

		en.Destroy(gone)
	}

	tick(t, a)

	ga.update = nil

	tick(t, a)

	var dst roundTrip

	b, _ := newWorld(t, buildRoundTrip(&dst))
	load(t, b, a.View())

	assertSameState(t, a.View(), b.View())

	if !slices.Equal(dst.run.items, []string{"a", "b"}) || dst.run.loads[len(dst.run.loads)-1] != 2 {
		t.Fatalf("snapshotter: %v %v", dst.run.items, dst.run.loads)
	}

	if got := world.OutboxOf[Score2](b); len(got) != 1 || got[0].ID != (world.OutboxID{Epoch: 7, Tick: 1}) {
		t.Fatalf("outbox %+v", got)
	}

	// Both worlds go on alike: the next spawn takes the same ID in each.
	var ea, eb world.Entity

	do(t, a, func(ctx *world.Context) { ea = ctx.Entities.Spawn("") })
	do(t, b, func(ctx *world.Context) { eb = ctx.Entities.Spawn("") })

	if ea != eb {
		t.Fatalf("next spawn: %v in the source, %v in the copy", ea, eb)
	}

	// The copy shares no storage with the source.
	bag, _ := src.bags.Get(src.firstChild(t, a))
	bag.Items[0] = 99

	if got, _ := dst.bags.Get(src.firstChild(t, a)); got.Items[0] != 1 {
		t.Fatalf("the copy aliases the source: %v", got.Items)
	}
}

func (rt *roundTrip) firstChild(t *testing.T, w *world.World) world.Entity {
	t.Helper()

	for e := range rt.bags.All() {
		return e
	}

	t.Fatalf("no bag rows in %v", w.TickNum())

	return 0
}

func assertSameState(t *testing.T, a, b world.StateView) {
	t.Helper()

	if a.Tick() != b.Tick() || a.InitPending() != b.InitPending() || a.StreamEpoch() != b.StreamEpoch() ||
		a.SpawnSeq() != b.SpawnSeq() || !slices.Equal(a.FreeList(), b.FreeList()) || a.EntitySlots() != b.EntitySlots() {
		t.Fatalf("header: tick %d/%d epoch %d/%d seq %d/%d free %v/%v", a.Tick(), b.Tick(), a.StreamEpoch(),
			b.StreamEpoch(), a.SpawnSeq(), b.SpawnSeq(), a.FreeList(), b.FreeList())
	}

	for i := range a.EntitySlots() {
		if a.EntitySlot(i) != b.EntitySlot(i) {
			t.Errorf("slot %d: %+v / %+v", i, a.EntitySlot(i), b.EntitySlot(i))
		}
	}

	for i := range a.Tables() {
		ta, tb := a.Table(i), b.Table(i)
		if ta.Len() != tb.Len() {
			t.Fatalf("table %s: %d rows / %d", ta.Entry().Name, ta.Len(), tb.Len())
		}

		for r := range ta.Len() {
			ea, pa := ta.Row(r)
			eb, pb := tb.Row(r)

			if ea != eb || !reflect.DeepEqual(value(ta.Entry(), pa), value(tb.Entry(), pb)) {
				t.Errorf("table %s row %d differs", ta.Entry().Name, r)
			}
		}
	}

	for i := range a.Vars() {
		if !reflect.DeepEqual(value(a.Var(i).Entry(), a.Var(i).Ptr()), value(b.Var(i).Entry(), b.Var(i).Ptr())) {
			t.Errorf("var %s differs", a.Var(i).Entry().Name)
		}
	}

	for i := range a.TimerStores() {
		ta, tb := a.TimerStore(i), b.TimerStore(i)
		for j := range ta.Len() {
			if !reflect.DeepEqual(ta.Item(j), tb.Item(j)) {
				t.Errorf("timers %s item %d: %+v / %+v", ta.Entry().Name, j, ta.Item(j), tb.Item(j))
			}
		}
	}

	for i := range a.Outboxes() {
		oa, ob := a.Outbox(i), b.Outbox(i)
		for j := range oa.Len() {
			if !reflect.DeepEqual(oa.Message(j), ob.Message(j)) && oa.Message(j).ID != ob.Message(j).ID {
				t.Errorf("outbox %s message %d differs", oa.Entry().Name, j)
			}
		}
	}

	for i := range a.Customs() {
		sa, errA := a.Custom(i).Save()
		sb, errB := b.Custom(i).Save()

		if errA != nil || errB != nil || !reflect.DeepEqual(sa, sb) {
			t.Errorf("custom %s: %+v / %+v", a.Custom(i).Name(), sa, sb)
		}
	}
}

func value(entry *world.SchemaEntry, ptr unsafe.Pointer) any {
	return reflect.NewAt(entry.Type, ptr).Elem().Interface()
}

func TestResetClearsRunSnapshottersAndTimers(t *testing.T) {
	t.Parallel()

	var rt roundTrip

	w, g := newWorld(t, buildRoundTrip(&rt))
	g.update = func(ctx *world.Context) {
		rt.run.items = []string{"x"}
		rt.keep.items = []string{"y"}
		rt.timers.After(ctx, 3, Counter{N: 1})

		if err := rt.out.PostDurable(ctx, "a.b", Score2{}); err != nil {
			t.Error(err)
		}

		ctx.Reset()
	}

	tick(t, w)

	if len(rt.run.items) != 0 || !slices.Equal(rt.run.loads, []uint32{0}) || len(rt.keep.loads) != 0 ||
		rt.timers.Len() != 0 || len(world.OutboxOf[Score2](w)) != 1 {
		t.Fatalf("after reset: run %v %v, keep loads %v, timers %d", rt.run.items, rt.run.loads, rt.keep.loads,
			rt.timers.Len())
	}
}

// badRows is a source with a table row for an entity that is not alive.
type badRows struct {
	world.StateView
}

func (badRows) LoadTable(_ *world.SchemaEntry, into *world.TableLoader) error {
	into.Append(world.EntityFromSlot(5, 1))
	return nil
}

// panicky is a source that panics part way.
type panicky struct {
	world.StateView
}

func (panicky) LoadVar(*world.SchemaEntry, *world.VarLoader) error {
	panic("broken source")
}

func TestLoadRefusesInvalidStatesAndHalts(t *testing.T) {
	t.Parallel()

	build := func(reg *world.Registry, _ *game) {
		world.NewTable[Pos](reg, "test.Pos")
		world.NewVar[Score](reg, "test.Score")
	}

	good, _ := newWorld(t, build)
	tick(t, good)

	w, _ := newWorld(t, build)

	if err := w.Load(nil); !errors.Is(err, world.ErrInvalidState) || w.Halted() != nil {
		t.Fatalf("nil source: %v, halted %v", err, w.Halted())
	}

	if err := w.Load(w.View()); !errors.Is(err, world.ErrInvalidState) || w.Halted() != nil {
		t.Fatalf("own view: %v", err)
	}

	for name, src := range map[string]world.StateSource{
		"dead row": badRows{good.View()},
		"panics":   panicky{good.View()},
	} {
		if err := w.Load(src); !errors.Is(err, world.ErrInvalidState) || w.Halted() == nil {
			t.Fatalf("%s: %v, halted %v", name, err, w.Halted())
		}

		if _, err := w.Tick(); !errors.Is(err, world.ErrHalted) {
			t.Fatalf("%s: Tick on a halted world: %v", name, err)
		}

		load(t, w, good.View())
		tick(t, w)
	}
}

func TestLoadChecksTheEntityStore(t *testing.T) {
	t.Parallel()

	good, _ := newWorld(t, nil)
	do(t, good, func(ctx *world.Context) {
		p := ctx.Entities.Spawn("p:a")
		ctx.Entities.SpawnChild(p)
		ctx.Entities.Destroy(ctx.Entities.Spawn(""))
	})

	cases := map[string]func(i int, s world.EntitySlot) world.EntitySlot{
		"zero generation": func(_ int, s world.EntitySlot) world.EntitySlot { s.Generation = 0; return s },
		"owner on a free slot": func(i int, s world.EntitySlot) world.EntitySlot {
			if i == 2 {
				s.Owner = "p:x"
			}

			return s
		},
		"parent with another owner": func(i int, s world.EntitySlot) world.EntitySlot {
			if i == 1 {
				s.Owner = "p:other"
			}

			return s
		},
		"repeated spawn number": func(_ int, s world.EntitySlot) world.EntitySlot {
			if s.Alive {
				s.Seq = 1
			}

			return s
		},
	}

	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w, _ := newWorld(t, nil)
			if err := w.Load(editedSlots{good.View(), edit}); !errors.Is(err, world.ErrInvalidState) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

type editedSlots struct {
	world.StateView

	edit func(i int, s world.EntitySlot) world.EntitySlot
}

func (e editedSlots) EntitySlot(i int) world.EntitySlot {
	return e.edit(i, e.StateView.EntitySlot(i))
}

func TestRegisterSnapshotterValidates(t *testing.T) {
	t.Parallel()

	_, err := world.New(world.MakeFactory(func(reg *world.Registry) *game {
		world.NewTable[Pos](reg, "dup.Name")
		world.RegisterSnapshotter(reg, "dup.Name", &notes{})
		world.RegisterSnapshotter(reg, "bad", &notes{})
		world.RegisterSnapshotter(reg, "nil.Snap", nil)
		world.RegisterSnapshotter(reg, "opt.Snap", &notes{}, world.Public)

		return &game{}
	}))

	for _, want := range []error{world.ErrDuplicateName, world.ErrInvalidName, world.ErrInvalidOption} {
		if !errors.Is(err, want) {
			t.Errorf("%v does not wrap %v", err, want)
		}
	}
}

func TestStateViewByName(t *testing.T) {
	t.Parallel()

	var rt roundTrip

	w, _ := newWorld(t, buildRoundTrip(&rt))
	v := w.View()

	for i, name := range []string{"rt.Pos", "rt.Score", "rt.Timers", "rt.Out"} {
		var ok bool

		switch i {
		case 0:
			_, ok = v.TableByName(name)
		case 1:
			_, ok = v.VarByName(name)
		case 2:
			_, ok = v.TimersByName(name)
		case 3:
			_, ok = v.OutboxByName(name)
		}

		if !ok {
			t.Errorf("%s not found", name)
		}
	}

	if _, ok := v.TableByName("rt.Score"); ok {
		t.Error("a var found as a table")
	}

	if v.Customs() != 2 || v.Custom(1).Name() != "rt.Keep" || !v.Custom(1).PerWorld() {
		t.Errorf("customs %d", v.Customs())
	}

	if len(v.Schema()) != 5 || strconv.Itoa(v.Tables()) != "2" {
		t.Errorf("schema %d, tables %d", len(v.Schema()), v.Tables())
	}
}
