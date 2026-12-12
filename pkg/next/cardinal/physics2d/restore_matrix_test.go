package physics2d_test

import (
	"encoding/binary"
	"hash"
	"hash/fnv"
	"math"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The restore matrix. The module's promise is that a recovery cannot be seen: a shard restored
// from a snapshot computes exactly what the shard that took the snapshot went on to compute. It
// can only be kept because the live shard drops its Box2D world on every tick it snapshots, so
// that both go on from a world built from the tables alone.
//
// The scene is busy on purpose: stacks and a pyramid at rest, loose bodies of every shape, a
// kinematic paddle that ploughs through them, a manual sensor the driver carries about, a static
// sensor band, and a driver that spawns and destroys debris, blows things apart, teleports,
// edits materials and shapes, and puts bodies to sleep. Every run is a function of its seed.

// The owners sort the scene's entities into groups the driver can list from state alone, so a
// shard loaded from a view needs nothing from the run that made the view.
const (
	matrixStack  cardinal.Identity = "p:stack"
	matrixLoose  cardinal.Identity = "p:loose"
	matrixDebris cardinal.Identity = "p:debris"
	matrixPaddle cardinal.Identity = "p:paddle"
	matrixZone   cardinal.Identity = "p:zone"
	matrixWorld  cardinal.Identity = "host"
)

const (
	matrixHalfWidth = 30.0
	matrixMaxDebris = 24
)

// probedBefore and probedAfter hold a hash of what a fixed battery of physics queries returned
// before and after the step of the last tick. They are singletons, so what a query returns is in
// the shard's digest.
type probedBefore struct{ Hash uint64 }

type probedAfter struct{ Hash uint64 }

type probeBeforeStep struct {
	Physics physics.Query
	Out     cardinal.WriteSingleton[probedBefore]
	// GatherAlways makes every step list the touching pairs, taking away the step's shortcut.
	GatherAlways bool
}

func (p probeBeforeStep) Run(cardinal.Tick) {
	p.Out.Set(probedBefore{Hash: matrixProbe(p.Physics)})

	if p.GatherAlways {
		physics.ForceContactGather(p.Physics)
	}
}

type probeAfterStep struct {
	Physics physics.Query
	Out     cardinal.WriteSingleton[probedAfter]
}

func (p probeAfterStep) Run(cardinal.Tick) { p.Out.Set(probedAfter{Hash: matrixProbe(p.Physics)}) }

type bitHash struct{ h hash.Hash64 }

func newBitHash() bitHash { return bitHash{h: fnv.New64a()} }

func (b bitHash) u64(v uint64) {
	var buf [8]byte

	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = b.h.Write(buf[:])
}

func (b bitHash) f64(v float64) { b.u64(math.Float64bits(v)) }

func (b bitHash) flag(v bool) {
	if v {
		b.u64(1)
	} else {
		b.u64(0)
	}
}

func (b bitHash) vec(v physics.Vec2) {
	b.f64(v.X)
	b.f64(v.Y)
}

func (b bitHash) cast(hit bool, e cardinal.Entity, shape int, point, normal physics.Vec2, fraction float64) {
	b.flag(hit)
	b.u64(uint64(e))
	b.u64(uint64(shape))
	b.vec(point)
	b.vec(normal)
	b.f64(fraction)
}

// matrixProbe runs the query battery and hashes every bit of every result.
func matrixProbe(q physics.Query) uint64 {
	b := newBitHash()
	sensors := &physics.QueryFilter{CategoryBits: catAll, MaskBits: maskAll, IncludeSensors: true}

	for i := range 8 {
		x := -28 + 8*float64(i)
		r := q.Raycast(physics.RaycastRequest{Origin: vec(x, 20), End: vec(x, -2)})
		b.cast(r.Hit, r.Entity, r.Shape, r.Point, r.Normal, r.Fraction)
	}

	for _, y := range []float64{0.5, 1.5, 3, 6} {
		r := q.Raycast(physics.RaycastRequest{Origin: vec(-29, y), End: vec(29, y), Filter: sensors})
		b.cast(r.Hit, r.Entity, r.Shape, r.Point, r.Normal, r.Fraction)
	}

	boxes := []physics.AABBOverlapRequest{
		{Min: vec(-10, 0), Max: vec(10, 8)},
		{Min: vec(-30, 5.5), Max: vec(30, 6.5), Filter: sensors},
		{Min: vec(-30, 0), Max: vec(30, 30), Filter: sensors},
	}
	for _, req := range boxes {
		hits := q.OverlapAABB(req)
		b.u64(uint64(len(hits)))

		for _, hit := range hits {
			b.u64(uint64(hit.Entity))
			b.u64(uint64(hit.Shape))
		}
	}

	sweeps := []physics.CircleSweepRequest{
		{Start: vec(-29, 2.5), End: vec(29, 2.5), Radius: 0.5},
		{Start: vec(0, 18), End: vec(0, 0), Radius: 0.75, Filter: sensors},
		{Start: vec(-20, 12), End: vec(20, 1), Radius: 0.25, MaxFraction: 0.8},
	}
	for _, req := range sweeps {
		r := q.CircleSweep(req)
		b.cast(r.Hit, r.Entity, r.Shape, r.Point, r.Normal, r.Fraction)
	}

	return b.h.Sum64()
}

// matrixRNG is splitmix64 seeded from the run's seed, the tick and what the draw is for: the
// driver keeps nothing between ticks.
type matrixRNG struct{ state uint64 }

func matrixDraw(seed uint64, tick cardinal.TickNum, salt uint64) *matrixRNG {
	return &matrixRNG{state: seed ^ uint64(tick)*0x9E3779B97F4A7C15 ^ salt*0xD1B54A32D192ED03}
}

func (r *matrixRNG) next() uint64 {
	r.state += 0x9E3779B97F4A7C15
	z := r.state
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB

	return z ^ (z >> 31)
}

func (r *matrixRNG) between(lo, hi float64) float64 {
	return lo + (hi-lo)*float64(r.next()>>11)/(1<<53)
}

func (r *matrixRNG) pick(n int) int {
	return int(r.next() % uint64(n))
}

func matrixShape(kind int) physics.ColliderShape {
	switch kind % 4 {
	case 0:
		return circle(0.4)
	case 1:
		return capsule(vec(-0.3, 0), vec(0.3, 0), 0.25)
	case 2:
		return polygon(vec(-0.5, -0.4), vec(0.5, -0.4), vec(0, 0.5))
	default:
		return box(0.45, 0.3)
	}
}

type matrixConfig struct {
	seed     uint64
	every    int // the live run drops its Box2D world after every tick that divides by this; 0 never
	tickRate int
	workers  int
	// quiet runs the scene with a driver that leaves it alone most of the time, so that its piles
	// fall asleep and rebuilds find them asleep.
	quiet bool
	// gatherAlways makes every step list the touching pairs instead of trusting Box2D to say when
	// the list could have changed. Nothing an observer sees may depend on it.
	gatherAlways bool
}

func newMatrixShard(t testing.TB, cfg matrixConfig) *cardinal.Shard {
	t.Helper()

	s, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: cfg.tickRate},
		cardinal.Module("before", cardinal.Singleton[probedBefore](),
			cardinal.System(probeBeforeStep{GatherAlways: cfg.gatherAlways})),
		physics.Module(physics.Config{Gravity: vec(0, -10), Workers: cfg.workers}),
		cardinal.Module("after", cardinal.Singleton[probedAfter](), cardinal.System[probeAfterStep]()),
	)
	require.NoError(t, err)

	return s
}

