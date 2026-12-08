package physics2d_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/next/cardinal/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A rebuild leaves sleeping bodies asleep. These tests pin what that takes: nothing moves and
// nothing is signalled while a pile sleeps through rebuilds, the pile still wakes as one when
// something happens to it, no pair begins twice, and an edit to a sleeper is not lost when the
// world is rebuilt before the step sees it.

// sleeperScene is a pad on the ground with two boxes stacked on it, a ball beside it, and a ball
// hanging in the air that the scene asked to sleep.
type sleeperScene struct {
	h                              *worldHelper
	floor, pad, lower, upper, ball cardinal.Entity
	parked                         cardinal.Entity
}

func (s *sleeperScene) movers() []cardinal.Entity {
	return []cardinal.Entity{s.pad, s.lower, s.upper, s.ball, s.parked}
}

func (s *sleeperScene) asleep() bool {
	for _, e := range s.movers() {
		if s.h.alive(e) && s.h.body(e).Awake {
			return false
		}
	}

	return true
}

func newSleeperScene(t *testing.T) *sleeperScene {
	t.Helper()

	s := &sleeperScene{h: newWorld(t)}
	h := s.h

	s.floor = h.spawn("floor", 0, -0.5, body(physics.BodyTypeStatic, box(20, 0.5)))
	s.pad = h.spawn("pad", 0, 0.25, body(physics.BodyTypeDynamic, box(2, 0.25)))
	s.lower = h.spawn("lower", 0, 1, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	s.upper = h.spawn("upper", 0, 2, body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	s.ball = h.spawn("ball", 6, 0.4, body(physics.BodyTypeDynamic, circle(0.4)))

	parked := body(physics.BodyTypeDynamic, circle(0.3))
	parked.Awake = false
	s.parked = h.spawn("parked", -8, 6, parked)

	for range 600 {
		h.tick()

		if s.asleep() {
			return s
		}
	}

	require.Fail(t, "the scene never fell asleep")

	return nil
}

type sleeperSnapshot struct {
	alive bool
	awake bool
	at    physics.Vec2
}

func (s *sleeperScene) snapshot() []sleeperSnapshot {
	out := make([]sleeperSnapshot, 0, len(s.movers()))

	for _, e := range s.movers() {
		if !s.h.alive(e) {
			out = append(out, sleeperSnapshot{})
			continue
		}

		out = append(out, sleeperSnapshot{alive: true, awake: s.h.body(e).Awake, at: s.h.pos(e)})
	}

	return out
}

// signalLog lists the signals of a scene from a given tick on, as text that does not depend on
// when they were sent.
func (s *sleeperScene) signalLog(from cardinal.TickNum) []string {
	var out []string

	for _, ev := range s.h.events {
		if ev.tick > from {
			a, b := s.h.label(ev.payload.EntityA), s.h.label(ev.payload.EntityB)
			out = append(out, fmt.Sprintf("%d %s|%s", ev.kind, a, b))
		}
	}

	return out
}

// TestRebuildSeesPendingEdits makes one edit to a scene that is asleep and then runs it twice:
// once as it is, and once with the Box2D world dropped before the step that would have seen the
// edit. Both must wake the same bodies, send the same signals, and end up in the same place: an
// edit made on a tick the shard snapshots must not be lost, and must not wake more than it would
// have.
//
// The positions are compared to a centimetre and not to the bit: a body that wakes in a rebuilt
// world starts from a solver with no history, and a stack that then falls a few metres lands
// some millimetres from where the other one does.
func TestRebuildSeesPendingEdits(t *testing.T) {
	t.Parallel()

	edits := []struct {
		name string
		edit func(s *sleeperScene)
	}{
		{"nothing", func(*sleeperScene) {}},
		{"teleport the lower box", func(s *sleeperScene) { s.h.setPos(s.lower, 4, 0.5) }},
		{"teleport the parked ball", func(s *sleeperScene) { s.h.setPos(s.parked, -8, 7) }},
		{"velocity on the lower box", func(s *sleeperScene) { s.h.setVel(s.lower, 3, 0) }},
		{"velocity on the parked ball", func(s *sleeperScene) { s.h.setVel(s.parked, 0, 2) }},
		{"wake the upper box", func(s *sleeperScene) {
			s.h.editBody(s.upper, func(pb *physics.PhysicsBody2D) { pb.Awake = true })
		}},
		{"wake the parked ball", func(s *sleeperScene) {
			s.h.editBody(s.parked, func(pb *physics.PhysicsBody2D) { pb.Awake = true })
		}},
		{"gravity scale of the parked ball", func(s *sleeperScene) {
			s.h.editBody(s.parked, func(pb *physics.PhysicsBody2D) { pb.GravityScale = 0.5 })
		}},
		{"damping of the lower box", func(s *sleeperScene) {
			s.h.editBody(s.lower, func(pb *physics.PhysicsBody2D) { pb.LinearDamping = 0.5 })
		}},
		{"friction of the lower box", func(s *sleeperScene) {
			s.h.editShape0(s.lower, func(sh *physics.ColliderShape) { sh.Friction = 0.1 })
		}},
		{"friction of the floor", func(s *sleeperScene) {
			s.h.editShape0(s.floor, func(sh *physics.ColliderShape) { sh.Friction = 0.1 })
		}},
		{"filter of the pad", func(s *sleeperScene) {
			s.h.editShape0(s.pad, func(sh *physics.ColliderShape) { sh.CategoryBits = 2 })
		}},
		{"shape of the lower box", func(s *sleeperScene) {
			s.h.editBody(s.lower, func(pb *physics.PhysicsBody2D) { pb.Shapes = cardinal.ListOf(box(0.4, 0.5)) })
		}},
		{"shape of the parked ball", func(s *sleeperScene) {
			s.h.editBody(s.parked, func(pb *physics.PhysicsBody2D) { pb.Shapes = cardinal.ListOf(circle(0.5)) })
		}},
		{"lower box made static", func(s *sleeperScene) {
			s.h.editBody(s.lower, func(pb *physics.PhysicsBody2D) { pb.BodyType = physics.BodyTypeStatic })
		}},
		{"lower box made inactive", func(s *sleeperScene) {
			s.h.editBody(s.lower, func(pb *physics.PhysicsBody2D) { pb.Active = false })
		}},
		{"pad destroyed", func(s *sleeperScene) { s.h.destroy(s.pad) }},
		{"lower box destroyed", func(s *sleeperScene) { s.h.destroy(s.lower) }},
		{"floor destroyed", func(s *sleeperScene) { s.h.destroy(s.floor) }},
		{"floor teleported", func(s *sleeperScene) { s.h.setPos(s.floor, 0, -3) }},
		{"sleeping body replaced asleep", func(s *sleeperScene) {
			s.h.editBody(s.parked, func(pb *physics.PhysicsBody2D) {
				fresh := body(physics.BodyTypeDynamic, circle(0.3))
				fresh.Awake = false
				*pb = fresh
			})
		}},
		{"new body spawned asleep", func(s *sleeperScene) {
			pb := body(physics.BodyTypeDynamic, circle(0.3))
			pb.Awake = false
			s.h.spawn("late", 10, 5, pb)
		}},
		{"new body dropped on the stack", func(s *sleeperScene) {
			s.h.spawn("late", 0.2, 2.9, body(physics.BodyTypeDynamic, circle(0.3)))
		}},
	}

	for _, tc := range edits {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			kept, rebuilt := newSleeperScene(t), newSleeperScene(t)
			require.Equal(t, kept.snapshot(), rebuilt.snapshot(), "the two scenes settle alike")

			from := kept.h.w.Shard().TickNum()
			require.Equal(t, from, rebuilt.h.w.Shard().TickNum())

			tc.edit(kept)
			tc.edit(rebuilt)
			rebuilt.h.invalidate()

			for _, ticks := range []int{1, 1, 60} {
				kept.h.tickN(ticks)
				rebuilt.h.tickN(ticks)

				a, b := kept.snapshot(), rebuilt.snapshot()
				for i, e := range kept.movers() {
					name := kept.h.label(e)
					require.Equal(t, a[i].alive, b[i].alive, name)
					assert.Equal(t, a[i].awake, b[i].awake, "%s: awake, %d ticks after the edit",
						name, kept.h.w.Shard().TickNum()-from)
					assert.InDelta(t, a[i].at.X, b[i].at.X, 1e-2, "%s: x", name)
					assert.InDelta(t, a[i].at.Y, b[i].at.Y, 1e-2, "%s: y", name)
				}
			}

			assert.Equal(t, kept.signalLog(from), rebuilt.signalLog(from), "signals after the edit")
		})
	}
}

