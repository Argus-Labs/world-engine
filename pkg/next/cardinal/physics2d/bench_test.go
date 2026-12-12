package physics2d_test

import (
	"fmt"
	"math"
	"runtime"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
)

// The benchmarks of the physics module.
//
// They run on a raw cardinal.Shard, driven the way a host drives it: one Tick call per tick. The
// worldtest harness the tests use runs every tick on two shards and compares them, which is
// not what a game pays.
//
// Every benchmark reports, next to the time and the allocations of one operation, what its scene
// held when the timer started: "pairs", the touching pairs in ActiveContacts, and "awake", the
// moving bodies whose Awake flag is set. A benchmark that rebuilds the Box2D world also reports
// "resleep-ticks": how many ticks after a rebuild the scene needs to be as awake, or as asleep,
// as it was. A rebuild builds sleeping bodies asleep and wakes none of them, so this is 1 for
// every scene: the first tick after the rebuild already finds the scene as it was.
//
// The scenes of the matrix (BenchmarkTick, BenchmarkRebuildCall, BenchmarkRebuildTick,
// BenchmarkAmortised600, BenchmarkSteady600) step at 60 Hz, as the scenes of the plugin's
// benchmarks did:
//
//	sparse       dynamic circles 8 m apart in zero gravity, all drifting the same way: every body
//	             awake, no pair ever touching.
//	pile         one-metre boxes at rest on a ground, in pyramids and stacks, with sleeping turned
//	             off: every body awake, about 1.3 touching pairs a body. The dearest a pile can be.
//	pile-asleep  the same pile with sleeping allowed, after it has fallen asleep: no body awake,
//	             the same pairs. What a rebuild usually finds.

const (
	benchTickRate = 60

	// benchInterval is the number of ticks between two invalidations in BenchmarkAmortised600: a
	// host that snapshots every 600 ticks drops the Box2D world that often.
	benchInterval = 600

	// benchWarmupTicks is the fewest ticks a matrix scene runs after a restore before anything is
	// timed: the restore dropped the Box2D world, and the first steps of a new one solve from cold.
	benchWarmupTicks = 10
	// benchWarmupCap bounds the wait for a scene to be as awake as it was when it was marked.
	benchWarmupCap = 600

	// benchSettleTicks is how long a pile is left to settle before it is marked: five seconds.
	benchSettleTicks = 300
	// benchSettleCap bounds the wait for a pile to fall asleep.
	benchSettleCap = 1800
	// benchRestSpeed is the speed, in metres per second, below which a box of a pile is at rest.
	benchRestSpeed = 0.01

	benchSparse     = "sparse"
	benchPile       = "pile"
	benchPileAsleep = "pile-asleep"

	benchProbeSystem = "benchprobe.benchProbe"
)

// benchProbe hands a benchmark a physics.Query: it runs the function the benchmark left in ask
// and does nothing otherwise, which costs a tick one call that returns at once.
type benchProbe struct {
	Physics physics.Query
	ask     *func(q physics.Query)
}

func (s benchProbe) Run(cardinal.Tick) {
	if *s.ask != nil {
		(*s.ask)(s.Physics)
	}
}

// benchShard is one shard running the physics module, and what a benchmark knows about its scene.
type benchShard struct {
	b     *testing.B
	shard *cardinal.Shard
	ask   *func(q physics.Query)

	// spawned counts the bodies of the scene; moving lists the ones that are not static, whose
	// Awake flags say how much of the scene is awake.
	spawned int
	moving  []cardinal.Entity

	// settled is the state every operation of a benchmark starts from, and pairs and awake are
	// what it held: see mark.
	settled *cardinal.Checkpoint
	pairs   int
	awake   int
	// resleep is the number of ticks it took, when the scene was marked, for the scene to be as
	// awake as the settled state again after a rebuild.
	resleep int
}

// benchNewShard builds a shard from mods, in that order, with the probe after them: a query the
// probe makes sees the world the step left.
func benchNewShard(b *testing.B, mods ...cardinal.ModuleDef) *benchShard {
	b.Helper()

	s := &benchShard{b: b, ask: new(func(q physics.Query))}
	mods = append(mods, cardinal.Module("benchprobe", cardinal.System(benchProbe{ask: s.ask})))

	shard, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: benchTickRate}, mods...)
	if err != nil {
		b.Fatalf("NewShard: %v", err)
	}

	s.shard = shard
	// A Box2D world with workers owns goroutines until it is destroyed, and the shard has no
	// other way to let go of one.
	b.Cleanup(shard.InvalidateResources)

	return s
}