func matrixSpawn(
	t testing.TB, s *cardinal.Shard, owner cardinal.Identity, at, v physics.Vec2, pb physics.PhysicsBody2D,
) cardinal.Entity {
	t.Helper()

	e, err := s.Spawn(owner, physics.Transform2D{Position: at}, physics.Velocity2D{Linear: v}, pb)
	require.NoError(t, err)

	return e
}

func buildMatrixScene(t testing.TB, s *cardinal.Shard, cfg matrixConfig) {
	t.Helper()

	seed := cfg.seed

	// The paddle ploughs through the stacks in the busy scene. In the quiet one it creeps along
	// between two of them and touches nothing.
	paddle := vec(3, 0)
	if cfg.quiet {
		paddle = vec(0.25, 0)
	}

	static := func(x, y float64, shape physics.ColliderShape) {
		matrixSpawn(t, s, matrixWorld, vec(x, y), vec(0, 0), body(physics.BodyTypeStatic, shape))
	}
	static(0, -0.5, box(matrixHalfWidth, 0.5))
	static(-matrixHalfWidth, 15, box(0.5, 15))
	static(matrixHalfWidth, 15, box(0.5, 15))
	static(0, 6, asSensor(box(matrixHalfWidth, 0.5)))

	for _, x := range []float64{-18, -8, 8, 18} {
		for level := range 6 {
			matrixSpawn(t, s, matrixStack, vec(x, 0.5+float64(level)), vec(0, 0),
				body(physics.BodyTypeDynamic, box(0.5, 0.5)))
		}
	}

	const base = 5
	for row := range base {
		for col := range base - row {
			x := (float64(col) - float64(base-row-1)/2) * 1.05
			matrixSpawn(t, s, matrixStack, vec(x, 0.5+float64(row)), vec(0, 0),
				body(physics.BodyTypeDynamic, box(0.5, 0.5)))
		}
	}

	matrixSpawn(t, s, matrixPaddle, vec(-13, 3), paddle, body(physics.BodyTypeKinematic, box(2, 0.25)))
	matrixSpawn(t, s, matrixZone, vec(0, 2), vec(0, 0), body(physics.BodyTypeManual, asSensor(circle(1.5))))

	r := matrixDraw(seed, 0, 1)
	for i := range 12 {
		at := vec(r.between(-25, 25), r.between(8, 14))
		v := vec(r.between(-4, 4), r.between(-2, 2))
		matrixSpawn(t, s, matrixLoose, at, v, body(physics.BodyTypeDynamic, matrixShape(i)))
	}
}