// TestSleepRequestSurvivesRebuild asks a moving body to sleep on the tick the world is dropped.
// The request is state like any other: the rebuilt world honours it, as the old one would have.
func TestSleepRequestSurvivesRebuild(t *testing.T) {
	t.Parallel()

	for _, rebuild := range []bool{false, true} {
		h := newWorld(t)
		flyer := h.spawnSpinning("flyer", 0, 10, 2, body(physics.BodyTypeDynamic, circle(0.4)))
		h.tickN(5)
		require.True(t, h.body(flyer).Awake)

		at := h.pos(flyer)

		h.editBody(flyer, func(pb *physics.PhysicsBody2D) { pb.Awake = false })

		if rebuild {
			h.invalidate()
		}

		h.tickN(30)

		assert.False(t, h.body(flyer).Awake, "rebuild=%v: the body is asleep", rebuild)
		assert.Equal(t, at, h.pos(flyer), "rebuild=%v: where it was asked to sleep", rebuild)
		assert.Equal(t, physics.Velocity2D{}, h.velocity(flyer), "rebuild=%v: a sleeping body has no velocity", rebuild)

		h.invalidate()
		h.tickN(30)
		assert.False(t, h.body(flyer).Awake, "rebuild=%v: and stays asleep through a later rebuild", rebuild)
		assert.Equal(t, at, h.pos(flyer))
	}
}

