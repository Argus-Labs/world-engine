package physics_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
)

// Sleep: bodies the game asks to sleep, piles that fall asleep and wake as one, and pairs that end
// with nothing else going on.

// TestSleepRequestIsHonoured asks a moving body to sleep. It sleeps where it is, with no
// velocity, and stays asleep.
func TestSleepRequestIsHonoured(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	flyer := h.spawnSpinning("flyer", 0, 10, 2, body(physics.BodyTypeDynamic, circle(0.4)))
	h.tickN(5)
	require.True(t, h.body(flyer).Awake)

	at := h.pos(flyer)

	h.editBody(flyer, func(pb *physics.Body2D) { pb.Awake = false })
	h.tickN(30)

	assert.False(t, h.body(flyer).Awake, "the body is asleep")
	assert.Equal(t, at, h.pos(flyer), "where it was asked to sleep")
	assert.Equal(t, physics.Velocity2D{}, h.velocity(flyer), "a sleeping body has no velocity")

	// A body spawned asleep sleeps where it is spawned.
	parked := body(physics.BodyTypeDynamic, circle(0.3))
	parked.Awake = false
	p := h.spawnMoving("parked", 5, 5, 3, 0, parked)
	h.tickN(10)

	assert.False(t, h.body(p).Awake)
	assert.Equal(t, vec(5, 5), h.pos(p))
	assert.Equal(t, physics.Velocity2D{}, h.velocity(p))

	// Waking it lets gravity take it.
	h.editBody(p, func(pb *physics.Body2D) { pb.Awake = true })
	h.tickN(10)
	assert.True(t, h.body(p).Awake)
	assert.Less(t, h.pos(p).Y, 5.0)
}

// buildSleepingStack stacks boxes on a dynamic plank that lies on the ground, and runs until all
// of it is asleep.
func buildSleepingStack(t *testing.T, h *worldHelper, height int) (world.Entity, []world.Entity) {
	t.Helper()

	h.spawn("floor", 0, -0.5, body(physics.BodyTypeStatic, box(20, 0.5)))
	plank := h.spawn("plank", 0, 0.25, body(physics.BodyTypeDynamic, box(3, 0.25)))

	boxes := make([]world.Entity, height)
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

// TestSleepingStackWakesWhenSupportIsRemoved removes the plank under a sleeping stack: the stack
// wakes and falls, in a world that was never restored and in one that was.
func TestSleepingStackWakesWhenSupportIsRemoved(t *testing.T) {
	t.Parallel()

	for _, restored := range []bool{false, true} {
		t.Run(fmt.Sprintf("restored=%v", restored), func(t *testing.T) {
			t.Parallel()

			h := newWorld(t)
			plank, boxes := buildSleepingStack(t, h, 5)
			top := h.pos(boxes[len(boxes)-1]).Y

			if restored {
				h.restore()
				h.tickN(3)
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

// TestStaticMovedFromUnderASleeperLeavesItAsleep pins the one way to part a pair that ends
// nothing. Box2D does not wake what rests on a static body it is asked to move, so the sleeper
// hangs where it slept and the pair stays in ActiveContacts, with no end, until something wakes
// the sleeper. A restore wakes every body, so it is one such thing.
func TestStaticMovedFromUnderASleeperLeavesItAsleep(t *testing.T) {
	t.Parallel()

	for _, wake := range []string{"velocity", "restore"} {
		t.Run(wake, func(t *testing.T) {
			t.Parallel()

			h := newWorld(t)
			floor := h.spawn("floor", 0, -0.5, body(physics.BodyTypeStatic, box(20, 0.5)))
			ball := h.spawn("ball", 0, 0.4, body(physics.BodyTypeDynamic, circle(0.4)))

			for range 600 {
				h.tick()

				if !h.body(ball).Awake {
					break
				}
			}

			require.False(t, h.body(ball).Awake)
			require.Len(t, h.activePairs(), 1)

			at := h.pos(ball)

			h.setPos(floor, 300, 300)
			h.tickN(10)

			assert.False(t, h.body(ball).Awake, "the ball is still asleep")
			assert.Equal(t, at, h.pos(ball), "the ball has not moved")
			assert.Len(t, h.activePairs(), 1, "the pair is still listed")
			assert.Zero(t, h.countBetween(contactEnd, ball, floor), "no end is sent")

			if wake == "restore" {
				h.restore()
			} else {
				h.setVel(ball, 0, 1)
			}

			h.tick()

			assert.True(t, h.body(ball).Awake)
			assert.Equal(t, 1, h.countBetween(contactEnd, ball, floor), "waking the ball ends the pair")
			assert.Empty(t, h.activePairs())
		})
	}
}

// TestLonePairEndsInTheStepThatPartsIt covers the ways a pair can end with nothing else going on
// in the scene. The step lists the touching pairs only when Box2D reported an event or the space
// changed something itself, so each of these has to be one or the other: a pair that ended
// unnoticed would stay in ActiveContacts and its end would never be sent. Every case is a world
// of its own with one pair in it, so that no other pair's event can cover for a missing one.
func TestLonePairEndsInTheStepThatPartsIt(t *testing.T) {
	t.Parallel()

	type scene struct {
		h           *worldHelper
		floor, ball world.Entity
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
			part:    func(s scene) { s.h.editBody(s.ball, func(pb *physics.Body2D) { pb.Active = false }) },
			wantEnd: contactEnd,
		},
		{
			name:    "sleeping ball deactivated",
			sleep:   true,
			part:    func(s scene) { s.h.editBody(s.ball, func(pb *physics.Body2D) { pb.Active = false }) },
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
				name += "/after a restore"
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
					// A restore wakes every body: wait for the ball to fall asleep again.
					h.restore()
					h.tickN(3)

					for range 600 {
						if !tc.sleep || !h.body(s.ball).Awake {
							break
						}

						h.tick()
					}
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