func matrixOwned(s *cardinal.Shard, owner cardinal.Identity) []cardinal.Entity {
	return slices.Collect(s.OwnedBy(owner))
}

func matrixEdit[T any](t testing.TB, s *cardinal.Shard, e cardinal.Entity, edit func(*T)) {
	t.Helper()

	v, ok := cardinal.Get[T](s, e)
	require.True(t, ok)
	edit(&v)
	require.NoError(t, cardinal.Set(s, e, v))
}

// driveQuiet is the driver of the quiet scene. It leaves the scene alone for long enough that the
// piles fall asleep, and then does to them the things a rebuild must not get wrong: it fires a
// bullet at a stack, pulls a box out of one, edits a body on the tick after a rebuild boundary
// (every interval the matrix uses divides 100), and asks a body to sleep.
func driveQuiet(t testing.TB, s *cardinal.Shard, seed uint64, tick cardinal.TickNum) {
	t.Helper()

	if tick%90 == 45 {
		r := matrixDraw(seed, tick, 2)
		target := []float64{-18, -8, 0, 8, 18}[r.pick(5)]
		matrixSpawn(t, s, matrixDebris, vec(target-5, r.between(0.6, 4)), vec(r.between(10, 20), 2),
			body(physics.BodyTypeDynamic, withDensity(matrixShape(r.pick(4)), 3)))

		if debris := matrixOwned(s, matrixDebris); len(debris) > 6 {
			s.Destroy(debris[0])
		}
	}

	if tick%260 == 130 {
		r := matrixDraw(seed, tick, 9)
		if stack := matrixOwned(s, matrixStack); len(stack) > 20 {
			s.Destroy(stack[r.pick(len(stack))])
		}
	}

	movers := append(matrixOwned(s, matrixStack), matrixOwned(s, matrixLoose)...)
	movers = append(movers, matrixOwned(s, matrixDebris)...)

	if tick%45 == 0 {
		r := matrixDraw(seed, tick, 3)
		for _, zone := range matrixOwned(s, matrixZone) {
			at := vec(r.between(-20, 20), r.between(1, 5))

			matrixEdit(t, s, zone, func(tr *physics.Transform2D) { tr.Position = at })
		}
	}

	if tick%100 == 1 {
		r := matrixDraw(seed, tick, 5)
		e := movers[r.pick(len(movers))]

		switch r.pick(4) {
		case 0:
			matrixEdit(t, s, e, func(tr *physics.Transform2D) { tr.Position.Y += 0.4 })
		case 1:
			matrixEdit(t, s, e, func(pb *physics.PhysicsBody2D) { pb.GravityScale = 1.5 })
		case 2:
			matrixEdit(t, s, e, func(pb *physics.PhysicsBody2D) {
				shapes := slices.Collect(pb.Shapes.Values())
				shapes[0].Friction = 0.2
				pb.Shapes = cardinal.ListOf(shapes...)
			})
		default:
			matrixEdit(t, s, e, func(v *physics.Velocity2D) { v.Linear.Y += 3 })
		}
	}

	if tick%173 == 0 {
		r := matrixDraw(seed, tick, 8)
		matrixEdit(t, s, movers[r.pick(len(movers))], func(pb *physics.PhysicsBody2D) { pb.Awake = false })
	}
}