// buildSleepingStack stacks boxes on a dynamic plank that lies on the ground, and runs until all
// of it is asleep.
func buildSleepingStack(t *testing.T, h *worldHelper, height int) (cardinal.Entity, []cardinal.Entity) {
	t.Helper()

	h.spawn("floor", 0, -0.5, body(physics.BodyTypeStatic, box(20, 0.5)))
	plank := h.spawn("plank", 0, 0.25, body(physics.BodyTypeDynamic, box(3, 0.25)))

	boxes := make([]cardinal.Entity, height)
	for i := range boxes {
		boxes[i] = h.spawn(fmt.Sprintf("box-%d", i), 0, 1+float64(i), body(physics.BodyTypeDynamic, box(0.5, 0.5)))
	}

	for range 900 {
		h.tick()

		asleep := !h.body(plank).Awake
		for _, e := range boxes {
			asleep = asleep && !h.body(e).Awake
		}

		if asleep {
			return plank, boxes
		}
	}

	require.Fail(t, "the stack never fell asleep")

	return 0, nil
}

// TestSleepingStackWakesWhenSupportIsRemoved is the hazard of leaving sleepers asleep: in a
// rebuilt world Box2D does not know the stack rests on the plank, and would leave it hanging in
// the air when the plank goes. The step wakes it. The plank goes on the tick of the rebuild in one
// case and some ticks after it in the other.
func TestSleepingStackWakesWhenSupportIsRemoved(t *testing.T) {
	t.Parallel()

	for _, wait := range []int{0, 7} {
		t.Run(fmt.Sprintf("removed %d ticks after the rebuild", wait), func(t *testing.T) {
			t.Parallel()

			h := newWorld(t)
			plank, boxes := buildSleepingStack(t, h, 5)
			top := h.pos(boxes[len(boxes)-1]).Y

			h.invalidate()
			h.tickN(wait)

			for _, e := range boxes {
				require.False(t, h.body(e).Awake, "the rebuild left the stack asleep")
			}

			require.True(t, h.destroy(plank))
			h.tickN(2)

			for _, e := range boxes {
				assert.True(t, h.body(e).Awake, "%s wakes when the plank goes", h.label(e))
			}

			h.tickN(40)
			assert.Less(t, h.pos(boxes[len(boxes)-1]).Y, top-0.3, "and the stack falls by the plank's thickness")
		})
	}
}

