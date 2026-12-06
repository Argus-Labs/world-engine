package physics2d_test

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Restores from bytes. TestRestoreMatrix restores from a view of a live shard and from a
// checkpoint, both of which hand the rows over in memory. A recovery does neither: it reads a
// snapshot that the wire codec wrote. The two tests here go through that codec, as the plugin's
// TestRestore went through MessagePack and its TestRestoreIsDeterministicAcrossRepeatedRuns
// through the rows a snapshot holds.

const (
	restoreSettleTicks = 240
	restoreDriftTicks  = 120
	restoreDriftTol    = 0.25

	restoreOwner cardinal.Identity = "p:restore"
)

// stateCatalog binds a shard's schema to the first lock of that schema: what `world gen` writes
// for a game that has no cardinal.lock yet.
func stateCatalog(t testing.TB, s *cardinal.Shard) *wire.Catalog {
	t.Helper()

	schema, err := wire.Reflect(s.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(s.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

	return catalog
}

// encodeState returns the snapshot of a shard as a host writes it.
func encodeState(t testing.TB, s *cardinal.Shard) []byte {
	t.Helper()

	data, err := wire.EncodeState(stateCatalog(t, s), s.View())
	require.NoError(t, err)
	require.NotEmpty(t, data)

	return data
}

// loadState replaces the state of a shard with a snapshot, as a host does when it recovers.
func loadState(t testing.TB, s *cardinal.Shard, data []byte) {
	t.Helper()

	snapshot, err := wire.DecodeState(stateCatalog(t, s), data)
	require.NoError(t, err)
	require.NoError(t, s.Load(snapshot))
}

// tickRecorded runs n ticks and returns what an observer saw of each: the digest of the state,
// the contact signals, and what the query battery of the matrix shard returned before and after
// the step.
func tickRecorded(t testing.TB, s *cardinal.Shard, n int) []matrixRecord {
	t.Helper()

	records := make([]matrixRecord, 0, n)

	for range n {
		res, err := s.Tick(cardinal.TickInput{})
		require.NoError(t, err)

		records = append(records, recordMatrixTick(t, s, res))
	}

	return records
}

// restoreRow is the three components of one body.
type restoreRow struct {
	Transform physics.Transform2D
	Velocity  physics.Velocity2D
	Body      physics.PhysicsBody2D
}

// restoreScene is the plugin's restore scene in a bare shard: every body carries values that are
// not the defaults (flags, gravity scales, damping, every body type, all seven shape types, a
// compound body, filters with high bits and signed groups, live contacts and a sensor overlap, and
// a sleeping body that a falling one wakes), so that a field lost or defaulted on the way through
// a snapshot shows.
type restoreScene struct {
	t      testing.TB
	s      *cardinal.Shard
	labels []string
	ids    map[string]cardinal.Entity
}

func newRestoreScene(t testing.TB) *restoreScene {
	t.Helper()

	r := &restoreScene{
		t:   t,
		s:   newMatrixShard(t, matrixConfig{tickRate: tickRate}),
		ids: make(map[string]cardinal.Entity),
	}
	r.spawnStackAndFlags()
	r.spawnKindsAndShapes()
	r.spawnFiltersAndSensors()

	return r
}

func (r *restoreScene) spawn(label string, x, y float64, v physics.Velocity2D, pb physics.PhysicsBody2D) {
	r.t.Helper()
	require.NoError(r.t, pb.Validate(), label)

	e, err := r.s.Spawn(restoreOwner, physics.Transform2D{Position: vec(x, y)}, v, pb)
	require.NoError(r.t, err, label)

	r.ids[label] = e
	r.labels = append(r.labels, label)
}

func (r *restoreScene) spawnStackAndFlags() {
	still := physics.Velocity2D{}

	r.spawn("floor", 0, groundY, still, body(physics.BodyTypeStatic, withFriction(box(20, 1), 0.55)))

	for i := range 3 {
		r.spawn(fmt.Sprintf("stack-%d", i), 0, 0.5+float64(i), still, body(physics.BodyTypeDynamic,
			withRestitution(withFriction(box(0.5, 0.5), 0.44), 0.11)))
	}

	inactive := body(physics.BodyTypeDynamic, circle(0.5))
	inactive.Active = false
	r.spawn("flag-inactive", -30, 20, still, inactive)

	asleep := body(physics.BodyTypeDynamic, circle(0.5))
	asleep.Awake = false
	r.spawn("flag-asleep", -26, 20, still, asleep)

	noSleep := zeroG(circle(0.5))
	noSleep.SleepingAllowed = false
	r.spawn("flag-never-sleeps", -22, 20, still, noSleep)

	bullet := zeroG(circle(0.25))
	bullet.Bullet = true
	r.spawn("flag-bullet", -18, 20, still, bullet)

	locked := zeroG(box(0.5, 0.5))
	locked.FixedRotation = true
	r.spawn("flag-fixed-rotation", -14, 20, physics.Velocity2D{Angular: 3}, locked)

	r.spawn("gravity-floor", -8, 30, still, body(physics.BodyTypeStatic, box(10, 1)))

	heavy := body(physics.BodyTypeDynamic, circle(0.5))
	heavy.GravityScale = 2.5
	r.spawn("flag-gravity-2.5", -10, 40, still, heavy)

	upwards := body(physics.BodyTypeDynamic, circle(0.5))
	upwards.GravityScale = -0.75
	r.spawn("flag-gravity-negative", -6, 45, still, upwards)

	damped := zeroG(circle(0.5))
	damped.LinearDamping = 0.35
	damped.AngularDamping = 0.65
	r.spawn("flag-damped", -2, 45, physics.Velocity2D{Linear: vec(4, 0)}, damped)
}

func (r *restoreScene) spawnKindsAndShapes() {
	still := physics.Velocity2D{}

	r.spawn("kind-floor", 16, 50, still, body(physics.BodyTypeStatic, box(14, 1)))
	r.spawn("kind-static", 10, 60, still, body(physics.BodyTypeStatic, box(1, 1)))
	r.spawn("kind-dynamic", 14, 60, still, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	r.spawn("kind-kinematic", 18, 65, physics.Velocity2D{Linear: vec(0.4, 0)},
		body(physics.BodyTypeKinematic, box(0.5, 0.5)))
	r.spawn("kind-manual", 24, 65, physics.Velocity2D{Linear: vec(7, -3)},
		body(physics.BodyTypeManual, box(0.5, 0.5)))

	r.spawn("shape-floor", -24, 70, still, body(physics.BodyTypeStatic, box(8, 1)))
	r.spawn("shape-circle", -30, 80, still, body(physics.BodyTypeDynamic, circle(0.65)))
	r.spawn("shape-box", -26, 80, still, body(physics.BodyTypeDynamic, box(0.4, 0.7)))
	r.spawn("shape-polygon", -22, 80, still, body(physics.BodyTypeDynamic,
		polygon(vec(-0.6, -0.4), vec(0.6, -0.4), vec(0.3, 0.5), vec(-0.3, 0.5))))
	r.spawn("shape-capsule", -18, 80, still, body(physics.BodyTypeDynamic,
		capsule(vec(-0.45, 0), vec(0.45, 0), 0.28)))
	r.spawn("shape-chain", -10, 80, still, body(physics.BodyTypeStatic,
		chain(vec(3, 0), vec(1, 0), vec(-1, 0), vec(-3, 0))))
	r.spawn("shape-chain-loop", 0, 80, still, body(physics.BodyTypeStatic,
		chainLoop(vec(-2, -2), vec(-2, 2), vec(2, 2), vec(2, -2))))
	r.spawn("shape-edge", 8, 80, still, body(physics.BodyTypeStatic, edge(vec(-2.5, 0), vec(2.5, 0))))

	r.spawn("compound-floor", 20, 90, still, body(physics.BodyTypeStatic, box(6, 1)))
	r.spawn("compound", 20, 100, still, body(physics.BodyTypeDynamic,
		withDensity(atOffset(box(0.4, 0.4), -1.2, 0), 3),
		rotatedBy(atOffset(box(0.9, 0.15), 0, 0.6), math.Pi/6),
		withFilter(asSensor(atOffset(circle(1.1), 1.2, 0)), 1<<41, 1<<41, 0),
	))
}

func (r *restoreScene) spawnFiltersAndSensors() {
	still := physics.Velocity2D{}

	r.spawn("filter-high-bits", -30, 120, still, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 1<<40, (1<<40)|(1<<55), 0)))
	r.spawn("filter-negative-group", -24, 120, still, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 0x20, 0xFF, -9)))
	r.spawn("filter-positive-group", -18, 120, still, body(physics.BodyTypeStatic,
		withFilter(box(1, 1), 0x40, 0xFF, 12)))

	r.spawn("sensor-gate", 0, 140, still, body(physics.BodyTypeStatic, asSensor(box(3, 3))))

	visitor := zeroG(circle(0.5))
	visitor.SleepingAllowed = false
	r.spawn("sensor-visitor", 0, 140, still, visitor)

	// A sleeping body that a bouncy falling box wakes. The step has to write Awake for it, or a
	// world rebuilt from the snapshot would leave it hanging in the air.
	r.spawn("awake-drift-floor", 40, -80, still, body(physics.BodyTypeStatic, box(6, 1)))

	dormant := body(physics.BodyTypeDynamic, box(0.6, 0.6))
	dormant.Awake = false
	r.spawn("awake-drift-sleeper", 40, 200, still, dormant)
	r.spawn("awake-drift-waker", 40, 212, still,
		body(physics.BodyTypeDynamic, withRestitution(box(0.6, 0.6), 0.95)))
}