// driveMatrix makes the host edits of one tick, before the tick runs. What it does depends on
// the seed, the tick number and the shard's state, and on nothing else.
func driveMatrix(t testing.TB, s *cardinal.Shard, cfg matrixConfig, tick cardinal.TickNum) {
	t.Helper()

	seed := cfg.seed

	if cfg.quiet {
		driveQuiet(t, s, seed, tick)
		return
	}

	if tick%7 == 0 {
		r := matrixDraw(seed, tick, 2)
		at := vec(r.between(-25, 25), r.between(10, 16))
		v := vec(r.between(-6, 6), r.between(-8, 0))
		matrixSpawn(t, s, matrixDebris, at, v, body(physics.BodyTypeDynamic, matrixShape(r.pick(4))))

		if debris := matrixOwned(s, matrixDebris); len(debris) > matrixMaxDebris {
			s.Destroy(debris[0])
		}
	}

	// Listed after the debris turnover, so that nothing below edits an entity it destroyed.
	movers := append(matrixOwned(s, matrixStack), matrixOwned(s, matrixLoose)...)
	movers = append(movers, matrixOwned(s, matrixDebris)...)

	if tick%5 == 0 {
		// The manual sensor follows a path the driver computes: nothing but the game moves it.
		r := matrixDraw(seed, tick/5, 3)
		for _, zone := range matrixOwned(s, matrixZone) {
			at := vec(r.between(-20, 20), r.between(1, 5))

			matrixEdit(t, s, zone, func(tr *physics.Transform2D) { tr.Position = at })
		}
	}

	if tick%97 == 0 {
		r := matrixDraw(seed, tick, 4)
		centre := vec(r.between(-20, 20), r.between(0, 4))

		for _, e := range movers {
			tr, _ := cardinal.Get[physics.Transform2D](s, e)
			dx, dy := tr.Position.X-centre.X, tr.Position.Y-centre.Y

			// Every product is rounded before it is added to: left to itself the compiler fuses a
			// multiply and an add on arm64 and not on amd64, and the driver would then feed the two
			// architectures different scenes. Game code has the same trap; see cardinal/vet.
			if d2 := float64(dx*dx) + float64(dy*dy); d2 < 64 {
				push := 12 / (1 + d2)
				kickX, kickY := float64(dx*push), float64(dy*push)

				matrixEdit(t, s, e, func(v *physics.Velocity2D) {
					v.Linear.X += kickX
					v.Linear.Y += kickY + 4
				})
			}
		}
	}

	if tick%211 == 0 {
		r := matrixDraw(seed, tick, 5)
		at := vec(r.between(-25, 25), r.between(2, 14))
		matrixEdit(t, s, movers[r.pick(len(movers))], func(tr *physics.Transform2D) {
			tr.Position = at
			tr.Rotation = r.between(-3, 3)
		})
	}

	if tick%149 == 0 {
		r := matrixDraw(seed, tick, 6)
		friction := r.between(0, 1)
		matrixEdit(t, s, movers[r.pick(len(movers))], func(pb *physics.PhysicsBody2D) {
			shapes := slices.Collect(pb.Shapes.Values())
			shapes[0].Friction = friction
			pb.Shapes = cardinal.ListOf(shapes...)
		})
	}

	if tick%307 == 0 {
		r := matrixDraw(seed, tick, 7)
		kind := r.pick(4)
		matrixEdit(t, s, movers[r.pick(len(movers))], func(pb *physics.PhysicsBody2D) {
			pb.Shapes = cardinal.ListOf(matrixShape(kind), atOffset(circle(0.2), 0.5, 0))
		})
	}

	if tick%173 == 0 {
		r := matrixDraw(seed, tick, 8)
		matrixEdit(t, s, movers[r.pick(len(movers))], func(pb *physics.PhysicsBody2D) { pb.Awake = false })
	}

	if tick%200 == 0 {
		for _, paddle := range matrixOwned(s, matrixPaddle) {
			matrixEdit(t, s, paddle, func(v *physics.Velocity2D) { v.Linear.X = -v.Linear.X })
		}
	}
}

// matrixRecord is everything a tick lets an observer see.
type matrixRecord struct {
	Tick    cardinal.TickNum
	Digest  uint64
	Signals uint64
	Counts  [4]int
	Before  uint64
	After   uint64
}

func hashContact(b bitHash, c physics.Contact) {
	b.u64(uint64(c.EntityA))
	b.u64(uint64(c.ShapeA))
	b.u64(uint64(c.EntityB))
	b.u64(uint64(c.ShapeB))
	b.flag(c.SensorA)
	b.flag(c.SensorB)
	b.u64(c.FilterA.CategoryBits)
	b.u64(c.FilterA.MaskBits)
	b.u64(uint64(c.FilterA.GroupIndex))
	b.u64(c.FilterB.CategoryBits)
	b.u64(c.FilterB.MaskBits)
	b.u64(uint64(c.FilterB.GroupIndex))
	b.vec(c.Normal)
	b.vec(c.Point)
	b.flag(c.HasPoint)
}

