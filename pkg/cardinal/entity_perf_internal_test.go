package cardinal

import (
	"testing"
)

type perfHandles struct {
	w       *World
	pos     Component[Position3D]
	vel     Component[Velocity3D]
	inv     Component[Inventory]
	posVel  PairQuery[Position3D, Velocity3D]
	allEnts EntityQuery
}

// newPerfEntityState resolves handles once so world setup stays out of steady-state measurements.
func newPerfEntityState(t testing.TB) perfHandles {
	t.Helper()

	w := newBenchWorld()
	pos := w.Component[Position3D]()
	vel := w.Component[Velocity3D]()

	return perfHandles{
		w:       w,
		pos:     pos,
		vel:     vel,
		inv:     w.Component[Inventory](),
		posVel:  Query2(pos, vel),
		allEnts: w.Entities(),
	}
}

func (h perfHandles) createPair() EntityID {
	eid := h.w.Create()
	h.pos.Set(eid, Position3D{})
	h.vel.Set(eid, Velocity3D{})

	return eid
}

func BenchmarkEntityOperations(b *testing.B) {
	b.Run("AddRemove", func(b *testing.B) {
		h := newPerfEntityState(b)
		eid := h.createPair()

		b.ReportAllocs()

		for b.Loop() {
			h.vel.Remove(eid)
			h.vel.Set(eid, Velocity3D{X: 1})
		}

		if !h.vel.Has(eid) {
			b.Fatal("component was not restored")
		}
	})
	b.Run("Get", func(b *testing.B) {
		h := newPerfEntityState(b)
		eid := h.createPair()
		h.pos.Set(eid, Position3D{X: 1})

		var x float64

		b.ReportAllocs()

		for b.Loop() {
			p, ok := h.pos.Get(eid)
			if !ok {
				b.Fatal("missing component")
			}

			x = p.X
		}

		if x != 1 {
			b.Fatal("unexpected component value")
		}
	})
	b.Run("MutateInPlace", func(b *testing.B) {
		h := newPerfEntityState(b)
		eid := h.createPair()
		h.pos.Set(eid, Position3D{X: 1})

		b.ReportAllocs()

		for b.Loop() {
			h.pos.MustGet(eid).X += 1
		}
	})
	b.Run("Set", func(b *testing.B) {
		h := newPerfEntityState(b)
		eid := h.createPair()

		b.ReportAllocs()

		for b.Loop() {
			h.pos.Set(eid, Position3D{X: 1})
		}

		if h.pos.MustGet(eid).X != 1 {
			b.Fatal("component was not written")
		}
	})
	b.Run("HasPresent", func(b *testing.B) {
		h := newPerfEntityState(b)
		eid := h.createPair()

		b.ReportAllocs()

		for b.Loop() {
			if !h.pos.Has(eid) {
				b.Fatal("missing component")
			}
		}
	})
	b.Run("HasAbsent", func(b *testing.B) {
		h := newPerfEntityState(b)
		eid := h.createPair()

		b.ReportAllocs()

		for b.Loop() {
			if h.inv.Has(eid) {
				b.Fatal("unexpected component")
			}
		}
	})
	b.Run("HasMissingEntity", func(b *testing.B) {
		h := newPerfEntityState(b)

		b.ReportAllocs()

		for b.Loop() {
			if h.pos.Has(999) {
				b.Fatal("unexpected entity")
			}
		}
	})
	b.Run("LookupGet", func(b *testing.B) {
		h := newPerfEntityState(b)
		eid := h.createPair()
		h.pos.Set(eid, Position3D{X: 1})

		b.ReportAllocs()

		for b.Loop() {
			p, _, ok := h.posVel.Get(eid)
			if !ok || p.X != 1 {
				b.Fatal("entity lookup failed")
			}
		}
	})
	b.Run("CreateDestroy", func(b *testing.B) {
		h := newPerfEntityState(b)
		warmup := h.createPair()
		h.w.Destroy(warmup)
		b.ReportAllocs()

		for b.Loop() {
			eid := h.createPair()
			if !h.w.Destroy(eid) {
				b.Fatal("entity was not destroyed")
			}
		}
	})
	b.Run("CreateGrowing", benchmarkCreateGrowing)
	b.Run("DestroyCreate1024", benchmarkDestroyCreate1024)
	b.Run("Alive1024", benchmarkAlive1024)
	b.Run("CreateDestroyTick64", benchmarkCreateDestroyTick64)
	b.Run("AddRemoveTick64", benchmarkAddRemoveTick64)
}

// benchmarkCreateDestroyTick64 runs ticks that each create and destroy 64 entities, so the slots
// freed during a tick wait for endTick before reuse.
func benchmarkCreateDestroyTick64(b *testing.B) {
	h := newPerfEntityState(b)

	b.ReportAllocs()

	for b.Loop() {
		h.w.state.beginTick()

		for range 64 {
			if !h.w.Destroy(h.createPair()) {
				b.Fatal("entity was not destroyed")
			}
		}

		h.w.state.endTick()
	}
}