// rows reads the scene's bodies out of s, which holds the scene's entities: the scene's own
// shard, or one that loaded its snapshot.
func (r *restoreScene) rows(s *cardinal.Shard) map[string]restoreRow {
	r.t.Helper()

	rows := make(map[string]restoreRow, len(r.labels))

	for _, label := range r.labels {
		e := r.ids[label]
		transform, hasTransform := cardinal.Get[physics.Transform2D](s, e)
		velocity, hasVelocity := cardinal.Get[physics.Velocity2D](s, e)
		pb, hasBody := cardinal.Get[physics.PhysicsBody2D](s, e)
		require.True(r.t, hasTransform && hasVelocity && hasBody, "%s has lost a component", label)

		rows[label] = restoreRow{Transform: transform, Velocity: velocity, Body: pb}
	}

	return rows
}

// requireNoStaleSleeper checks that no active body is stored asleep while it moves: the step has
// written Awake back for everything Box2D woke.
//
// The plugin checked every body. Here the check is of the bodies a velocity moves, the dynamic
// and the kinematic ones. A manual body's Velocity2D is the game's own number, which the step
// neither reads nor writes, and the step now writes Awake for a manual body as for any other: the
// scene's manual body is stored asleep with the velocity it was spawned with, and stays put.
func requireNoStaleSleeper(t testing.TB, rows map[string]restoreRow) {
	t.Helper()

	checked := 0

	for label, row := range rows {
		if row.Body.BodyType != physics.BodyTypeDynamic && row.Body.BodyType != physics.BodyTypeKinematic {
			continue
		}

		checked++

		speed := math.Abs(row.Velocity.Linear.X) + math.Abs(row.Velocity.Linear.Y)
		require.False(t, row.Body.Active && !row.Body.Awake && speed > 0.5,
			"%s is stored asleep and moves at %.2f m/s", label, speed)
	}

	require.Greater(t, checked, 20)

	manual := rows["kind-manual"]
	require.Equal(t, physics.Velocity2D{Linear: vec(7, -3)}, manual.Velocity)
	require.Equal(t, vec(24, 65), manual.Transform.Position)
	require.False(t, manual.Body.Awake)
}