func (s *benchShard) spawn(pos, vel physics.Vec2, pb physics.PhysicsBody2D) {
	s.b.Helper()

	components := []any{physics.Transform2D{Position: pos}, physics.Velocity2D{Linear: vel}, pb}

	e, err := s.shard.Spawn(cardinal.HostIdentity, components...)
	if err != nil {
		s.b.Fatalf("spawn: %v", err)
	}

	s.spawned++
	if pb.BodyType != physics.BodyTypeStatic {
		s.moving = append(s.moving, e)
	}
}

func (s *benchShard) tick() {
	if _, err := s.shard.Tick(cardinal.TickInput{}); err != nil {
		s.b.Fatalf("tick %d: %v", s.shard.TickNum()+1, err)
	}
}

func (s *benchShard) tickN(n int) {
	for range n {
		s.tick()
	}
}

// query runs fn with a physics.Query, in a tick in which only the probe runs: no step. A
// benchmark of a query, or of the rebuild, does what it times inside fn, where the handles of the
// query are valid. fn must not call the shard, and must not fail the benchmark: it runs inside a
// system.
func (s *benchShard) query(fn func(q physics.Query)) {
	s.b.Helper()

	*s.ask = fn
	_, err := s.shard.TickSystem(benchProbeSystem, cardinal.TickInput{})
	*s.ask = nil

	if err != nil {
		s.b.Fatalf("probe: %v", err)
	}
}

// touching returns the number of pairs in ActiveContacts.
func (s *benchShard) touching() int {
	contacts, _ := cardinal.GetSingleton[physics.ActiveContacts](s.shard)

	return contacts.Pairs.Len()
}

// awakeBodies returns how many of the scene's moving bodies have their Awake flag set.
func (s *benchShard) awakeBodies() int {
	s.b.Helper()

	n := 0

	for _, e := range s.moving {
		pb, ok := cardinal.Get[physics.PhysicsBody2D](s.shard, e)
		if !ok {
			s.b.Fatalf("entity %v lost its body", e)
		}

		if pb.Awake {
			n++
		}
	}

	return n
}

// fastest returns the highest speed among the scene's moving bodies.
func (s *benchShard) fastest() float64 {
	top := 0.0

	for _, e := range s.moving {
		v, _ := cardinal.Get[physics.Velocity2D](s.shard, e)
		top = max(top, math.Hypot(v.Linear.X, v.Linear.Y))
	}

	return top
}

// observe records what the scene holds now as what the benchmark starts from.
func (s *benchShard) observe() {
	s.b.Helper()

	s.pairs = s.touching()
	s.awake = s.awakeBodies()
}

// mark makes the state the shard is in the settled state of the scene: the one rewind goes back
// to. It leaves the shard rewound, so every benchmark starts where each of its operations does.
func (s *benchShard) mark() {
	s.b.Helper()

	s.settled = s.shard.Checkpoint()
	s.observe()
	s.resleep = s.rewind()
}

// rewind restores the settled state and then ticks until the Box2D world the restore dropped is
// warm again and the scene is as awake as the settled state was. A restore invalidates, so the
// first of those ticks rebuilds the world. A rebuild wakes nothing, so the awake count is back at
// once; the wait is kept in case that ever changes. Operations of a benchmark that
// start with a rewind all start from the same tables and the same Box2D world, since both are a
// function of the checkpoint, and with a garbage collector that has nothing left to do.
//
// It returns the number of ticks it took for the awake count to come back.
func (s *benchShard) rewind() int {
	s.b.Helper()

	if err := s.shard.Restore(s.settled); err != nil {
		s.b.Fatalf("restore: %v", err)
	}

	resleep := 0

	for ticks := 1; ; ticks++ {
		s.tick()

		if resleep == 0 && s.awakeBodies() == s.awake {
			resleep = ticks
		}

		if resleep != 0 && ticks >= benchWarmupTicks {
			// The restore and the rebuild left garbage. Collect it here, outside the timer, so
			// that what is timed next starts with an idle collector and pays for its own.
			runtime.GC()

			return resleep
		}

		if ticks == benchWarmupCap {
			s.b.Fatalf("%d of the scene's bodies are awake %d ticks after a restore, %d were when it was marked",
				s.awakeBodies(), ticks, s.awake)
		}
	}
}