func recordMatrixTick(t testing.TB, s *cardinal.Shard, res cardinal.TickResult) matrixRecord {
	t.Helper()

	rec := matrixRecord{Tick: res.Tick, Digest: res.Digest}
	b := newBitHash()

	begins := cardinal.SignalsOf[physics.ContactBegin](s)
	ends := cardinal.SignalsOf[physics.ContactEnd](s)
	enters := cardinal.SignalsOf[physics.TriggerBegin](s)
	leaves := cardinal.SignalsOf[physics.TriggerEnd](s)
	rec.Counts = [4]int{len(begins), len(ends), len(enters), len(leaves)}

	for _, c := range begins {
		hashContact(b, c.Contact)
	}

	b.u64(^uint64(0))

	for _, c := range ends {
		hashContact(b, c.Contact)
	}

	b.u64(^uint64(0))

	for _, c := range enters {
		hashContact(b, c.Contact)
	}

	b.u64(^uint64(0))

	for _, c := range leaves {
		hashContact(b, c.Contact)
	}

	rec.Signals = b.h.Sum64()

	before, _ := cardinal.GetSingleton[probedBefore](s)
	after, _ := cardinal.GetSingleton[probedAfter](s)
	rec.Before, rec.After = before.Hash, after.Hash

	return rec
}

// runMatrix ticks s up to and including tick `to` and returns one record per tick. atBoundary is
// called after each tick, once the live run's invalidation for it has happened.
func runMatrix(
	t testing.TB, s *cardinal.Shard, cfg matrixConfig, to cardinal.TickNum, atBoundary func(cardinal.TickNum),
) []matrixRecord {
	t.Helper()

	var records []matrixRecord

	for n := s.TickNum() + 1; n <= to; n++ {
		driveMatrix(t, s, cfg, n)

		res, err := s.Tick(cardinal.TickInput{})
		require.NoError(t, err)
		require.Equal(t, n, res.Tick)

		records = append(records, recordMatrixTick(t, s, res))

		if cfg.every > 0 && n%cardinal.TickNum(cfg.every) == 0 {
			s.InvalidateResources()
		}

		if atBoundary != nil {
			atBoundary(n)
		}
	}

	return records
}

// firstDifference returns the index of the first record that differs, or -1.
func firstDifference(want, got []matrixRecord) int {
	for i := range min(len(want), len(got)) {
		if want[i] != got[i] {
			return i
		}
	}

	if len(want) != len(got) {
		return min(len(want), len(got))
	}

	return -1
}

func requireSameRecords(t testing.TB, want, got []matrixRecord, what string) {
	t.Helper()

	i := firstDifference(want, got)
	if i < 0 {
		return
	}

	if i >= len(want) || i >= len(got) {
		require.Failf(t, "runs differ in length", "%s: %d ticks against %d", what, len(want), len(got))
	}

	require.Failf(t, "runs differ", "%s: first difference at tick %d\nwant %+v\ngot  %+v",
		what, want[i].Tick, want[i], got[i])
}

// touchingBodies lists the dynamic bodies in a touching pair of solid shapes that are awake, and
// the ones that are asleep. The first are the bodies whose solver state a rebuild throws away; the
// second are the ones a rebuild has to leave asleep and still keep track of.
func touchingBodies(s *cardinal.Shard) ([]cardinal.Entity, []cardinal.Entity) {
	contacts, _ := cardinal.GetSingleton[physics.ActiveContacts](s)

	var entities []cardinal.Entity

	for _, p := range contacts.Pairs.All() {
		if !p.Trigger() {
			entities = append(entities, p.EntityA, p.EntityB)
		}
	}

	slices.Sort(entities)
	entities = slices.Compact(entities)

	var awake, asleep []cardinal.Entity

	for _, e := range entities {
		pb, ok := cardinal.Get[physics.PhysicsBody2D](s, e)
		if !ok || pb.BodyType != physics.BodyTypeDynamic {
			continue
		}

		if pb.Awake {
			awake = append(awake, e)
		} else {
			asleep = append(asleep, e)
		}
	}

	return awake, asleep
}

func awakeTouching(s *cardinal.Shard) int {
	awake, _ := touchingBodies(s)

	return len(awake)
}

func envInt(name string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}

	return fallback
}