// TestNoPairBeginsTwiceAcrossRebuilds wakes a stack that slept through a rebuild, first gently and
// then with a blow, and counts signals: a pair that was touching before the rebuild and is still
// touching when its bodies wake has begun once, and a pair never begins again without having
// ended.
func TestNoPairBeginsTwiceAcrossRebuilds(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	plank, boxes := buildSleepingStack(t, h, 5)
	chain := append([]cardinal.Entity{plank}, boxes...)

	settled := len(h.events)

	for range 3 {
		h.invalidate()
		h.tickN(25)
	}

	assert.Len(t, h.events, settled, "a sleeping stack sends nothing through three rebuilds")

	// A gentle wake: the stack stays where it is, so every pair in it is still the pair it was.
	h.invalidate()
	h.tickN(3)
	h.editBody(boxes[2], func(pb *physics.PhysicsBody2D) { pb.Awake = true })
	h.tickN(3)

	for _, e := range chain {
		assert.True(t, h.body(e).Awake, "%s wakes with the box in the middle of the stack", h.label(e))
	}

	for i := 1; i < len(chain); i++ {
		assert.Equal(t, 1, h.countBetween(contactBegin, chain[i-1], chain[i]), "one begin for %s on %s",
			h.label(chain[i]), h.label(chain[i-1]))
		assert.Zero(t, h.countBetween(contactEnd, chain[i-1], chain[i]))
	}

	// Asleep again, rebuilt again, and then hit.
	for range 900 {
		h.tick()

		if !h.body(boxes[0]).Awake && !h.body(boxes[4]).Awake && !h.body(plank).Awake {
			break
		}
	}

	require.False(t, h.body(boxes[0]).Awake)
	h.invalidate()
	h.tickN(2)
	h.spawnMoving("bullet", -6, 2, 30, 0, zeroG(withDensity(circle(0.3), 5)))
	h.tickN(240)

	assert.Greater(t, math.Abs(h.pos(boxes[4]).X)+math.Abs(h.pos(boxes[1]).X), 0.05, "the blow moved the stack")

	for _, a := range chain {
		for _, b := range chain {
			if a >= b {
				continue
			}

			begins, ends := h.countBetween(contactBegin, a, b), h.countBetween(contactEnd, a, b)
			assert.LessOrEqual(t, begins, ends+1, "%s and %s began twice without ending", h.label(a), h.label(b))
			assert.LessOrEqual(t, ends, begins, "%s and %s ended without beginning", h.label(a), h.label(b))
		}
	}
}