// requireSettled fails the benchmark if the scene no longer holds the pairs and the awake bodies
// it was marked with: what was timed would then not be the scene the benchmark names.
func (s *benchShard) requireSettled(when string) {
	s.b.Helper()

	if pairs, awake := s.touching(), s.awakeBodies(); pairs != s.pairs || awake != s.awake {
		s.b.Fatalf("%s the scene has %d touching pairs and %d awake bodies; it was timed as %d and %d",
			when, pairs, awake, s.pairs, s.awake)
	}
}

// report adds the scene's contact density to the benchmark's result. It has to come after the
// timed loop: the loop's first iteration resets the timer, and the metrics with it.
func (s *benchShard) report(rebuilds bool) {
	s.b.ReportAllocs()
	s.b.ReportMetric(float64(s.pairs), "pairs")
	s.b.ReportMetric(float64(s.awake), "awake")

	if rebuilds {
		s.b.ReportMetric(float64(s.resleep), "resleep-ticks")
	}
}

// -----------------------------------------------------------------------------
// The scenes of the matrix
// -----------------------------------------------------------------------------

// benchSpawnSparse spawns n dynamic circles on a grid, 8 m apart, all with the same velocity:
// they stay awake, each leaves its broadphase box every few ticks, and no two ever meet however
// long the benchmark runs. 0 touching pairs, n awake.
func benchSpawnSparse(s *benchShard, n int) {
	const spacing = 8.0

	cols := int(math.Ceil(math.Sqrt(float64(n))))

	for i := range n {
		pos := vec(float64(i%cols)*spacing, float64(i/cols)*spacing)
		s.spawn(pos, vec(0.3, 0.2), body(physics.BodyTypeDynamic, circle(0.5)))
	}
}

// benchSpawnPile spawns n one-metre boxes at rest on a ground, in units of a hundred: a pyramid
// eight boxes wide (36 boxes, each above the ground row resting on two), six stacks of ten and
// one of four. Neighbours in a row do not touch, so every pair is a box on what carries it: 128
// touching pairs to a hundred boxes.
func benchSpawnPile(s *benchShard, n int, sleepingAllowed bool) {
	const (
		unitWidth   = 24.0
		pyramidBase = 8
		rowPitch    = 1.05
		stackPitch  = 1.5
	)

	units := (n + 99) / 100
	halfWidth := float64(units)*unitWidth/2 + 4
	s.spawn(vec(halfWidth-4, -1), physics.Vec2{}, ground(halfWidth))

	left := n
	place := func(x, y float64) {
		if left == 0 {
			return
		}

		pb := body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.6))
		pb.SleepingAllowed = sleepingAllowed
		s.spawn(vec(x, y), physics.Vec2{}, pb)

		left--
	}

	for u := range units {
		x0 := float64(u) * unitWidth

		for row := range pyramidBase {
			for i := range pyramidBase - row {
				place(x0+(float64(i)+float64(row)/2)*rowPitch, 0.5+float64(row))
			}
		}

		for stack := range 7 {
			height := 10
			if stack == 6 {
				height = 4
			}

			for level := range height {
				place(x0+10+float64(stack)*stackPitch, 0.5+float64(level))
			}
		}
	}
}

// benchScene builds one scene of the matrix with n moving bodies, settles it and marks it.
func benchScene(b *testing.B, kind string, n int) *benchShard {
	b.Helper()

	gravity := physics.Vec2{Y: -10}
	if kind == benchSparse {
		gravity = physics.Vec2{}
	}

	s := benchNewShard(b, physics.Module(physics.Config{Gravity: gravity}))

	switch kind {
	case benchSparse:
		benchSpawnSparse(s, n)
		s.tickN(benchWarmupTicks)
	case benchPile:
		benchSpawnPile(s, n, false)
		s.tickN(benchSettleTicks)
	case benchPileAsleep:
		benchSpawnPile(s, n, true)
		s.tickN(benchSettleTicks)

		for s.awakeBodies() != 0 {
			if s.shard.TickNum() == benchSettleCap {
				b.Fatalf("%d boxes of the pile are still awake after %d ticks", s.awakeBodies(), benchSettleCap)
			}

			s.tick()
		}
	default:
		b.Fatalf("unknown scene %q", kind)
	}

	if kind != benchSparse {
		if top := s.fastest(); top > benchRestSpeed {
			b.Fatalf("the pile has not settled: its fastest box moves at %v m/s", top)
		}
	}

	s.mark()

	if len(s.moving) != n {
		b.Fatalf("the scene has %d moving bodies, want %d", len(s.moving), n)
	}

	return s
}