// requireWithinDrift is the plugin's bound on a restored run against a run that never lost its
// Box2D world: every body within restoreDriftTol of where the other run has it, and the same
// flags, parameters and shapes.
func requireWithinDrift(t testing.TB, labels []string, want, got map[string]restoreRow) {
	t.Helper()

	// The stamp marks the pose a body fell asleep in, and the poses may differ within the bound.
	unstamped := func(pb physics.PhysicsBody2D) map[string]any {
		pb.SleepStamp = 0

		return wireLeaves(pb)
	}

	var diffs []string

	for _, label := range labels {
		w, g := want[label], got[label]

		dx := math.Abs(g.Transform.Position.X - w.Transform.Position.X)
		dy := math.Abs(g.Transform.Position.Y - w.Transform.Position.Y)

		if dx > restoreDriftTol || dy > restoreDriftTol || math.IsNaN(dx+dy) {
			diffs = append(diffs, fmt.Sprintf("%s: position %+v, want %+v", label, g.Transform.Position,
				w.Transform.Position))
		}

		if !assert.ObjectsAreEqual(unstamped(w.Body), unstamped(g.Body)) {
			diffs = append(diffs, fmt.Sprintf("%s: body %+v, want %+v", label, g.Body, w.Body))
		}
	}

	assert.Empty(t, diffs, "the restored run left the run that kept its world by more than the plugin allowed")
}