// TestSleepingSceneIsUntouchedByRebuilds runs a scene at rest with its world dropped every twenty
// ticks beside the same scene never dropped. While everything sleeps the two are the same state
// tick for tick: a rebuild changes nothing it does not have to.
func TestSleepingSceneIsUntouchedByRebuilds(t *testing.T) {
	t.Parallel()

	run := func(every int) []matrixRecord {
		s, err := cardinal.NewShard(cardinal.ShardOptions{TickRate: tickRate},
			physics.Module(physics.Config{Gravity: vec(0, -10)}))
		require.NoError(t, err)
		buildCreepScene(t, s, true)

		var records []matrixRecord

		asleepSince := 0

		for len(records) < 400 {
			res, err := s.Tick(cardinal.TickInput{})
			require.NoError(t, err)

			if _, awake := creepPoses(s); awake > 0 {
				require.Empty(t, records, "the scene woke after it had fallen asleep")
				continue
			}

			asleepSince++
			rec := matrixRecord{Tick: res.Tick, Digest: res.Digest}
			rec.Counts = [4]int{
				len(cardinal.SignalsOf[physics.ContactBegin](s)), len(cardinal.SignalsOf[physics.ContactEnd](s)),
				len(cardinal.SignalsOf[physics.TriggerBegin](s)), len(cardinal.SignalsOf[physics.TriggerEnd](s)),
			}
			records = append(records, rec)

			if every > 0 && asleepSince%every == 0 {
				s.InvalidateResources()
			}
		}

		return records
	}

	kept, rebuilt := run(0), run(20)
	requireSameRecords(t, kept, rebuilt, "a sleeping scene, rebuilt every 20 ticks against never")

	for _, rec := range rebuilt[1:] {
		require.Equal(t, [4]int{}, rec.Counts, "tick %d: a sleeping scene sends no signal", rec.Tick)
	}
}

// TestCarriedPairEndsWhenItsBodyIsMovedAway lifts a ball that slept on the floor through a
// rebuild into the air. In the rebuilt world Box2D never saw the ball touch the floor, so it
// reports no end for the pair, and nothing else begins or ends in that step either: the step has
// to notice by itself that a pair it was carrying is gone.
func TestCarriedPairEndsWhenItsBodyIsMovedAway(t *testing.T) {
	t.Parallel()

	s := newSleeperScene(t)
	h := s.h

	h.invalidate()
	h.tickN(5)
	require.False(t, h.body(s.ball).Awake)
	require.Zero(t, h.countBetween(contactEnd, s.ball, s.floor))

	h.setPos(s.ball, 6, 9)
	h.tickN(2)

	assert.Equal(t, 1, h.countBetween(contactEnd, s.ball, s.floor), "the pair ends when the ball is moved away")
	assert.Equal(t, 1, h.countBetween(contactBegin, s.ball, s.floor))

	for _, p := range h.activePairs() {
		assert.False(t, p.EntityA == s.ball || p.EntityB == s.ball, "a pair of the ball is still listed")
	}
}

// TestRebuildRestartsTheWaitForSleep pins a limit of the module, so that it is known and
// measured and not found by a game. Box2D puts a body to sleep after half a second of stillness
// and counts the half second in the body, which no table holds. A body that is awake when the
// world is dropped therefore starts the wait again, and a world dropped every half second or
// oftener never lets a body fall asleep by itself.
//
// Carrying the count across a rebuild needs pkg/box2d to let a body be created with one and to
// report it after a step. Until then this test says what happens.
func TestRebuildRestartsTheWaitForSleep(t *testing.T) {
	t.Parallel()

	const ticks = 300

	// sleepsAt returns the tick at which a box set down on the floor is first asleep, or 0 if it
	// is still awake after the run. rebuild says whether the world is dropped after a tick.
	sleepsAt := func(rebuild func(tick int) bool) int {
		h := newWorld(t)
		h.spawn("floor", 0, -0.5, body(physics.BodyTypeStatic, box(20, 0.5)))
		resting := h.spawn("box", 0, 0.5, body(physics.BodyTypeDynamic, box(0.5, 0.5)))

		for tick := 1; tick <= ticks; tick++ {
			h.tick()

			if !h.body(resting).Awake {
				return tick
			}

			if rebuild(tick) {
				h.invalidate()
			}
		}

		return 0
	}

	// Half a second at 60 Hz, and a step or two for the box to come to rest.
	never := sleepsAt(func(int) bool { return false })
	require.InDelta(t, 30, never, 3, "a box at rest falls asleep after half a second")

	// One rebuild 20 ticks in: the box waits its half second from there.
	once := sleepsAt(func(tick int) bool { return tick == 20 })
	assert.InDelta(t, 20+never, once, 2, "the wait for sleep starts again at the rebuild")

	// A rebuild after the box fell asleep changes nothing, and one every 40 ticks comes too late
	// to matter.
	assert.Equal(t, never, sleepsAt(func(tick int) bool { return tick%40 == 0 }))

	// Rebuilt every 20 ticks, a third of a second, the box never sleeps.
	assert.Zero(t, sleepsAt(func(tick int) bool { return tick%20 == 0 }),
		"a box rebuilt every third of a second fell asleep: the wait for sleep survives a rebuild now, "+
			"so rewrite this test and the paragraph of the package documentation that cites it")
}