// benchMatrix runs one benchmark on every scene of the matrix.
func benchMatrix(b *testing.B, run func(b *testing.B, s *benchShard)) {
	for _, n := range []int{200, 2000} {
		b.Run(fmt.Sprintf("bodies=%d", n), func(b *testing.B) {
			for _, kind := range []string{benchSparse, benchPile, benchPileAsleep} {
				b.Run(kind, func(b *testing.B) {
					run(b, benchScene(b, kind, n))
				})
			}
		})
	}
}

// BenchmarkTick is a tick like most: no rebuild. One operation is one whole shard tick, in which
// the step finds nothing to apply, steps Box2D, compares the touching pairs with ActiveContacts
// and writes back the bodies that moved.
func BenchmarkTick(b *testing.B) {
	benchMatrix(b, func(b *testing.B, s *benchShard) {
		for b.Loop() {
			s.tick()
		}

		s.requireSettled("after the timed ticks")
		s.report(false)
	})
}

// BenchmarkRebuildCall is the rebuild alone. Inside the timer: dropping a Box2D world that has
// been stepped and building a new one from the tables, with no step. Outside it: the rewind
// before every operation, as in BenchmarkRebuildTick, and the tick the rebuild is called from, in
// which nothing else runs.
//
// The rewind is what makes the number the cost of a rebuild a running shard meets. A rebuild
// allocates a whole Box2D world, and rebuilds timed back to back mostly measure the garbage
// collector keeping up with the last one.
func BenchmarkRebuildCall(b *testing.B) {
	benchMatrix(b, func(b *testing.B, s *benchShard) {
		live := 0

		for b.Loop() {
			b.StopTimer()
			s.rewind()
			s.query(func(q physics.Query) {
				b.StartTimer()
				physics.Rebuild(q)
				b.StopTimer()

				_, live = physics.TrackedCount(q)
			})
			b.StartTimer()
		}

		if live != s.spawned {
			b.Fatalf("the rebuilt world has %d bodies, the scene %d", live, s.spawned)
		}

		s.requireSettled("after the timed rebuilds")
		s.report(true)
	})
}

// BenchmarkRebuildTick is the tick a rebuild happens in. Inside the timer: the invalidation of
// the shard's resources, which drops a Box2D world that has been stepped, and one whole shard
// tick, whose step builds the new world, works out which sleeping pairs it has to keep track of,
// and steps. Outside it: a rewind before every operation, which puts back the settled state and
// ticks until the new world is warm. Without it an awake pile, which every rebuild moves by a
// fraction of a millimetre, would lean a little more with every operation.
func BenchmarkRebuildTick(b *testing.B) {
	benchMatrix(b, func(b *testing.B, s *benchShard) {
		for b.Loop() {
			b.StopTimer()
			s.rewind()
			b.StartTimer()

			s.shard.InvalidateResources()
			s.tick()
		}

		if pairs := s.touching(); pairs != s.pairs {
			b.Fatalf("the rebuild tick left %d touching pairs, there were %d before it", pairs, s.pairs)
		}

		s.rewind()
		s.requireSettled("after the timed rebuild ticks")
		s.report(true)
	})
}

// benchInterval600 times benchInterval consecutive ticks from the settled state. Every operation
// starts with a rewind, outside the timer, so the two benchmarks that use it start each of their
// operations from the same tables and the same Box2D world, and differ in one call: with
// invalidate set, the shard's resources are invalidated once, inside the timer, before the first
// tick.
func benchInterval600(b *testing.B, invalidate bool) {
	benchMatrix(b, func(b *testing.B, s *benchShard) {
		for b.Loop() {
			b.StopTimer()
			s.rewind()
			b.StartTimer()

			if invalidate {
				s.shard.InvalidateResources()
			}

			s.tickN(benchInterval)
		}

		s.requireSettled("after the timed interval")
		s.report(invalidate)
	})
}

// BenchmarkAmortised600 is what a game pays for a host that invalidates every 600 ticks: one
// operation is one invalidation followed by 600 ticks, the first of which rebuilds. Next to
// BenchmarkSteady600 it gives the overhead of the invalidation over the interval: the rebuild
// itself, and whatever the ticks after it cost more in a world built cold.
func BenchmarkAmortised600(b *testing.B) {
	benchInterval600(b, true)
}

// BenchmarkSteady600 is the same 600 ticks from the same state with no invalidation.
func BenchmarkSteady600(b *testing.B) {
	benchInterval600(b, false)
}

// -----------------------------------------------------------------------------
// The plugin's benchmarks
// -----------------------------------------------------------------------------