// TestRestoreFromEncodedSnapshot settles the scene, writes a snapshot with the wire codec, loads
// it into a shard that was busy with something else, and requires three things. The loaded state
// is the saved state in every bit of every row. The restored shard then computes exactly what the
// shard that wrote the snapshot goes on to compute: the same digest, signals and query results on
// each of the next ticks. And, as the plugin required, it stays within a quarter of a metre of a
// run that never dropped its Box2D world.
//
// The plugin ran the scene twice, with and without a call to Plugin.Reset after the load. There
// is nothing to forget here: Load drops the Box2D world itself. What the second run stood for, a
// load into a process whose world holds other bodies, is what the busy shard covers.
func TestRestoreFromEncodedSnapshot(t *testing.T) {
	t.Parallel()

	live := newRestoreScene(t)
	tickRecorded(t, live.s, restoreSettleTicks)

	control := newRestoreScene(t)
	tickRecorded(t, control.s, restoreSettleTicks)
	require.Equal(t, live.s.Digest(), control.s.Digest())

	atSnapshot := live.rows(live.s)
	requireNoStaleSleeper(t, atSnapshot)
	requireSceneIsLive(t, live, atSnapshot)

	data := encodeState(t, live.s)
	digest := live.s.Digest()

	// The shard that recovers is in the middle of something else: its scene is at another tick,
	// its Box2D world is built, and it holds a body the snapshot does not.
	busy := newRestoreScene(t)
	tickRecorded(t, busy.s, 30)
	busy.spawn("stranger", 5, 5, physics.Velocity2D{}, body(physics.BodyTypeDynamic, circle(0.5)))
	require.NotEqual(t, digest, busy.s.Digest())

	loadState(t, busy.s, data)
	require.Equal(t, digest, busy.s.Digest(), "the loaded state is the saved state")
	require.Equal(t, live.s.TickNum(), busy.s.TickNum())
	require.Equal(t, slices.Sorted(live.s.OwnedBy(restoreOwner)), slices.Sorted(busy.s.OwnedBy(restoreOwner)),
		"the snapshot's entities, and not the stranger")

	restored := live.rows(busy.s)
	for _, label := range live.labels {
		require.Equal(t, wireLeaves(atSnapshot[label]), wireLeaves(restored[label]), "%s changed on the way", label)
	}

	contacts, ok := cardinal.GetSingleton[physics.ActiveContacts](live.s)
	require.True(t, ok)

	loaded, ok := cardinal.GetSingleton[physics.ActiveContacts](busy.s)
	require.True(t, ok, "the touching pairs survive the snapshot")
	require.Equal(t, wireLeaves(contacts), wireLeaves(loaded))

	// A host drops the derived resources of the shard it snapshots, so that it and a shard that
	// recovers from the snapshot both go on from a world built from the tables.
	live.s.InvalidateResources()

	want := tickRecorded(t, live.s, restoreDriftTicks)
	got := tickRecorded(t, busy.s, restoreDriftTicks)
	requireSameRecords(t, want, got, "restored from an encoded snapshot")

	tickRecorded(t, control.s, restoreDriftTicks)
	require.Equal(t, busy.s.TickNum(), control.s.TickNum())
	requireWithinDrift(t, live.labels, control.rows(control.s), live.rows(busy.s))
}