// TestStaticMovedFromUnderASleeperLeavesItAsleep pins the one way to part a pair that ends
// nothing. Box2D does not wake what rests on a static body it is asked to move, so the sleeper
// hangs where it slept and the pair stays in ActiveContacts, with no end sent, until something
// wakes the sleeper. A rebuilt world does the same, and so does a rebuild after the move.
func TestStaticMovedFromUnderASleeperLeavesItAsleep(t *testing.T) {
	t.Parallel()

	for _, rebuilt := range []bool{false, true} {
		h := newWorld(t)
		floor := h.spawn("floor", 0, -0.5, body(physics.BodyTypeStatic, box(20, 0.5)))
		ball := h.spawn("ball", 0, 0.4, body(physics.BodyTypeDynamic, circle(0.4)))

		for range 600 {
			h.tick()

			if !h.body(ball).Awake {
				break
			}
		}

		if rebuilt {
			h.invalidate()
			h.tickN(3)
		}

		require.False(t, h.body(ball).Awake)
		require.Len(t, h.activePairs(), 1)

		at := h.pos(ball)
		requireHanging := func(when string) {
			t.Helper()

			assert.False(t, h.body(ball).Awake, "%s (rebuilt %v): the ball is still asleep", when, rebuilt)
			assert.Equal(t, at, h.pos(ball), "%s (rebuilt %v): the ball has not moved", when, rebuilt)
			assert.Len(t, h.activePairs(), 1, "%s (rebuilt %v): the pair is still listed", when, rebuilt)
			assert.Zero(t, h.countBetween(contactEnd, ball, floor), "%s (rebuilt %v): no end is sent", when, rebuilt)
		}

		h.setPos(floor, 300, 300)
		h.tickN(10)
		requireHanging("after the floor is moved away")

		h.invalidate()
		h.tickN(10)
		requireHanging("after a rebuild that follows the move")

		// Anything that wakes the ball ends the pair.
		h.setVel(ball, 0, 1)
		h.tick()

		assert.True(t, h.body(ball).Awake)
		assert.Equal(t, 1, h.countBetween(contactEnd, ball, floor),
			"rebuilt %v: waking the ball ends the pair", rebuilt)
		assert.Empty(t, h.activePairs())
	}
}