// benchStepScene is the plugin's step benchmark: n circles dropped in a grid onto a floor, timed
// from ten ticks in. One operation is one shard tick.
//
// The scene is not at rest while it is timed: the circles fall for up to five seconds, land,
// pile up and fall asleep, so the time of an operation depends on how many of them the benchmark
// runs. It is kept as it was, to be read against the plugin's numbers. BenchmarkTick is the
// measurement of a tick that does not change with the length of the run. "pairs" and "awake" are
// taken when the timer starts, when everything is still in the air.
func benchStepScene(b *testing.B, n, workers int) {
	b.Helper()

	s := benchNewShard(b, physics.Module(physics.Config{Gravity: vec(0, -10), Workers: workers}))

	floor := withFilter(withFriction(box(200, 1), 0.5), 0xFFFF, 0xFFFF, 0)
	floor.Density = 0
	s.spawn(vec(0, -5), physics.Vec2{}, body(physics.BodyTypeStatic, floor))

	ball := withFilter(withRestitution(circle(0.5), 0.2), 0xFFFF, 0xFFFF, 0)
	cols := int(math.Ceil(math.Sqrt(float64(n))))

	for i := range n {
		pos := vec(float64(i%cols)*2-float64(cols), float64(i/cols)*2+5)
		s.spawn(pos, physics.Vec2{}, body(physics.BodyTypeDynamic, ball))
	}

	s.tickN(10)
	s.observe()

	for b.Loop() {
		s.tick()
	}

	s.report(false)
}

// BenchmarkStep is N dynamic circles falling onto a static floor: broadphase, narrowphase and
// solver throughput per tick.
func BenchmarkStep(b *testing.B) {
	for _, n := range []int{100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			benchStepScene(b, n, 0)
		})
	}
}

// BenchmarkStepWorkers is BenchmarkStep with as many Box2D workers as the process has cores, at
// the sizes where a step has enough to share out.
func BenchmarkStepWorkers(b *testing.B) {
	for _, n := range []int{1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			benchStepScene(b, n, runtime.NumCPU())
		})
	}
}

// benchQueryScene is the scene of the plugin's query benchmarks: n static circles of radius 1 in
// a grid 3 m apart, stepped twice.
func benchQueryScene(b *testing.B, n int) *benchShard {
	b.Helper()

	s := benchNewShard(b, physics.Module(physics.Config{}))

	shape := withFilter(circle(1), 0xFFFF, 0xFFFF, 0)
	shape.Density = 0

	const spacing = 3.0

	cols := int(math.Ceil(math.Sqrt(float64(n))))
	origin := float64(cols) * spacing / 2

	for i := range n {
		pos := vec(float64(i%cols)*spacing-origin, float64(i/cols)*spacing-origin)
		s.spawn(pos, physics.Vec2{}, body(physics.BodyTypeStatic, shape))
	}

	s.tickN(2)
	s.observe()

	return s
}

// benchQuery runs one query benchmark at the plugin's scene sizes. The timed loop runs inside a
// system, which is the only place a physics.Query can be used.
func benchQuery(b *testing.B, ask func(q physics.Query, filter *physics.QueryFilter)) {
	for _, n := range []int{100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("Bodies_%d", n), func(b *testing.B) {
			s := benchQueryScene(b, n)
			filter := physics.QueryFilter{CategoryBits: 0xFFFF, MaskBits: 0xFFFF}

			s.query(func(q physics.Query) {
				for b.Loop() {
					ask(q, &filter)
				}
			})

			s.report(false)
		})
	}
}

// BenchmarkRaycast is one ray across the whole grid.
func BenchmarkRaycast(b *testing.B) {
	benchQuery(b, func(q physics.Query, filter *physics.QueryFilter) {
		q.Raycast(physics.RaycastRequest{Origin: vec(-500, 0), End: vec(500, 0), Filter: filter})
	})
}

// BenchmarkOverlapAABB is one 20 m box in the middle of the grid.
func BenchmarkOverlapAABB(b *testing.B) {
	benchQuery(b, func(q physics.Query, filter *physics.QueryFilter) {
		q.OverlapAABB(physics.AABBOverlapRequest{Min: vec(-10, -10), Max: vec(10, 10), Filter: filter})
	})
}

// BenchmarkCircleSweep is one circle of radius 2 swept across the whole grid.
func BenchmarkCircleSweep(b *testing.B) {
	benchQuery(b, func(q physics.Query, filter *physics.QueryFilter) {
		q.CircleSweep(physics.CircleSweepRequest{Start: vec(-500, 0), End: vec(500, 0), Radius: 2, Filter: filter})
	})
}