// matrixTotals is what a matrix run saw, so that a run that compared nothing does not pass.
type matrixTotals struct {
	signals   [4]int
	restores  int
	compared  int
	rebuilds  int
	atRebuild int // awake touching bodies summed over the ticks the live run dropped its world at
	asleep    int // sleeping touching bodies summed over the same ticks
	woke      int // of those, the ones that were awake again before the next of those ticks
}

// restoreMatrix runs one seed: the live run with its world dropped every cfg.every ticks, and,
// from every one of those ticks, a run restored into a new shard from a view and a run restored
// in place from a checkpoint. Every restored run must match the live run tick for tick.
func restoreMatrix(t *testing.T, cfg matrixConfig, ticks, span cardinal.TickNum) matrixTotals {
	t.Helper()

	var totals matrixTotals

	type restored struct {
		from  cardinal.TickNum
		shard *cardinal.Shard
	}

	live := newMatrixShard(t, cfg)
	buildMatrixScene(t, live, cfg)

	var (
		loaded      []restored
		checkpoints []*cardinal.Checkpoint
		sleepers    []cardinal.Entity // asleep and touching at the last rebuild, and not seen awake since
	)

	records := runMatrix(t, live, cfg, ticks, func(n cardinal.TickNum) {
		// A sleeper that is destroyed is not counted as woken.
		sleepers = slices.DeleteFunc(sleepers, func(e cardinal.Entity) bool {
			pb, ok := cardinal.Get[physics.PhysicsBody2D](live, e)
			if ok && pb.Awake {
				totals.woke++
			}

			return !ok || pb.Awake
		})

		if n%cardinal.TickNum(cfg.every) != 0 || n == ticks {
			return
		}

		awake, asleep := touchingBodies(live)
		sleepers = asleep

		totals.rebuilds++
		totals.atRebuild += len(awake)
		totals.asleep += len(asleep)

		fresh := newMatrixShard(t, cfg)
		require.NoError(t, fresh.Load(live.View()))
		require.Equal(t, live.Digest(), fresh.Digest())

		loaded = append(loaded, restored{from: n, shard: fresh})
		checkpoints = append(checkpoints, live.Checkpoint())
	})

	for _, rec := range records {
		for i, n := range rec.Counts {
			totals.signals[i] += n
		}
	}

	// The last restore of each kind runs to the end of the live run; the others run a span.
	until := func(i int, from cardinal.TickNum) cardinal.TickNum {
		if i == 0 || i == len(loaded)-1 {
			return ticks
		}

		return min(from+span, ticks)
	}

	for i, r := range loaded {
		got := runMatrix(t, r.shard, cfg, until(i, r.from), nil)
		requireSameRecords(t, records[r.from:int(r.from)+len(got)], got,
			"loaded into a new shard at tick "+strconv.FormatUint(uint64(r.from), 10))

		totals.restores++
		totals.compared += len(got)
	}

	for i, cp := range checkpoints {
		require.NoError(t, live.Restore(cp))

		from := cp.Tick()
		got := runMatrix(t, live, cfg, until(i, from), nil)
		requireSameRecords(t, records[from:int(from)+len(got)], got,
			"restored in place at tick "+strconv.FormatUint(uint64(from), 10))

		totals.restores++
		totals.compared += len(got)
	}

	return totals
}