// TestLonePairEndsInTheStepThatPartsIt covers the ways a pair can end with nothing else going on
// in the scene. The step lists the touching pairs only when Box2D reported an event or the module
// changed something itself, so each of these has to be one or the other: a pair that ended
// unnoticed would stay in ActiveContacts and its end would never be sent. Every case is a world
// of its own with one pair in it, so that no other pair's event can cover for a missing one.
func TestLonePairEndsInTheStepThatPartsIt(t *testing.T) {
	t.Parallel()

	type scene struct {
		h           *worldHelper
		floor, ball cardinal.Entity
	}

	cases := []struct {
		name    string
		sensor  bool // the floor is a sensor, so the pair is a trigger pair
		manual  bool // the floor is a manual body
		sleep   bool // the ball may sleep, and is asleep when the pair is parted
		part    func(s scene)
		wantEnd eventKind
	}{
		{
			name:    "awake ball moved away",
			part:    func(s scene) { s.h.setPos(s.ball, 300, 300) },
			wantEnd: contactEnd,
		},
		{
			name:    "sleeping ball moved away",
			sleep:   true,
			part:    func(s scene) { s.h.setPos(s.ball, 300, 300) },
			wantEnd: contactEnd,
		},
		{
			name:    "floor moved from under an awake ball",
			part:    func(s scene) { s.h.setPos(s.floor, 300, 300) },
			wantEnd: contactEnd,
		},
		{
			name:    "awake ball deactivated",
			part:    func(s scene) { s.h.editBody(s.ball, func(pb *physics.PhysicsBody2D) { pb.Active = false }) },
			wantEnd: contactEnd,
		},
		{
			name:    "sleeping ball deactivated",
			sleep:   true,
			part:    func(s scene) { s.h.editBody(s.ball, func(pb *physics.PhysicsBody2D) { pb.Active = false }) },
			wantEnd: contactEnd,
		},
		{
			name: "awake ball filtered out",
			part: func(s scene) {
				s.h.editShape0(s.ball, func(sh *physics.ColliderShape) { sh.MaskBits = 0 })
			},
			wantEnd: contactEnd,
		},
		{
			name:    "awake ball destroyed",
			part:    func(s scene) { s.h.destroy(s.ball) },
			wantEnd: contactEnd,
		},
		{
			name:    "sleeping ball destroyed",
			sleep:   true,
			part:    func(s scene) { s.h.destroy(s.ball) },
			wantEnd: contactEnd,
		},
		{
			name:    "awake ball moved out of a sensor",
			sensor:  true,
			part:    func(s scene) { s.h.setPos(s.ball, 300, 300) },
			wantEnd: triggerEnd,
		},
		{
			name:    "sleeping ball moved out of a sensor",
			sensor:  true,
			sleep:   true,
			part:    func(s scene) { s.h.setPos(s.ball, 300, 300) },
			wantEnd: triggerEnd,
		},
		{
			name:    "manual sensor moved off a sleeping ball",
			sensor:  true,
			manual:  true,
			sleep:   true,
			part:    func(s scene) { s.h.setPos(s.floor, 300, 300) },
			wantEnd: triggerEnd,
		},
		{
			name:    "manual sensor moved off an awake ball",
			sensor:  true,
			manual:  true,
			part:    func(s scene) { s.h.setPos(s.floor, 300, 300) },
			wantEnd: triggerEnd,
		},
	}

	for _, tc := range cases {
		for _, rebuilt := range []bool{false, true} {
			name := tc.name
			if rebuilt {
				name += "/after a rebuild"
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				s := scene{h: newWorld(t)}
				h := s.h

				floor := box(20, 0.5)
				ball := body(physics.BodyTypeDynamic, circle(0.4))
				ball.SleepingAllowed = tc.sleep

				if tc.sensor {
					// Nothing holds the ball up over a sensor, so it floats in it.
					floor = asSensor(floor)
					ball.GravityScale = 0
				}

				kind := physics.BodyTypeStatic
				if tc.manual {
					kind = physics.BodyTypeManual
				}

				s.floor = h.spawn("floor", 0, -0.5, body(kind, floor))
				s.ball = h.spawn("ball", 0, 0.4, ball)

				for range 600 {
					h.tick()

					if !tc.sleep || !h.body(s.ball).Awake {
						break
					}
				}

				h.tickN(30)

				if rebuilt {
					h.invalidate()
					h.tickN(3)
				}

				require.Equal(t, tc.sleep, !h.body(s.ball).Awake, "the ball is asleep only if the case says so")
				require.Len(t, h.activePairs(), 1, "the scene has one pair")
				require.Equal(t, tc.sensor, h.activePairs()[0].Trigger())
				require.Zero(t, h.countBetween(tc.wantEnd, s.ball, s.floor))

				tc.part(s)
				h.tick()

				assert.Equal(t, 1, h.countBetween(tc.wantEnd, s.ball, s.floor),
					"the end is sent in the step that parts the pair")
				assert.Empty(t, h.activePairs(), "the pair is no longer listed")

				h.tickN(5)
				assert.Equal(t, 1, h.countBetween(tc.wantEnd, s.ball, s.floor), "the end is sent once")
			})
		}
	}
}