// requireSceneIsLive checks that the snapshot is taken of the scene the test means: bodies
// resting on each other, a sensor overlap, a body asleep, and the sleeper the falling box woke
// still in flight.
func requireSceneIsLive(t testing.TB, r *restoreScene, rows map[string]restoreRow) {
	t.Helper()

	contacts, ok := cardinal.GetSingleton[physics.ActiveContacts](r.s)
	require.True(t, ok)

	solid, triggers := 0, 0

	for _, p := range contacts.Pairs.All() {
		if p.Trigger() {
			triggers++
		} else {
			solid++
		}
	}

	require.GreaterOrEqual(t, solid, 3, "the stack rests on the floor")
	require.Positive(t, triggers, "the visitor is inside the gate")

	require.False(t, rows["flag-asleep"].Body.Awake)
	require.InDelta(t, 20.0, rows["flag-asleep"].Transform.Position.Y, 0, "a body spawned asleep stays where it is")
	require.False(t, rows["flag-inactive"].Body.Active)

	sleeper := rows["awake-drift-sleeper"]
	require.True(t, sleeper.Body.Awake, "the falling box woke the sleeper, and the step wrote that down")
	require.Less(t, sleeper.Velocity.Linear.Y, -1.0, "and it is falling when the snapshot is taken")
}

// The repeated restore. The plugin's TestRestoreIsDeterministicAcrossRepeatedRuns restored one
// snapshot of a clump of sleeping crates many times and required one world: a rebuilt sleeper is a
// solver set of its own, so the order in which a restored pile is woken decides the order of
// Box2D's awake set, and a wake made in map order gave six different worlds from thirty restores.
//
// Here a rebuild leaves the pile asleep, and it is woken later, through the pairs the step
// carries for it (see carry.go): when one crate is disturbed, the step wakes what touches it,
// pair by pair. So the test restores a sleeping pile from one snapshot many times, kicks one
// crate, and requires every run to be the same on every tick.
//
// The pile and the kick are chosen for what they catch, which was measured with go test -overlay
// and a copy of the source changed in one place. A rebuild that creates the bodies in shuffled
// order gives 24 different worlds from the 24 restores. A wake across the carried pairs in map
// order gives three or four, the first difference 84 ticks after the load. That second one is
// easy to lose: a stack of 14 crates, a pit of them, a wall of 72 and most other kicks gave one
// world whatever the order of the wake, because the pairs of a sleeping pile are made at the
// rebuild, in entity order, and the awake set's order only shows when two bodies make new pairs
// in the same step.

const (
	pileBase   = 8
	pileCrates = pileBase * (pileBase + 1) / 2
	pileRuns   = 24
	pileTicks  = 900

	pileOwner cardinal.Identity = "p:crate"
)

