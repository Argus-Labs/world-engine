package cardinal

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/immutable"
)

type benchHandles struct {
	w      *World
	pos    Component[Position3D]
	vel    Component[Velocity3D]
	health Component[Health2]
	xform  Component[Transform]
	inv    Component[Inventory]
	stats  Component[PlayerStats]
	ai     Component[AIBehavior]
	rend   Component[Renderer]
	phys   Component[Physics]
	net    Component[NetworkSync]
}

func newBenchHandles() benchHandles {
	w := newBenchWorld()

	return benchHandles{
		w:      w,
		pos:    w.Component[Position3D](),
		vel:    w.Component[Velocity3D](),
		health: w.Component[Health2](),
		xform:  w.Component[Transform](),
		inv:    w.Component[Inventory](),
		stats:  w.Component[PlayerStats](),
		ai:     w.Component[AIBehavior](),
		rend:   w.Component[Renderer](),
		phys:   w.Component[Physics](),
		net:    w.Component[NetworkSync](),
	}
}

func (h benchHandles) create5(j int) EntityID {
	e := h.w.Create()
	h.pos.Set(e, Position3D{X: float64(j), Y: float64(j), Z: float64(j)})
	h.vel.Set(e, Velocity3D{X: float64(j), Y: float64(j), Z: float64(j)})
	h.health.Set(e, Health2{Current: j, Max: 100})
	h.xform.Set(e, Transform{Scale: 1.0, Rotation: float64(j)})
	h.inv.Set(e, Inventory{Items: immutable.SliceOf("item"), Capacity: 10})

	return e
}

func (h benchHandles) create10(j int) {
	e := h.create5(j)
	h.stats.Set(e, PlayerStats{Level: j, Experience: j * 10, Strength: 10, Agility: 8})
	h.ai.Set(e, AIBehavior{State: "idle", Target: 0, Aggression: 0.5, PatrolRange: 5.0})
	h.rend.Set(e, Renderer{Model: "model", Texture: "texture", Visible: true, ZIndex: 1})
	h.phys.Set(e, Physics{Mass: 1.0, Friction: 0.1, Restitution: 0.8, IsStatic: false})
	h.net.Set(e, NetworkSync{
		PlayerID: "player", LastUpdate: int64(j), SyncRate: 30.0,
		IsDirty: false, Interpolate: true,
	})
}

func BenchmarkCardinal_Entity_Create(b *testing.B) {
	b.Run("1 component", func(b *testing.B) {
		h := newBenchHandles()

		b.ReportAllocs()

		for b.Loop() {
			e := h.w.Create()
			h.pos.Set(e, Position3D{X: 1.0, Y: 2.0, Z: 3.0})
		}
	})

	b.Run("5 components", func(b *testing.B) {
		h := newBenchHandles()

		b.ReportAllocs()

		for b.Loop() {
			h.create5(1)
		}
	})

	b.Run("10 components", func(b *testing.B) {
		h := newBenchHandles()

		b.ReportAllocs()

		for b.Loop() {
			h.create10(1)
		}
	})
}

func BenchmarkCardinal_Iteration_Mutate(b *testing.B) {
	b.Run("1 component 100 entities", func(b *testing.B) {
		h := newBenchHandles()
		for j := range 100 {
			e := h.w.Create()
			h.pos.Set(e, Position3D{X: float64(j), Y: float64(j), Z: float64(j)})
		}

		b.ReportAllocs()

		for b.Loop() {
			for _, pos := range h.pos.All() {
				pos.X += 1.0
			}
		}
	})

	b.Run("5 components 100 entities", func(b *testing.B) {
		h := newBenchHandles()
		for j := range 100 {
			h.create5(j)
		}

		b.ReportAllocs()

		for b.Loop() {
			for _, p := range Query2(h.pos, h.vel).All() {
				p.B.X = p.A.X * 0.1
				p.B.Y = p.A.Y * 0.1
			}
		}
	})

	b.Run("10 components 100 entities", func(b *testing.B) {
		h := newBenchHandles()
		for j := range 100 {
			h.create10(j)
		}

		b.ReportAllocs()

		for b.Loop() {
			for _, q := range Query4(h.pos, h.health, h.phys, h.rend).All() {
				q.C.Mass = q.A.X * 0.01
				q.D.Visible = q.B.Current > 50
			}
		}
	})
}

func newBenchWorld() *World {
	w := newBareWorld()
	w.RegisterComponent[Position3D]()
	w.RegisterComponent[Velocity3D]()
	w.RegisterComponent[Health2]()
	w.RegisterComponent[Inventory]()
	w.RegisterComponent[Transform]()
	w.RegisterComponent[PlayerStats]()
	w.RegisterComponent[AIBehavior]()
	w.RegisterComponent[NetworkSync]()
	w.RegisterComponent[Physics]()
	w.RegisterComponent[Renderer]()

	return w
}

// Benchmark component types.
type Position3D struct {
	X, Y, Z float64
}

func (Position3D) Name() string { return "Position" }

type Velocity3D struct {
	X, Y, Z float64
}

func (Velocity3D) Name() string { return "Velocity" }

type Health2 struct {
	Current, Max int
}

func (Health2) Name() string { return "Health" }

type Transform struct {
	Scale    float64
	Rotation float64
}

func (Transform) Name() string { return "Transform" }

type Inventory struct {
	Items    immutable.Slice[string]
	Capacity int
}

func (Inventory) Name() string { return "Inventory" }

type PlayerStats struct {
	Level      int
	Experience int
	Strength   int
	Agility    int
}

func (PlayerStats) Name() string { return "PlayerStats" }

type AIBehavior struct {
	State       string
	Target      EntityID
	Aggression  float64
	PatrolRange float64
}

func (AIBehavior) Name() string { return "AIBehavior" }

type Renderer struct {
	Model   string
	Texture string
	Visible bool
	ZIndex  int
}

func (Renderer) Name() string { return "Renderer" }

type Physics struct {
	Mass        float64
	Friction    float64
	Restitution float64
	IsStatic    bool
}

func (Physics) Name() string { return "Physics" }

type NetworkSync struct {
	PlayerID    string
	LastUpdate  int64
	SyncRate    float64
	IsDirty     bool
	Interpolate bool
}

func (NetworkSync) Name() string { return "NetworkSync" }

// BenchmarkCardinal_Iteration_Filtered iterates a filtered query. "unrelated spawn" spawns an entity
// the query cannot match on the first visit, as a system that fires a projectile would; the rest of
// the iteration must stay on the fast path.
func BenchmarkCardinal_Iteration_Filtered(b *testing.B) {
	for _, spawn := range []bool{false, true} {
		name := "no mutation"
		if spawn {
			name = "unrelated spawn"
		}

		b.Run(name, func(b *testing.B) {
			h := newBenchHandles()
			for j := range 1000 {
				h.create5(j)
			}

			q := Query2(h.pos, h.vel).Without(h.ai)

			b.ReportAllocs()

			for b.Loop() {
				spawned := EntityID(0)

				for _, p := range q.All() {
					p.B.X = p.A.X * 0.1

					if spawn && spawned == 0 {
						spawned = h.w.Create()
						h.net.Set(spawned, NetworkSync{})
					}
				}

				if spawn {
					h.w.Destroy(spawned)
				}
			}
		})
	}
}