// TestRestoreMatrix is the restore-invisible test: for many seeds, at two snapshot intervals and
// two tick rates, a run restored at any tick the live run dropped its world at goes on exactly as
// the live run did: the same digest, the same signals and the same query results before and after
// the step, every tick.
//
// PHYSICS2D_MATRIX_SEEDS and PHYSICS2D_MATRIX_TICKS make it bigger.
func TestRestoreMatrix(t *testing.T) {
	t.Parallel()

	seeds := envInt("PHYSICS2D_MATRIX_SEEDS", 3)
	ticks := cardinal.TickNum(envInt("PHYSICS2D_MATRIX_TICKS", 600))

	cases := []struct {
		name     string
		every    int
		tickRate int
		workers  int
		quiet    bool
	}{
		{name: "busy/every=100/60Hz", every: 100, tickRate: 60},
		{name: "busy/every=20/60Hz", every: 20, tickRate: 60},
		{name: "busy/every=100/20Hz", every: 100, tickRate: 20},
		{name: "busy/every=20/20Hz", every: 20, tickRate: 20},
		{name: "busy/every=20/60Hz/workers=4", every: 20, tickRate: 60, workers: 4},
		{name: "quiet/every=100/60Hz", every: 100, tickRate: 60, quiet: true},
		{name: "quiet/every=20/60Hz", every: 20, tickRate: 60, quiet: true},
		{name: "quiet/every=20/20Hz", every: 20, tickRate: 20, quiet: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var totals matrixTotals

			for seed := range seeds {
				cfg := matrixConfig{
					seed:     0xC0FFEE + uint64(seed)*7919,
					every:    tc.every,
					tickRate: tc.tickRate,
					workers:  tc.workers,
					quiet:    tc.quiet,
				}

				got := restoreMatrix(t, cfg, ticks, 150)
				totals.restores += got.restores
				totals.compared += got.compared
				totals.rebuilds += got.rebuilds
				totals.atRebuild += got.atRebuild
				totals.asleep += got.asleep
				totals.woke += got.woke

				for i, n := range got.signals {
					totals.signals[i] += n
				}
			}

			t.Logf("%d seeds, %d ticks: %d rebuilds in the live runs, with %d awake and %d sleeping touching "+
				"bodies at them, %d of the sleepers woken before the next; %d restores, %d restored ticks compared; "+
				"signals begin=%d end=%d enter=%d leave=%d",
				seeds, ticks, totals.rebuilds, totals.atRebuild, totals.asleep, totals.woke, totals.restores,
				totals.compared, totals.signals[0], totals.signals[1], totals.signals[2], totals.signals[3])

			// A matrix that restored nothing, or restored only where nothing was moving, proves
			// nothing.
			assert.Positive(t, totals.restores)
			assert.Positive(t, totals.atRebuild, "no rebuild happened with awake bodies touching")

			for i, n := range totals.signals {
				assert.Positive(t, n, "the runs sent no signal of kind %d", i)
			}

			// The quiet scene is there for the piles a rebuild leaves asleep: there must be some,
			// and some of them must be woken afterwards, or the carried pairs were never used.
			if tc.quiet {
				assert.Positive(t, totals.asleep, "no rebuild happened with sleeping bodies touching")
				assert.Positive(t, totals.woke, "no body that slept through a rebuild was woken after it")
			}
		})
	}
}

// TestRestoreMatrixControl runs the same seed twice and requires the same records: without it, a
// difference found by the matrix could be the harness's own.
func TestRestoreMatrixControl(t *testing.T) {
	t.Parallel()

	cfg := matrixConfig{seed: 0xC0FFEE, every: 20, tickRate: 60}

	run := func() []matrixRecord {
		s := newMatrixShard(t, cfg)
		buildMatrixScene(t, s, cfg)

		return runMatrix(t, s, cfg, 400, nil)
	}

	requireSameRecords(t, run(), run(), "the same run twice")
}

// TestRestoreMatrixNegativeControl shows that the matrix can see a rebuild: it is not passing
// because rebuilds happen to change nothing.
//
// A shard restored at a tick the live run did NOT drop its world at builds a new world where the
// live run kept its old one. With awake bodies touching at that tick, the two must part. So must
// a live run that never drops its world and one that does.
func TestRestoreMatrixNegativeControl(t *testing.T) {
	t.Parallel()

	const (
		ticks = 300
		at    = 130 // not a multiple of the interval
	)

	for seed := range uint64(3) {
		cfg := matrixConfig{seed: 0xC0FFEE + seed*7919, every: 100, tickRate: 60}

		var (
			fresh   *cardinal.Shard
			touched int
		)

		live := newMatrixShard(t, cfg)
		buildMatrixScene(t, live, cfg)

		records := runMatrix(t, live, cfg, ticks, func(n cardinal.TickNum) {
			if n != at {
				return
			}

			touched = awakeTouching(live)
			fresh = newMatrixShard(t, cfg)
			require.NoError(t, fresh.Load(live.View()))
		})

		require.Positive(t, touched, "seed %d: no awake body is touching anything at tick %d", seed, at)

		got := runMatrix(t, fresh, cfg, ticks, nil)
		diff := firstDifference(records[at:], got)
		require.GreaterOrEqual(t, diff, 0,
			"seed %d: a restore at tick %d, where the live run kept its world, changed nothing", seed, at)
		t.Logf("seed %d: restored at tick %d with %d awake touching bodies, parted from the live run at tick %d",
			seed, at, touched, got[diff].Tick)

		never := cfg
		never.every = 0
		continuous := newMatrixShard(t, never)
		buildMatrixScene(t, continuous, never)

		diff = firstDifference(records, runMatrix(t, continuous, never, ticks, nil))
		require.GreaterOrEqual(t, diff, 0,
			"seed %d: dropping the world every %d ticks changed nothing", seed, cfg.every)
		assert.Greater(t, diff, cfg.every-1, "seed %d: the runs parted before the first rebuild", seed)
	}
}