// buildPile spawns a floor and a pyramid of crates at rest on it.
func buildPile(t testing.TB, s *cardinal.Shard) {
	t.Helper()

	still := physics.Velocity2D{}

	_, err := s.Spawn(matrixWorld, physics.Transform2D{Position: vec(0, -1)}, still,
		body(physics.BodyTypeStatic, withFriction(box(40, 1), 0.6)))
	require.NoError(t, err)

	for row := range pileBase {
		for col := range pileBase - row {
			x := (float64(col) - float64(pileBase-row-1)/2) * 1.02

			_, err := s.Spawn(pileOwner, physics.Transform2D{Position: vec(x, 0.5+float64(row))}, still,
				body(physics.BodyTypeDynamic, withFriction(box(0.5, 0.5), 0.6)))
			require.NoError(t, err)
		}
	}
}

// awakeCrates counts the crates that are awake.
func awakeCrates(t testing.TB, s *cardinal.Shard) int {
	t.Helper()

	awake := 0

	for e := range s.OwnedBy(pileOwner) {
		pb, ok := cardinal.Get[physics.PhysicsBody2D](s, e)
		require.True(t, ok)

		if pb.Awake {
			awake++
		}
	}

	return awake
}

// sleepingPile returns the snapshot of a pile that has fallen asleep, and its digest.
func sleepingPile(t testing.TB) ([]byte, uint64) {
	t.Helper()

	s := newMatrixShard(t, matrixConfig{tickRate: tickRate})
	buildPile(t, s)

	for n := 0; n == 0 || awakeCrates(t, s) > 0; n++ {
		require.Less(t, n, 600, "the pile has not fallen asleep")
		tickRecorded(t, s, 1)
	}

	// Every crate is asleep and in a touching pair, and the crates rest on each other and not
	// only on the floor: the pile is one clump, which is what a rebuild has to keep in one piece.
	awake, asleep := touchingBodies(s)
	require.Empty(t, awake)
	require.Len(t, asleep, pileCrates)

	contacts, _ := cardinal.GetSingleton[physics.ActiveContacts](s)
	crates := slices.Collect(s.OwnedBy(pileOwner))
	between := 0

	for _, p := range contacts.Pairs.All() {
		if slices.Contains(crates, p.EntityA) && slices.Contains(crates, p.EntityB) {
			between++
		}
	}

	require.GreaterOrEqual(t, between, pileCrates, "the crates touch each other")

	return encodeState(t, s), s.Digest()
}

// restorePile loads the snapshot into a new shard, kicks a crate in the middle of the bottom row
// up through the pile, and runs. It returns what an observer saw of every tick, and how many
// crates were awake after the first.
func restorePile(t testing.TB, data []byte, digest uint64) ([]matrixRecord, int) {
	t.Helper()

	s := newMatrixShard(t, matrixConfig{tickRate: tickRate})
	loadState(t, s, data)
	require.Equal(t, digest, s.Digest())
	require.Zero(t, awakeCrates(t, s))

	kicked := slices.Sorted(s.OwnedBy(pileOwner))[pileBase/2]
	matrixEdit(t, s, kicked, func(v *physics.Velocity2D) { v.Linear = vec(3, 60) })

	records := tickRecorded(t, s, 1)
	woken := awakeCrates(t, s)

	return append(records, tickRecorded(t, s, pileTicks-1)...), woken
}

func TestRestoreIsDeterministicAcrossRepeatedRuns(t *testing.T) {
	t.Parallel()

	data, digest := sleepingPile(t)
	first, woken := restorePile(t, data, digest)

	// One crate was kicked. The others woke because the step carried the pile's pairs through the
	// rebuild and woke across them, and then the pile came apart: shapes parted and met again.
	require.Equal(t, pileCrates, woken, "the kick wakes the whole pile on the tick it lands")

	signals := 0
	for _, rec := range first {
		signals += rec.Counts[0] + rec.Counts[1]
	}

	require.Greater(t, signals, 2*pileCrates, "the pile comes apart and settles again")
	require.NotEqual(t, digest, first[len(first)-1].Digest)

	for run := 1; run < pileRuns; run++ {
		again, _ := restorePile(t, data, digest)
		requireSameRecords(t, first, again, fmt.Sprintf("restore %d of %d of the same snapshot", run+1, pileRuns))
	}
}
