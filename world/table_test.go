package world_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

func TestTableReadsAndWrites(t *testing.T) {
	t.Parallel()

	var pos world.Table[Pos]

	w, _ := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos")
	})

	do(t, w, func(ctx *world.Context) {
		en := ctx.Entities
		a, b, c := en.Spawn("p:a"), en.Spawn("p:b"), en.Spawn("p:a")

		pos.Set(a, Pos{X: 1})
		pos.Set(b, Pos{X: 2})
		pos.Set(c, Pos{X: 3})

		if v, ok := pos.Get(b); !ok || v.X != 2 || !pos.Has(c) || pos.Len() != 3 {
			t.Errorf("Get %v %v", v, ok)
		}

		if !pos.Update(a, func(p *Pos) { p.Y = 10 }) || pos.Update(0, func(*Pos) {}) {
			t.Error("Update")
		}

		pos.Mut(c).Y = 30

		if e, v, ok := pos.FirstOwnedBy("p:a"); !ok || e != a || v.Y != 10 {
			t.Errorf("FirstOwnedBy %v %v %v", e, v, ok)
		}

		pos.Delete(a)

		if pos.Has(a) || pos.Len() != 2 || pos.Mut(a) != nil {
			t.Error("Delete")
		}

		if e, v, ok := pos.FirstOwnedBy("p:a"); !ok || e != c || v.Y != 30 {
			t.Errorf("FirstOwnedBy after Delete %v %v %v", e, v, ok)
		}

		var removed []world.Entity
		for e, v := range pos.Removed() {
			removed = append(removed, e)

			if v.Y != 10 {
				t.Errorf("Removed value %v", v)
			}
		}

		if !slices.Equal(removed, []world.Entity{a}) {
			t.Errorf("Removed %v", removed)
		}

		pos.Set(a, Pos{X: 9})

		if n := len(slices.Collect(maps.Keys(maps.Collect(pos.Removed())))); n != 0 {
			t.Errorf("a row set again is still removed: %d", n)
		}

		if got := slices.Collect(maps.Keys(maps.Collect(pos.All()))); len(got) != 3 {
			t.Errorf("All %v", got)
		}
	})

	// Dense order is insertion order, and compaction keeps it a function of the state.
	var order []int
	for _, v := range pos.All() {
		order = append(order, v.X)
	}

	if !slices.Equal(order, []int{1, 2, 3}) && !slices.Equal(order, []int{9, 2, 3}) {
		t.Fatalf("All order %v", order)
	}
}

func TestTableOfVisitsChildrenInSpawnOrder(t *testing.T) {
	t.Parallel()

	var pos world.Table[Pos]

	w, _ := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos")
	})

	do(t, w, func(ctx *world.Context) {
		root := ctx.Entities.Spawn("")
		kids := []world.Entity{
			ctx.Entities.SpawnChild(root),
			ctx.Entities.SpawnChild(root),
			ctx.Entities.SpawnChild(root),
		}
		pos.Set(kids[2], Pos{X: 2})
		pos.Set(kids[0], Pos{X: 0})

		var got []int
		for _, v := range pos.Of(root) {
			got = append(got, v.X)
		}

		if !slices.Equal(got, []int{0, 2}) {
			t.Errorf("Of %v", got)
		}
	})
}

func TestTableDropsWritesForDeadEntities(t *testing.T) {
	t.Parallel()

	var pos world.Table[Pos]

	w, _ := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos")
	})

	do(t, w, func(ctx *world.Context) {
		e := ctx.Entities.Spawn("")
		pos.Set(e, Pos{X: 1})
		ctx.Entities.Destroy(e)

		if pos.Has(e) {
			t.Error("destroy did not hide the row")
		}

		pos.Set(e, Pos{X: 2})
		pos.Set(0, Pos{})

		if pos.Has(e) || pos.Len() != 0 {
			t.Error("a dead entity got a row")
		}
	})

	if w.DroppedWrites() != 2 {
		t.Fatalf("DroppedWrites %d", w.DroppedWrites())
	}
}

func TestPrivateTablesAreNeverReported(t *testing.T) {
	t.Parallel()

	var pos world.Table[Pos]

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos")
	})
	g.update = func(ctx *world.Context) { pos.Set(ctx.Entities.Spawn(""), Pos{X: int(ctx.Tick)}) }

	if res := tick(t, w); len(res.Changes.Tables) != 0 {
		t.Fatalf("private table reported: %+v", res.Changes.Tables)
	}
}

func TestPublicTableReportsInsertsUpdatesAndDeletes(t *testing.T) {
	t.Parallel()

	var pos world.Table[Pos]

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos", world.Owner)
	})

	var a, b, c, d world.Entity

	g.update = func(ctx *world.Context) {
		a, b, c = ctx.Entities.Spawn(""), ctx.Entities.Spawn(""), ctx.Entities.Spawn("")
		pos.Set(a, Pos{X: 1})
		pos.Set(b, Pos{X: 2})
		pos.Set(c, Pos{X: 3})
	}

	res := tick(t, w)
	if ch := onlyTable(t, res); len(ch.Inserted) != 3 || len(ch.Updated) != 0 || ch.Visibility != world.Owner {
		t.Fatalf("first tick %+v", ch)
	}

	g.update = func(ctx *world.Context) {
		pos.Delete(a)              // a goes; c moves into its place
		pos.Mut(c).Y = 33          // updated
		_ = pos.Mut(b)             // written without a change: still reported
		d = ctx.Entities.Spawn("") // inserted and deleted: not reported
		pos.Set(d, Pos{})
		pos.Delete(d)
	}

	ch := onlyTable(t, tick(t, w))

	if !slices.Equal(ch.Deleted, []world.Entity{a}) || len(ch.Inserted) != 0 || len(ch.Updated) != 2 {
		t.Fatalf("second tick %+v", ch)
	}

	for _, row := range ch.Updated {
		got := *(*Pos)(row.Ptr)
		if want, _ := pos.Get(row.Entity); got != want {
			t.Errorf("row %v points at %v, want %v", row.Entity, got, want)
		}
	}

	g.update = nil

	if idle := tick(t, w); len(idle.Changes.Tables) != 0 {
		t.Fatalf("idle tick reported %+v", idle.Changes.Tables)
	}
}

