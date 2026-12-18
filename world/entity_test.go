package world_test

import (
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

func TestEntityGenerationsNeverRestart(t *testing.T) {
	t.Parallel()

	w, g := newWorld(t, nil)

	var before, after []world.Entity

	g.init = func(ctx *world.Context) {
		var out *[]world.Entity
		if before == nil {
			out = &before
		} else {
			out = &after
		}

		for range 3 {
			*out = append(*out, ctx.Entities.Spawn("p:a"))
		}
	}

	tick(t, w)

	g.update = func(ctx *world.Context) { ctx.Reset() }

	tick(t, w)

	g.update = nil

	tick(t, w)

	for i := range before {
		if before[i].Index() != after[i].Index() || after[i].Generation() != before[i].Generation()+1 {
			t.Errorf("entity %d: %v before the reset, %v after", i, before[i], after[i])
		}

		if w.View().EntitySlot(int(before[i].Index())).Generation != after[i].Generation() {
			t.Errorf("slot %d generation", i)
		}
	}

	do(t, w, func(ctx *world.Context) {
		for _, e := range before {
			if ctx.Entities.Alive(e) {
				t.Errorf("%v from before the reset is alive", e)
			}
		}
	})
}

func TestEntityIDsAreNotReusedWithinATick(t *testing.T) {
	t.Parallel()

	w, g := newWorld(t, nil)

	var a, b, c world.Entity

	g.update = func(ctx *world.Context) {
		a = ctx.Entities.Spawn("")
		ctx.Entities.Destroy(a)
		b = ctx.Entities.Spawn("")
	}

	res := tick(t, w)

	if a.Index() == b.Index() {
		t.Fatalf("slot of %v reused by %v in the same tick", a, b)
	}

	if !slices.Equal(res.Changes.Spawned, []world.Entity{b}) || len(res.Changes.Destroyed) != 0 {
		t.Fatalf("Spawned %v, Destroyed %v", res.Changes.Spawned, res.Changes.Destroyed)
	}

	g.update = func(ctx *world.Context) { c = ctx.Entities.Spawn("") }

	tick(t, w)

	if c.Index() != a.Index() || c.Generation() != a.Generation()+1 {
		t.Fatalf("the next tick spawned %v, want slot %d generation %d", c, a.Index(), a.Generation()+1)
	}
}

func TestEntityHierarchyAndOwners(t *testing.T) {
	t.Parallel()

	w, _ := newWorld(t, nil)

	var dead []world.Entity

	do(t, w, func(ctx *world.Context) {
		en := ctx.Entities
		root := en.Spawn("p:a")
		c1 := en.SpawnChild(root)
		g1 := en.SpawnChild(c1)
		c2 := en.SpawnChild(root)
		other := en.Spawn("p:b")

		if en.Owner(g1) != "p:a" || en.Parent(g1) != c1 || en.Parent(root) != 0 || en.Owner(other) != "p:b" {
			t.Errorf("owner %q, parent %v", en.Owner(g1), en.Parent(g1))
		}

		if got := slices.Collect(en.Children(root)); !slices.Equal(got, []world.Entity{c1, c2}) {
			t.Errorf("Children %v", got)
		}

		if got := slices.Collect(en.OwnedBy("p:a")); !slices.Equal(got, []world.Entity{root, c1, g1, c2}) {
			t.Errorf("OwnedBy %v", got)
		}

		if got := slices.Collect(en.OwnedBy("")); len(got) != 0 {
			t.Errorf("the empty identity owns %v", got)
		}

		en.Destroy(c1)
		dead = []world.Entity{c1, g1}

		if en.Alive(c1) || en.Alive(g1) || !en.Alive(c2) {
			t.Error("destroy is not immediate")
		}

		if got := slices.Collect(en.Children(root)); !slices.Equal(got, []world.Entity{c2}) {
			t.Errorf("Children after Destroy %v", got)
		}

		if en.SpawnChild(c1) != 0 || en.Owner(c1) != "" || en.Parent(g1) != 0 {
			t.Error("a dead entity still answers")
		}
	})

	if w.DroppedWrites() != 1 {
		t.Fatalf("DroppedWrites %d", w.DroppedWrites())
	}

	view := w.View()
	if got := view.FreeList(); !slices.Equal(got, []uint32{dead[0].Index(), dead[1].Index()}) {
		t.Fatalf("FreeList %v", got)
	}
}

func TestOnDestroyRunsDepthFirstForEveryDescendant(t *testing.T) {
	t.Parallel()

	var (
		pos  world.Table[Pos]
		seen []world.Entity
		rows []bool
	)

	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		pos = world.NewTable[Pos](reg, "test.Pos")

		reg.OnDestroy(func(e world.Entity) {
			seen = append(seen, e)
			rows = append(rows, pos.Has(e))
		})
	})

	var root, a, a1, a2, b world.Entity

	do(t, w, func(ctx *world.Context) {
		en := ctx.Entities
		root = en.Spawn("")
		a = en.SpawnChild(root)
		a1 = en.SpawnChild(a)
		a2 = en.SpawnChild(a)
		b = en.SpawnChild(root)

		for _, e := range []world.Entity{root, a, a1, a2, b} {
			pos.Set(e, Pos{})
		}
	})

	g.update = func(ctx *world.Context) {
		ctx.Entities.Destroy(root)

		if !slices.Equal(seen, []world.Entity{root, a, a1, a2, b}) {
			t.Errorf("hooks ran for %v", seen)
		}
	}

	res := tick(t, w)

	if slices.Contains(rows, true) {
		t.Fatalf("a hook saw a row of a destroyed entity: %v", rows)
	}

	if !slices.Equal(res.Changes.Destroyed, []world.Entity{root, a, a1, a2, b}) {
		t.Fatalf("Destroyed %v", res.Changes.Destroyed)
	}
}

func TestOnDestroyIsNotCalledByReset(t *testing.T) {
	t.Parallel()

	calls := 0
	w, g := newWorld(t, func(reg *world.Registry, _ *game) {
		reg.OnDestroy(func(world.Entity) { calls++ })
	})
	g.init = func(ctx *world.Context) { ctx.Entities.Spawn("") }

	tick(t, w)

	g.update = func(ctx *world.Context) { ctx.Reset() }

	tick(t, w)

	if calls != 0 {
		t.Fatalf("%d OnDestroy calls", calls)
	}
}