// TestContactGatherShortcutChangesNothing is the oracle for the step's shortcut. Listing every
// touching pair is the dearest thing the step does besides stepping, so it lists them only on a
// tick where Box2D reported a contact or sensor event, or where the module itself changed
// something a pair depends on. The shortcut is right only if those are all the ways the list can
// change. Here every scene of the matrix runs twice, once with the shortcut and once listing the
// pairs every tick, and the two must agree on every digest, signal and query result.
//
// PHYSICS2D_MATRIX_SEEDS and PHYSICS2D_MATRIX_TICKS make it bigger.
func TestContactGatherShortcutChangesNothing(t *testing.T) {
	t.Parallel()

	seeds := envInt("PHYSICS2D_MATRIX_SEEDS", 3)
	ticks := cardinal.TickNum(envInt("PHYSICS2D_MATRIX_TICKS", 600))

	cases := []struct {
		name     string
		every    int
		tickRate int
		quiet    bool
	}{
		{name: "busy/never", tickRate: 60},
		{name: "busy/every=20", every: 20, tickRate: 60},
		{name: "busy/every=20/20Hz", every: 20, tickRate: 20},
		{name: "quiet/never", tickRate: 60, quiet: true},
		{name: "quiet/every=20", every: 20, tickRate: 60, quiet: true},
		{name: "quiet/every=20/20Hz", every: 20, tickRate: 20, quiet: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var signals, asleep int

			for seed := range seeds {
				cfg := matrixConfig{
					seed:     0xC0FFEE + uint64(seed)*7919,
					every:    tc.every,
					tickRate: tc.tickRate,
					quiet:    tc.quiet,
				}

				run := func(cfg matrixConfig) []matrixRecord {
					s := newMatrixShard(t, cfg)
					buildMatrixScene(t, s, cfg)

					return runMatrix(t, s, cfg, ticks, func(cardinal.TickNum) {
						_, sleeping := touchingBodies(s)
						asleep += len(sleeping)
					})
				}

				want := run(cfg)
				cfg.gatherAlways = true

				requireSameRecords(t, run(cfg), want,
					"listing the pairs every tick against the shortcut, seed "+strconv.Itoa(seed))

				for _, rec := range want {
					for _, n := range rec.Counts {
						signals += n
					}
				}
			}

			t.Logf("%d seeds, %d ticks: %d signals, %d sleeping touching bodies summed over the ticks of "+
				"both runs", seeds, ticks, signals, asleep)

			assert.Positive(t, signals, "the runs sent no signal")

			if tc.quiet {
				assert.Positive(t, asleep, "no tick had a sleeping body touching anything")
			}
		})
	}
}

// TestMatrixSceneGolden pins the busy and the quiet scene of the restore matrix, with their
// world dropped every twenty ticks, to a checked-in trace: one line a tick with the state digest,
// the hash of the signals and the hashes of the query results. The file is written on amd64 and
// must be reproduced bit for bit there; arm64 and GOAMD64=v3 give other bits, because the angles
// go through package math. These are the scenes with everything in them (stacks, sleepers woken
// after a rebuild, sensors, every edit the driver makes), so this is the check of the whole module
// and not of a simple scene.
func TestMatrixSceneGolden(t *testing.T) {
	skipUnlessGoldenBuild(t)

	update := os.Getenv(goldenUpdateEnv) == "1"
	if !update {
		t.Parallel()
	}

	for name, quiet := range map[string]bool{"matrix_busy": false, "matrix_quiet": true} {
		t.Run(name, func(t *testing.T) {
			if !update {
				t.Parallel()
			}

			cfg := matrixConfig{seed: 0xC0FFEE, every: 20, tickRate: 60, quiet: quiet}
			s := newMatrixShard(t, cfg)
			buildMatrixScene(t, s, cfg)

			records := runMatrix(t, s, cfg, 400, nil)
			lines := make([]string, 0, len(records))

			for _, r := range records {
				lines = append(lines, strconv.FormatUint(uint64(r.Tick), 10)+" "+
					strconv.FormatUint(r.Digest, 16)+" "+strconv.FormatUint(r.Signals, 16)+" "+
					strconv.FormatUint(r.Before, 16)+" "+strconv.FormatUint(r.After, 16))
			}

			if update {
				writeGolden(t, name, lines)
				return
			}

			requireSameTrace(t, readGolden(t, name), lines, "golden trace "+goldenPath(name),
				"If the module or the scene was meant to change, regenerate on plain amd64 and rerun on "+
					"the other architectures:\n    "+goldenRegenerate)
		})
	}
}