func TestReplicatedTableSeesAliasedSliceAndMapWrites(t *testing.T) {
	t.Parallel()

	var bags world.Table[Bag]

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		bags = world.NewTable[Bag](reg, "test.Bag", world.Public)
	})

	var a, b world.Entity

	g.update = func(ctx *world.Context) {
		a, b = ctx.Entities.Spawn(""), ctx.Entities.Spawn("")
		bags.Set(a, Bag{Items: []int{1, 2}, Tags: map[string]int{"x": 1}})
		bags.Set(b, Bag{Items: []int{7}})
	}

	if ch := onlyTable(t, tick(t, w)); len(ch.Inserted) != 2 {
		t.Fatalf("first tick %+v", ch)
	}

	// Writes through copies that alias the row's storage, never through Set, Update or Mut.
	g.update = func(*world.Context) {
		row, _ := bags.Get(a)
		row.Items[0] = 100
	}

	ch := onlyTable(t, tick(t, w))
	if len(ch.Updated) != 1 || ch.Updated[0].Entity != a || (*Bag)(ch.Updated[0].Ptr).Items[0] != 100 {
		t.Fatalf("slice alias write: %+v", ch)
	}

	g.update = func(*world.Context) {
		row, _ := bags.Get(a)
		row.Tags["y"] = 2
	}

	if mapCh := onlyTable(t, tick(t, w)); len(mapCh.Updated) != 1 || mapCh.Updated[0].Entity != a {
		t.Fatalf("map alias write: %+v", mapCh)
	}

	// A Mut that changes nothing is not reported for a compared table.
	g.update = func(*world.Context) { bags.Mut(b) }

	if res := tick(t, w); len(res.Changes.Tables) != 0 {
		t.Fatalf("unchanged rows reported: %+v", res.Changes.Tables)
	}
}

func TestTablesHoldNativeSlicesAndMaps(t *testing.T) {
	t.Parallel()

	type Inventory map[string]int

	type Path []Pos

	var (
		inv  world.Table[Inventory]
		path world.Table[Path]
	)

	build := func(reg *world.Registry, _ *game) {
		inv = world.NewTable[Inventory](reg, "test.Inventory")
		path = world.NewTable[Path](reg, "test.Path", world.Public)
	}

	a, _ := newWorld(t, build)

	var e world.Entity

	src := Inventory{"gold": 3}

	do(t, a, func(ctx *world.Context) {
		e = ctx.Entities.Spawn("")
		inv.Set(e, src)
		path.Set(e, Path{{X: 1}, {X: 2}})
	})

	b, _ := newWorld(t, build)
	load(t, b, a.View())

	src["gold"] = 99

	got, ok := inv.Get(e)
	if !ok || got["gold"] != 3 {
		t.Fatalf("loaded inventory %v shares storage with the source", got)
	}

	if p, _ := path.Get(e); len(p) != 2 || p[1].X != 2 {
		t.Fatalf("loaded path %v", p)
	}
}

func TestVars(t *testing.T) {
	t.Parallel()

	var (
		private world.Var[Score]
		public  world.Var[Pos]
		bag     world.Var[Bag]
	)

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		private = world.NewVar[Score](reg, "test.Private")
		public = world.NewVar[Pos](reg, "test.Public", world.Public)
		bag = world.NewVar[Bag](reg, "test.Bag", world.Public)
	})

	g.update = func(*world.Context) {
		private.Set(Score{N: 1})
		public.Update(func(p *Pos) { p.X = 5 })
		bag.Set(Bag{Items: []int{1}})
	}

	res := tick(t, w)
	if names := varNames(res); !slices.Equal(names, []string{"test.Public", "test.Bag"}) {
		t.Fatalf("first tick vars %v", names)
	}

	if (*Pos)(res.Changes.Vars[0].Ptr).X != 5 || private.Get().N != 1 {
		t.Fatal("var values")
	}

	g.update = func(*world.Context) {
		b := bag.Get()
		b.Items[0] = 2 // through an alias
	}

	if names := varNames(tick(t, w)); !slices.Equal(names, []string{"test.Bag"}) {
		t.Fatalf("aliased write vars %v", names)
	}

	g.update = func(*world.Context) { bag.Mut() }

	if names := varNames(tick(t, w)); len(names) != 0 {
		t.Fatalf("unchanged compared var reported %v", names)
	}

	g.update = func(*world.Context) { public.Mut().X = 6 }

	if names := varNames(tick(t, w)); !slices.Equal(names, []string{"test.Public"}) {
		t.Fatalf("Mut vars %v", names)
	}
}

func onlyTable(t *testing.T, res world.TickResult) world.TableChange {
	t.Helper()

	if len(res.Changes.Tables) != 1 {
		t.Fatalf("%d table changes: %+v", len(res.Changes.Tables), res.Changes.Tables)
	}

	return res.Changes.Tables[0]
}

func varNames(res world.TickResult) []string {
	names := make([]string, 0, len(res.Changes.Vars))
	for _, v := range res.Changes.Vars {
		names = append(names, v.Name)
	}

	return names
}