// benchmarkAddRemoveTick64 runs ticks that each remove and re-add a component 64 times on one of
// 64 live entities.
func benchmarkAddRemoveTick64(b *testing.B) {
	h := newPerfEntityState(b)
	live := newPerfLiveEntities(h)[:64]

	b.ReportAllocs()

	for b.Loop() {
		h.w.state.beginTick()

		for _, eid := range live {
			h.vel.Remove(eid)
			h.vel.Set(eid, Velocity3D{X: 1})
		}

		h.w.state.endTick()
	}
}

// benchmarkCreateGrowing creates entities into a world whose entity table keeps growing.
func benchmarkCreateGrowing(b *testing.B) {
	h := newPerfEntityState(b)

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		if i == 1<<20 { // Keep the world from growing without bound.
			b.StopTimer()

			h = newPerfEntityState(b)
			i = 0

			b.StartTimer()
		}

		h.createPair()
	}
}

// benchmarkDestroyCreate1024 destroys an entity and creates one in its place among 1024 live
// entities, the free-list path.
func benchmarkDestroyCreate1024(b *testing.B) {
	h := newPerfEntityState(b)
	live := newPerfLiveEntities(h)

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		index := i % len(live)
		if !h.w.Destroy(live[index]) {
			b.Fatal("entity was not destroyed")
		}

		live[index] = h.createPair()
	}
}

func benchmarkAlive1024(b *testing.B) {
	h := newPerfEntityState(b)
	live := newPerfLiveEntities(h)

	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		if !h.w.Alive(live[i%len(live)]) {
			b.Fatal("entity not alive")
		}
	}
}

// newPerfLiveEntities creates 1024 entities, so lookups and reuse spread over a populated table.
func newPerfLiveEntities(h perfHandles) []EntityID {
	live := make([]EntityID, 1024)
	for i := range live {
		live[i] = h.createPair()
	}

	return live
}

func BenchmarkEntityIteration(b *testing.B) {
	b.Run("1Component", func(b *testing.B) {
		w := newBenchWorld()
		pos := w.Component[Position3D]()

		for i := range 100 {
			eid := w.Create()
			pos.Set(eid, Position3D{X: float64(i)})
		}

		b.ReportAllocs()

		for b.Loop() {
			count := 0

			for _, p := range pos.All() {
				p.X += 1
				count++
			}

			if count != 100 {
				b.Fatal("iteration missed an entity")
			}
		}
	})

	b.Run("Query2_100", func(b *testing.B) {
		h := newPerfEntityState(b)
		for i := range 100 {
			eid := h.w.Create()
			h.pos.Set(eid, Position3D{X: float64(i)})
			h.vel.Set(eid, Velocity3D{X: 1})
		}

		b.ReportAllocs()

		for b.Loop() {
			count := 0

			for _, p := range Query2(h.pos, h.vel).All() {
				p.A.X += p.B.X
				count++
			}

			if count != 100 {
				b.Fatal("iteration missed an entity")
			}
		}
	})

	b.Run("Query2_Each_100", func(b *testing.B) {
		h := newPerfEntityState(b)
		for i := range 100 {
			eid := h.w.Create()
			h.pos.Set(eid, Position3D{X: float64(i)})
			h.vel.Set(eid, Velocity3D{X: 1})
		}

		b.ReportAllocs()

		for b.Loop() {
			count := 0

			Query2(h.pos, h.vel).Each(func(_ EntityID, pos *Position3D, vel *Velocity3D) {
				pos.X += vel.X
				count++
			})

			if count != 100 {
				b.Fatal("iteration missed an entity")
			}
		}
	})

	b.Run("Query2_10000", func(b *testing.B) {
		h := newPerfEntityState(b)
		for i := range 10000 {
			eid := h.w.Create()
			h.pos.Set(eid, Position3D{X: float64(i)})
			h.vel.Set(eid, Velocity3D{X: 1})
		}

		b.ReportAllocs()

		for b.Loop() {
			count := 0

			for _, p := range Query2(h.pos, h.vel).All() {
				p.A.X += p.B.X
				count++
			}

			if count != 10000 {
				b.Fatal("iteration missed an entity")
			}
		}
	})

	b.Run("Query2_Sparse100of10000", func(b *testing.B) {
		h := newPerfEntityState(b)
		for i := range 10000 {
			eid := h.w.Create()
			h.pos.Set(eid, Position3D{X: float64(i)})

			if i%100 == 0 {
				h.vel.Set(eid, Velocity3D{X: 1})
			}
		}

		b.ReportAllocs()

		for b.Loop() {
			count := 0

			for _, p := range Query2(h.pos, h.vel).All() {
				p.A.X += p.B.X
				count++
			}

			if count != 100 {
				b.Fatal("iteration missed an entity")
			}
		}
	})
}

