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
// cardinaltest harness the tests use runs every tick on two shards and compares them, which is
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
func benchNewShard(b *testing.B, tickRate int, mods ...cardinal.ModuleDef) *benchShard {
	b.Helper()

	s := &benchShard{b: b, ask: new(func(q physics.Query))}
	mods = append(mods, cardinal.Module("benchprobe", cardinal.System(benchProbe{ask: s.ask})))

	shard, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: tickRate}, mods...)
	if err != nil {
		b.Fatalf("NewShard: %v", err)
	}

	s.shard = shard
	// A Box2D world with workers owns goroutines until it is destroyed, and the shard has no
	// other way to let go of one.
	b.Cleanup(shard.InvalidateResources)

	return s
}

func (s *benchShard) spawn(pos, vel physics.Vec2, pb physics.PhysicsBody2D, more ...any) cardinal.Entity {
	s.b.Helper()

	components := append([]any{physics.Transform2D{Position: pos}, physics.Velocity2D{Linear: vel}, pb}, more...)

	e, err := s.shard.Spawn(cardinal.HostIdentity, components...)
	if err != nil {
		s.b.Fatalf("spawn: %v", err)
	}

	s.spawned++
	if pb.BodyType != physics.BodyTypeStatic {
		s.moving = append(s.moving, e)
	}

	return e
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

	s := benchNewShard(b, benchTickRate, physics.Module(physics.Config{Gravity: gravity}))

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
// The chase
// -----------------------------------------------------------------------------

// The scene of BenchmarkChaseTick200Mobs, after the benchmark of the same name in the game
// (rampage-backend, shards/gameplay/internal/enemies/systems/enemy_movement_bench_test.go).
const (
	benchChaseRate   = 20
	benchChaseMobs   = 200
	benchChaseRing   = 28.0
	benchChaseCentre = 32.0
	benchChaseSpeed  = 2.0

	// benchChaseWindow is the number of timed ticks between two resets of the chase: at two
	// metres a second and 20 Hz the ring closes by a tenth of a metre a tick, and is put back to
	// 28 m before it is narrower than 25.9 m.
	benchChaseWindow = 20

	// What the game's sweeps use: its bodies' radii, the skin it keeps to walls, the shortest
	// move it bothers with, and its collision categories.
	benchEnemyRadius   = 0.5
	benchPlayerRadius  = 0.6
	benchSkinWidth     = 0.25
	benchMinMove       = 0.0001
	benchCatObstacle   = uint64(1) << 2
	benchCatPlayer     = uint64(1) << 3
	benchCatEnemy      = uint64(1) << 4
	benchCatProjectile = uint64(1) << 5
	benchCatPickup     = uint64(1) << 6
)

// benchChaser marks a mob and benchTarget the player it chases.
type benchChaser struct {
	Speed float64
}

type benchTarget struct {
	Radius float64
}

// benchChase stands in for the game's enemy movement system. For every mob, every tick, it does
// the physics work that system does for a chaser on open ground, and writes the mob's velocity.
type benchChase struct {
	Physics    physics.Query
	Chasers    cardinal.Read[benchChaser]
	Targets    cardinal.Read[benchTarget]
	Transforms cardinal.Read[physics.Transform2D]
	Velocities cardinal.Write[physics.Velocity2D]
}

func (s benchChase) Run(tick cardinal.Tick) {
	var (
		target physics.Vec2
		found  bool
	)

	for e := range s.Targets.All() {
		if tr, ok := s.Transforms.Get(e); ok {
			target, found = tr.Position, true
		}
	}

	if !found {
		return
	}

	// The game's filter for walls: every category may see the cast, and it sees obstacles only.
	walls := physics.QueryFilter{CategoryBits: catAll, MaskBits: benchCatObstacle}
	dt := tick.Duration().Seconds()

	for e, mob := range s.Chasers.All() {
		tr, ok := s.Transforms.Get(e)
		if !ok {
			continue
		}

		linear := benchSteer(s.Physics, &walls, tr.Position, target, mob.Speed, dt)
		s.Velocities.Set(e, physics.Velocity2D{Linear: linear})
	}
}

// benchHeading returns the unit vector from pos to target and the distance between them.
func benchHeading(pos, target physics.Vec2) (physics.Vec2, float64) {
	dx, dy := target.X-pos.X, target.Y-pos.Y

	dist := math.Hypot(dx, dy)
	if dist < benchMinMove {
		return physics.Vec2{}, dist
	}

	return vec(dx/dist, dy/dist), dist
}

// benchSteer makes the two queries the game makes for a mob whose line to the player is clear,
// and returns the velocity that walks it straight at the player. Both are circle sweeps of the
// mob's radius less the skin, against walls only: one along the whole line to the player (the
// game's ObstacleBetween, which decides whether the mob may walk straight), and one along this
// tick's step (the first iteration of its SweepMoveWithRadius, which is the last when nothing is
// hit). A mob with a wall in the way stops here; the game would route around it.
func benchSteer(
	q physics.Query,
	walls *physics.QueryFilter,
	pos, target physics.Vec2,
	speed, dt float64,
) physics.Vec2 {
	dir, dist := benchHeading(pos, target)
	if dist < benchMinMove {
		return physics.Vec2{}
	}

	reach := dist + benchSkinWidth
	line := q.CircleSweep(physics.CircleSweepRequest{
		Start:       pos,
		End:         vec(pos.X+dir.X*reach, pos.Y+dir.Y*reach),
		Radius:      benchEnemyRadius - benchSkinWidth,
		MaxFraction: 1,
		Filter:      walls,
	})

	stride := speed*dt + benchSkinWidth
	step := q.CircleSweep(physics.CircleSweepRequest{
		Start:       pos,
		End:         vec(pos.X+dir.X*stride, pos.Y+dir.Y*stride),
		Radius:      benchEnemyRadius - benchSkinWidth,
		MaxFraction: 1,
		Filter:      walls,
	})

	if line.Hit || step.Hit {
		return physics.Vec2{}
	}

	return vec(dir.X*speed, dir.Y*speed)
}

// benchChaseScene is the scene of the chase and what the benchmark needs to put it back.
type benchChaseScene struct {
	*benchShard

	target physics.Vec2
	mobs   []cardinal.Entity
	starts []physics.Vec2
}

// benchNewChaseScene builds the chase: a player in the middle of a 64 m map and 200 mobs on a
// ring 28 m around it, top-down, so no gravity. The bodies are the game's: a mob is a kinematic
// sensor circle that players, projectiles and obstacles are tested against, and the player a
// kinematic solid circle. There are no walls: the game's benchmark runs on open ground. Mobs on
// the ring are 0.88 m apart and a metre wide, but sensors do not see each other, and none is
// within reach of the player: 0 touching pairs.
func benchNewChaseScene(b *testing.B) *benchChaseScene {
	b.Helper()

	game := cardinal.Module("benchgame",
		cardinal.Component[benchChaser](),
		cardinal.Component[benchTarget](),
		cardinal.System[benchChase](),
	)
	// The chase comes before the physics module: it decides how the mobs move this tick.
	c := &benchChaseScene{
		benchShard: benchNewShard(b, benchChaseRate, game, physics.Module(physics.Config{})),
		target:     vec(benchChaseCentre, benchChaseCentre),
	}

	playerShape := withFilter(circle(benchPlayerRadius),
		benchCatPlayer, benchCatEnemy|benchCatProjectile|benchCatObstacle|benchCatPickup, 0)
	player := body(physics.BodyTypeKinematic, playerShape)
	// A player is never still for long; this one stands in for one that is not.
	player.SleepingAllowed = false
	c.spawn(c.target, physics.Vec2{}, player, benchTarget{Radius: benchPlayerRadius})

	mobShape := withFilter(withFriction(asSensor(circle(benchEnemyRadius)), 0),
		benchCatEnemy, benchCatPlayer|benchCatProjectile|benchCatObstacle, 0)

	for i := range benchChaseMobs {
		angle := 2 * math.Pi * float64(i) / benchChaseMobs
		start := vec(c.target.X+benchChaseRing*math.Cos(angle), c.target.Y+benchChaseRing*math.Sin(angle))
		mob := c.spawn(start, physics.Vec2{}, body(physics.BodyTypeKinematic, mobShape),
			benchChaser{Speed: benchChaseSpeed})

		c.mobs = append(c.mobs, mob)
		c.starts = append(c.starts, start)
	}

	c.reset()
	c.observe()

	return c
}

// reset puts every mob back on the ring, as a host edit between two ticks, and runs the tick
// whose step moves the bodies there. That tick is not one the benchmark times: 200 teleports are
// not part of a chase.
func (c *benchChaseScene) reset() {
	c.b.Helper()

	for i, mob := range c.mobs {
		if err := cardinal.Set(c.shard, mob, physics.Transform2D{Position: c.starts[i]}); err != nil {
			c.b.Fatalf("reset: %v", err)
		}
	}

	c.tick()
}

// edits returns how many mobs the chase system will give a velocity that differs from the one in
// the table, which is the number of bodies the next step has an edit to apply to.
func (c *benchChaseScene) edits() int {
	edits := 0

	for _, mob := range c.mobs {
		tr, _ := cardinal.Get[physics.Transform2D](c.shard, mob)
		vel, _ := cardinal.Get[physics.Velocity2D](c.shard, mob)

		dir, _ := benchHeading(tr.Position, c.target)
		if vel.Linear != vec(dir.X*benchChaseSpeed, dir.Y*benchChaseSpeed) {
			edits++
		}
	}

	return edits
}

// BenchmarkChaseTick200Mobs is one whole shard tick of 200 mobs chasing a player at 20 Hz: the
// chase system (for each mob two circle sweeps and a velocity write), then the physics step
// (apply the velocities that changed, step 201 kinematic bodies, look for touching pairs and
// sensor overlaps, write 200 poses back), then the commit. "vel-edits" is the number of mobs
// whose velocity the chase system changes in a tick.
//
// The mobs walk, so every 20 ticks the timer stops while they are put back on the ring.
//
// It has the shape of the game's benchmark of the same name and is not that benchmark. What the
// game's does that this does not:
//
//   - It times its movement system only, called once per mob. It does not tick the shard, step
//     physics or commit; this times all of that, and so is not comparable with it number for
//     number.
//   - Its Box2D world is empty: its mobs have no shapes and it has no walls, so its two sweeps
//     per mob cross an empty tree. Here they cross a tree of 201 bodies, none of which the wall
//     filter lets through.
//   - Around the two sweeps, per mob, it reads about fifteen game components (stats, buffs,
//     stuns, cast locks, room binding, path follower, avoidance), picks a target among the
//     players, samples the flow field, sweeps the navigation grid twice, composes a separation
//     force, turns the mob's facing, and runs three stuck detectors.
//   - It moves the mob itself: it writes the new Transform2D, the velocity that step amounts to,
//     and its stuck state. This writes Velocity2D and lets the step move the body.
//   - It puts every mob back on the ring before every operation, inside its timer, so its line
//     sweep is always 28 m long. Here it is between 27.9 and 26 m, and putting the mobs back is
//     not timed.
//
// That the game makes exactly two sweeps per mob in this scene, and that its navigation grid
// reports the line clear, is from reading its code: the benchmark was not run.
func BenchmarkChaseTick200Mobs(b *testing.B) {
	c := benchNewChaseScene(b)
	left := benchChaseWindow

	for b.Loop() {
		if left == 0 {
			b.StopTimer()
			c.reset()
			b.StartTimer()

			left = benchChaseWindow
		}

		c.tick()

		left--
	}

	c.requireSettled("after the timed ticks")
	c.reset()

	edits := c.edits()

	c.report(false)
	b.ReportMetric(float64(edits), "vel-edits")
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

	s := benchNewShard(b, benchTickRate, physics.Module(physics.Config{Gravity: vec(0, -10), Workers: workers}))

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

	s := benchNewShard(b, benchTickRate, physics.Module(physics.Config{}))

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