type plainSliceComp struct {
	Items []int
}

type plainMapComp struct {
	Values map[int]int
}

func BenchmarkPlainGoCollectionsInComponent(b *testing.B) {
	b.Run("SliceSetOne_256", func(b *testing.B) {
		w := newBareWorld()
		comp := w.RegisterComponent[plainSliceComp]()
		eid := w.Create()
		comp.Set(eid, plainSliceComp{Items: make([]int, 256)})

		b.ReportAllocs()

		for i := 0; b.Loop(); i++ {
			c := comp.MustGet(eid)
			c.Items[128] = i
		}
	})

	b.Run("MapSetExistingOne_256", func(b *testing.B) {
		w := newBareWorld()
		comp := w.RegisterComponent[plainMapComp]()
		eid := w.Create()

		m := make(map[int]int, 256)
		for i := range 256 {
			m[i] = i
		}

		comp.Set(eid, plainMapComp{Values: m})

		b.ReportAllocs()

		for i := 0; b.Loop(); i++ {
			c := comp.MustGet(eid)
			c.Values[128] = i
		}
	})

	b.Run("MapGetAll_4096", func(b *testing.B) {
		w := newBareWorld()
		comp := w.RegisterComponent[plainMapComp]()
		eid := w.Create()

		m := make(map[int]int, 4096)
		for i := range 4096 {
			m[i] = i
		}

		comp.Set(eid, plainMapComp{Values: m})

		b.ReportAllocs()

		for b.Loop() {
			c := comp.MustGet(eid)

			sum := 0
			for k := range 4096 {
				sum += c.Values[k]
			}

			if sum == 0 {
				b.Fatal("unexpected sum")
			}
		}
	})
}

// Keep steady-state handle and query operations completely off the heap.
func TestEntity_SteadyStateAllocations(t *testing.T) {
	h := newPerfEntityState(t)
	eid := h.createPair()
	h.pos.Set(eid, Position3D{X: 42})

	// Warm up one create/destroy cycle so slabs and sparse pages exist.
	warmup := h.createPair()
	h.w.Destroy(warmup)

	cases := []struct {
		name string
		run  func() bool
	}{
		{"Alive", func() bool { return h.w.Alive(eid) }},
		{"Get", func() bool { p, ok := h.pos.Get(eid); return ok && p.X == 42 }},
		{"MustGet", func() bool { return h.pos.MustGet(eid).X == 42 }},
		{"Set", func() bool {
			h.pos.Set(eid, Position3D{X: 42})
			return h.pos.MustGet(eid).X == 42
		}},
		{"AddRemove", func() bool {
			h.vel.Remove(eid)
			h.vel.Set(eid, Velocity3D{X: 1})

			return h.vel.Has(eid)
		}},
		{"HasPresent", func() bool { return h.pos.Has(eid) }},
		{"HasAbsent", func() bool { return !h.inv.Has(eid) }},
		{"HasMissingEntity", func() bool { return !h.pos.Has(999) }},
		{"Query2Get", func() bool {
			p, _, ok := h.posVel.Get(eid)
			return ok && p.X == 42
		}},
		{"ComponentAll", func() bool {
			count := 0

			for _, p := range h.pos.All() {
				if p.X != 42 {
					return false
				}

				count++
			}

			return count == 1
		}},
		{"Query2All", func() bool {
			count := 0

			for _, pair := range Query2(h.pos, h.vel).All() {
				if pair.A.X != 42 {
					return false
				}

				count++
			}

			return count == 1
		}},
		{"Query2Each", func() bool {
			count := 0

			Query2(h.pos, h.vel).Each(func(_ EntityID, p *Position3D, _ *Velocity3D) {
				if p.X == 42 {
					count++
				}
			})

			return count == 1
		}},
		{"Query2Single", func() bool {
			found, p, _, err := Query2(h.pos, h.vel).Single()
			return err == nil && found == eid && p.X == 42
		}},
		{"CreateDestroy", func() bool {
			created := h.createPair()
			return h.w.Alive(created) && h.w.Destroy(created)
		}},
		{"CreateDestroyInTick", func() bool {
			h.w.state.beginTick()
			defer h.w.state.endTick()

			created := h.createPair()

			return h.w.Alive(created) && h.w.Destroy(created)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok := true
			allocs := testing.AllocsPerRun(100, func() { ok = tc.run() && ok })

			if !ok {
				t.Fatal("operation returned an unexpected result")
			}

			if allocs != 0 {
				t.Fatalf("expected zero steady-state allocations, got %g per operation", allocs)
			}
		})
	}
}
