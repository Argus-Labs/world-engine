package physics_test

import (
	"bytes"
	"io"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/worldtest"
)

// directGame exercises physics.NewDirectSpace without importing world/bag.
type directGame struct {
	space     *physics.Space
	poses     world.SyncMap[world.ID, physics.Transform2D]
	hasPoses  bool
	before    func(ctx *world.Context)
	afterStep func(ctx *world.Context, contacts physics.Contacts)
	last      physics.Contacts
}

func newDirectGameFactory(opts ...physics.Option) func(*world.Registry) *directGame {
	return func(reg *world.Registry) *directGame {
		return &directGame{
			space: physics.NewDirectSpace(reg, opts...),
		}
	}
}

func newDirectPublicPoseGame(reg *world.Registry) *directGame {
	poses := world.NewSyncMap[world.ID, physics.Transform2D](reg, "direct.Pose")

	return &directGame{
		poses:    poses,
		hasPoses: true,
		space: physics.NewDirectSpace(reg,
			physics.WithGravity(vec(0, -10)),
			physics.WithPublicTransforms(poses),
		),
	}
}

func (g *directGame) Update(ctx *world.Context) {
	if g.before != nil {
		g.before(ctx)
	}

	c := g.space.Step(ctx)
	g.last = physics.Contacts{
		Begin:        append([]physics.Contact(nil), c.Begin...),
		End:          append([]physics.Contact(nil), c.End...),
		TriggerBegin: append([]physics.Contact(nil), c.TriggerBegin...),
		TriggerEnd:   append([]physics.Contact(nil), c.TriggerEnd...),
	}

	if g.afterStep != nil {
		g.afterStep(ctx, g.last)
	}
}

func (g *directGame) Close() error {
	g.space.Close()
	return nil
}

func (g *directGame) Snapshot(w io.Writer) error {
	return g.space.Encode(w)
}

func (g *directGame) Restore(r io.Reader) error {
	return g.space.Decode(r)
}

func TestDirectSpaceBodyLifecycleAndContacts(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, newDirectGameFactory(physics.WithGravity(vec(0, -10))), world.Options{TickRate: 60})
	g := h.Game()

	var floor, ball, gate, angled world.ID

	h.Do(func(ctx *world.Context) {
		floor = ctx.NextID()
		ball = ctx.NextID()
		gate = ctx.NextID()
		angled = ctx.NextID()

		// Zero IDs and missing IDs are safe no-ops.
		g.space.SetBody(0, vec(1, 2), vec(3, 4), ground(5))
		g.space.Attach(0, physics.Transform2D{Position: vec(1, 2)}, physics.Velocity2D{}, ground(5))
		g.space.RemoveBody(0)
		g.space.RemoveBody(world.ID(9999))
		g.space.SetPos(world.ID(9999), vec(1, 1))
		g.space.SetVel(world.ID(9999), vec(1, 1))
		assert.False(t, g.space.HasBody(0))
		assert.False(t, g.space.HasBody(ball))

		_, ok := g.space.Pos(ball)
		assert.False(t, ok)
		_, ok = g.space.Vel(ball)
		assert.False(t, ok)

		g.space.SetBody(floor, vec(0, -1), vec(0, 0), ground(10))
		g.space.SetBody(ball, vec(0, 0.45), vec(0, 0), body(physics.BodyTypeDynamic, circle(0.5)))
		// Place sensor above floor (Y in [0.2, 1.2]) so it overlaps ball without touching floor.
		g.space.SetBody(gate, vec(0, 0.7), vec(0, 0), body(physics.BodyTypeStatic, asSensor(box(1, 0.5))))

		// Attach also auto-tracks on a direct space (e.g. rotated static boxes).
		g.space.Attach(
			angled,
			physics.Transform2D{Position: vec(20, 0), Rotation: 0.75},
			physics.Velocity2D{Angular: 1.5},
			body(physics.BodyTypeStatic, box(1, 1)),
		)
	})

	assert.True(t, g.space.HasBody(floor))
	assert.True(t, g.space.HasBody(ball))
	assert.True(t, g.space.HasBody(gate))
	assert.True(t, g.space.HasBody(angled))

	// SetPos preserves rotation; SetVel preserves angular velocity.
	h.Do(func(*world.Context) {
		g.space.SetPos(angled, vec(22, 3))
		g.space.SetVel(angled, vec(4, 5))
	})

	gotPos, ok := g.space.Pos(angled)
	require.True(t, ok)
	assert.Equal(t, vec(22, 3), gotPos)

	gotTr, ok := g.space.Transforms.Get(angled)
	require.True(t, ok)
	assert.InDelta(t, 0.75, gotTr.Rotation, 1e-12)

	gotVel, ok := g.space.Vel(angled)
	require.True(t, ok)
	assert.Equal(t, vec(4, 5), gotVel)

	gotV, ok := g.space.Velocities.Get(angled)
	require.True(t, ok)
	assert.InDelta(t, 1.5, gotV.Angular, 1e-12)

	// Step builds Box2D bodies and reports solid + sensor contact begins.
	h.Tick()
	require.Len(t, g.last.Begin, 1)
	assert.True(t, g.last.Begin[0].Involves(ball) && g.last.Begin[0].Involves(floor))
	require.Len(t, g.last.TriggerBegin, 1)
	assert.True(t, g.last.TriggerBegin[0].Involves(ball) && g.last.TriggerBegin[0].Involves(gate))
	assert.Equal(t, ball, g.space.Raycast(physics.RaycastRequest{Origin: vec(0, 5), End: vec(0, -5)}).Entity)

	// Updating an existing body via SetBody replaces pos/vel/body cleanly.
	h.Do(func(*world.Context) {
		g.space.SetBody(ball, vec(0, 0.45), vec(2, 0), body(physics.BodyTypeDynamic, circle(0.5)))
	})

	v, ok := g.space.Vel(ball)
	require.True(t, ok)
	assert.Equal(t, vec(2, 0), v)

	// RemoveBody destroys the Box2D body immediately before the next Step.
	h.Do(func(*world.Context) {
		g.space.RemoveBody(ball)
	})
	assert.False(t, g.space.HasBody(ball))
	_, ok = g.space.Pos(ball)
	assert.False(t, ok)
	assert.Equal(t, floor, g.space.Raycast(physics.RaycastRequest{Origin: vec(0, 5), End: vec(0, -5)}).Entity)

	// Next Step reports End and TriggerEnd for the removed body.
	h.Tick()
	require.Len(t, g.last.End, 1)
	assert.True(t, g.last.End[0].Involves(ball) && g.last.End[0].Involves(floor))
	require.Len(t, g.last.TriggerEnd, 1)
	assert.True(t, g.last.TriggerEnd[0].Involves(ball) && g.last.TriggerEnd[0].Involves(gate))
	assert.Empty(t, g.space.Touching())

	// Removing again is a safe no-op.
	h.Do(func(*world.Context) {
		g.space.RemoveBody(ball)
	})
}

func TestDirectSpaceForEachMoved(t *testing.T) {
	t.Parallel()

	type actor struct {
		pos physics.Vec2
		vel physics.Vec2
	}

	h := worldtest.New(t, newDirectGameFactory(physics.WithGravity(vec(0, -10))), world.Options{TickRate: 60})
	g := h.Game()

	actors := make(map[world.ID]*actor)

	var floor, dynA, dynB, kin, manual world.ID

	h.Do(func(ctx *world.Context) {
		floor = ctx.NextID()
		dynA = ctx.NextID()
		kin = ctx.NextID()
		manual = ctx.NextID()
		dynB = ctx.NextID()

		g.space.SetBody(floor, vec(0, -1), vec(0, 0), ground(20))
		// Add dynB before dynA to prove ForEachMoved still orders deterministically by world.ID.
		g.space.SetBody(dynB, vec(5, 8), vec(1, 0), body(physics.BodyTypeDynamic, circle(0.5)))
		g.space.SetBody(dynA, vec(-5, 0.5), vec(0, 0), body(physics.BodyTypeDynamic, circle(0.5)))
		g.space.SetBody(kin, vec(0, 5), vec(3, 0), body(physics.BodyTypeKinematic, box(0.5, 0.5)))
		g.space.SetBody(manual, vec(10, 5), vec(0, 0), body(physics.BodyTypeManual, circle(0.5)))

		for _, id := range []world.ID{floor, dynA, dynB, kin, manual} {
			p, _ := g.space.Pos(id)
			actors[id] = &actor{pos: p}
		}
	})

	// Move manual body manually before Step: manual bodies must NOT be yielded by ForEachMoved.
	h.Do(func(*world.Context) {
		g.space.SetPos(manual, vec(11, 5))
	})

	h.Tick()

	// nil callback is a safe no-op.
	g.space.ForEachMoved(nil)

	var seenIDs []world.ID

	g.space.ForEachMoved(func(id world.ID, pos, vel physics.Vec2) {
		seenIDs = append(seenIDs, id)
		if a, ok := actors[id]; ok {
			a.pos = pos
			a.vel = vel
		}
	})

	// Static and manual excluded; dynamic and kinematic yielded in ascending world.ID order.
	assert.Equal(t, []world.ID{dynA, kin, dynB}, seenIDs)

	for _, id := range seenIDs {
		wantPos, _ := g.space.Pos(id)
		wantVel, _ := g.space.Vel(id)
		assert.Equal(t, wantPos, actors[id].pos)
		assert.Equal(t, wantVel, actors[id].vel)
	}

	// Second call in the same tick yields identical results.
	var secondIDs []world.ID

	g.space.ForEachMoved(func(id world.ID, _, _ physics.Vec2) {
		secondIDs = append(secondIDs, id)
	})
	assert.Equal(t, seenIDs, secondIDs)

	// Explicitly putting a moving dynamic body to sleep zeroes its velocity and reports it once.
	h.Do(func(*world.Context) {
		if pb, ok := g.space.Bodies.Mut(dynB); ok {
			pb.Awake = false
		}
	})
	h.Tick()

	var sleptVel physics.Vec2

	var sawSlept bool

	g.space.ForEachMoved(func(id world.ID, _, vel physics.Vec2) {
		if id == dynB {
			sawSlept = true
			sleptVel = vel
		}
	})
	assert.True(t, sawSlept, "explicitly slept moving body reports zeroed velocity")
	assert.Equal(t, vec(0, 0), sleptVel)

	// Stop kinematic body and let dynA settle and fall asleep; ForEachMoved becomes empty.
	h.Do(func(*world.Context) {
		g.space.SetVel(kin, vec(0, 0))
	})
	h.TickN(240)

	pbA, _ := g.space.Bodies.Get(dynA)
	require.False(t, pbA.Awake, "dynA should be asleep")

	h.Tick()

	movedAfterSleep := 0

	g.space.ForEachMoved(func(_ world.ID, _, _ physics.Vec2) {
		movedAfterSleep++
	})
	assert.Zero(t, movedAfterSleep, "sleeping, static, and stopped bodies produce no moved callbacks")
}

func TestDirectSpaceEncodeDecodeAndRestore(t *testing.T) {
	t.Parallel()

	factory := newDirectGameFactory(physics.WithGravity(vec(0, -10)))
	kept := worldtest.New(t, factory, world.Options{TickRate: 60})
	restored := worldtest.New(t, factory, world.Options{TickRate: 60})

	type ids struct {
		floor, resting, falling, cart, gate, floater world.ID
	}

	spawnScene := func(h *worldtest.Harness[*directGame]) ids {
		var s ids

		h.Do(func(ctx *world.Context) {
			s.floor = ctx.NextID()
			s.resting = ctx.NextID()
			s.falling = ctx.NextID()
			s.cart = ctx.NextID()
			s.gate = ctx.NextID()
			s.floater = ctx.NextID()

			sp := h.Game().space
			sp.SetBody(s.floor, vec(0, -1), vec(0, 0), ground(20))
			sp.SetBody(s.resting, vec(-6, 0.5), vec(0, 0), body(physics.BodyTypeDynamic, box(0.5, 0.5)))
			sp.Attach(
				s.falling,
				physics.Transform2D{Position: vec(0, 50), Rotation: 0.3},
				physics.Velocity2D{Linear: vec(0.5, 0), Angular: 2.0},
				body(physics.BodyTypeDynamic, circle(0.5)),
			)
			sp.SetBody(s.cart, vec(-5, 3), vec(1.5, 0), body(physics.BodyTypeKinematic, box(0.5, 0.5)))
			sp.SetBody(s.gate, vec(8, 5), vec(0, 0), body(physics.BodyTypeStatic, asSensor(box(2, 2))))
			sp.SetBody(s.floater, vec(8, 5), vec(0, 0), zeroG(circle(0.5)))
		})

		return s
	}

	kIDs := spawnScene(kept)
	rIDs := spawnScene(restored)

	kept.TickN(120)
	restored.TickN(120)

	// Confirm resting box and floater are touching and asleep before snapshot.
	pbRest, _ := restored.Game().space.Bodies.Get(rIDs.resting)
	require.False(t, pbRest.Awake, "resting box fell asleep before snapshot")
	require.Len(t, restored.Game().space.Touching(), 2)

	// Single-call SnapshotAndRestore (game Snapshot/Restore ONLY calls space.Encode/Decode!).
	oldWorld := restored.World()
	restored = restored.SnapshotAndRestore()

	require.NoError(t, oldWorld.Close())

	rsp := restored.Game().space

	// OnRestore rebuilt Box2D immediately: queries work BEFORE the first post-restore Step.
	assert.True(t, rsp.HasBody(rIDs.resting))
	assert.Equal(t, rIDs.resting, rsp.Raycast(physics.RaycastRequest{Origin: vec(-6, 5), End: vec(-6, -5)}).Entity)

	movedBeforeStep := 0

	rsp.ForEachMoved(func(_ world.ID, _, _ physics.Vec2) { movedBeforeStep++ })
	assert.Zero(t, movedBeforeStep, "restore clears moved list")

	// Next steps must NOT re-fire Contact.Begin / TriggerBegin and must match unrestored twin.
	for range 30 {
		kept.Tick()
		restored.Tick()

		assert.Empty(t, restored.Game().last.Begin, "no spurious Begin after restore")
		assert.Empty(t, restored.Game().last.TriggerBegin, "no spurious TriggerBegin after restore")
		assert.Empty(t, restored.Game().last.End, "no spurious End after restore")
		assert.Empty(t, restored.Game().last.TriggerEnd, "no spurious TriggerEnd after restore")

		for _, pair := range [][2]world.ID{{kIDs.falling, rIDs.falling}, {kIDs.cart, rIDs.cart}} {
			aTr, _ := kept.Game().space.Transforms.Get(pair[0])
			bTr, _ := rsp.Transforms.Get(pair[1])
			aV, _ := kept.Game().space.Velocities.Get(pair[0])
			bV, _ := rsp.Velocities.Get(pair[1])

			assert.InDelta(t, aTr.Position.X, bTr.Position.X, 1e-9)
			assert.InDelta(t, aTr.Position.Y, bTr.Position.Y, 1e-9)
			assert.InDelta(t, aTr.Rotation, bTr.Rotation, 1e-9)
			assert.InDelta(t, aV.Linear.X, bV.Linear.X, 1e-9)
			assert.InDelta(t, aV.Linear.Y, bV.Linear.Y, 1e-9)
			assert.InDelta(t, aV.Angular, bV.Angular, 1e-9)
		}
	}

	// Moving floater out of sensor gate ends the trigger cleanly once.
	restored.Do(func(*world.Context) {
		rsp.SetPos(rIDs.floater, vec(30, 30))
	})
	restored.Tick()
	require.Len(t, restored.Game().last.TriggerEnd, 1)
	assert.True(t, restored.Game().last.TriggerEnd[0].Involves(rIDs.floater))
}

func TestDirectSpaceEncodeDecodeErrorsAndEmptyOverwrite(t *testing.T) {
	t.Parallel()

	// Encode an empty direct space.
	emptySpace := physics.NewDirectSpace(nil)

	var emptyBuf bytes.Buffer
	require.NoError(t, emptySpace.Encode(&emptyBuf))

	// Populate a live direct space, then decode the empty snapshot over it.
	h := worldtest.New(t, newDirectGameFactory(physics.WithGravity(vec(0, -10))), world.Options{TickRate: 60})
	sp := h.Game().space

	h.Do(func(ctx *world.Context) {
		sp.SetBody(ctx.NextID(), vec(0, -1), vec(0, 0), ground(10))
		sp.SetBody(ctx.NextID(), vec(0, 0.45), vec(0, 0), body(physics.BodyTypeDynamic, circle(0.5)))
	})
	h.Tick()
	require.Len(t, sp.Touching(), 1)
	require.True(t, sp.Raycast(physics.RaycastRequest{Origin: vec(0, 5), End: vec(0, -5)}).Hit)

	require.NoError(t, sp.Decode(bytes.NewReader(emptyBuf.Bytes())))
	assert.Zero(t, sp.Bodies.Len(), "decoding empty snapshot clears bodies")
	assert.Empty(t, sp.Touching(), "decoding empty snapshot clears active contacts")
	assert.False(t, sp.Raycast(physics.RaycastRequest{Origin: vec(0, 5), End: vec(0, -5)}).Hit,
		"decoding drops stale Box2D world")

	// External-bag snapshot (1-element ActiveContacts) must be rejected by direct space Decode.
	ext := newWorld(t)

	var extBuf bytes.Buffer
	require.NoError(t, ext.space().Encode(&extBuf))

	// Valid empty bag + valid contacts with trailing garbage byte.
	trailing := append(append([]byte(nil), emptyBuf.Bytes()...), 0x00)

	// Valid 2-element array with bad bag bytes and valid contacts bytes.
	var badBag []byte

	badBag = msgpack.AppendArrayHeader(badBag, 2)
	badBag = msgpack.AppendBytes(badBag, []byte{0xc2})
	badBag = msgpack.AppendBytes(badBag, extBuf.Bytes())

	// Valid 2-element array with valid bag bytes and bad contacts bytes.
	var badContacts []byte

	badContacts = msgpack.AppendArrayHeader(badContacts, 2)
	badContacts = msgpack.AppendBytes(badContacts, []byte{0x92, 0x90, 0x90})
	badContacts = msgpack.AppendBytes(badContacts, []byte{0xc2})

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"bad_header", []byte{0xc2}},
		{"external_space_payload", extBuf.Bytes()},
		{"truncated_array", []byte{0x92, 0xc4, 0x00}},
		{"trailing_bytes", trailing},
		{"corrupt_bag", badBag},
		{"corrupt_contacts", badContacts},
	} {
		err := sp.Decode(bytes.NewReader(tc.raw))
		require.ErrorIs(t, err, physics.ErrCorruptSnapshot, tc.name)
	}

	assert.Panics(t, func() {
		physics.NewDirectSpace(nil, physics.WithGravity(vec(math.NaN(), 0)))
	})
}

func TestDirectSpaceResetCommitAndPublicTransforms(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, newDirectPublicPoseGame, world.Options{TickRate: 60})
	g := h.Game()

	var floor, ball world.ID

	h.Do(func(ctx *world.Context) {
		floor = ctx.NextID()
		ball = ctx.NextID()

		g.space.SetBody(floor, vec(0, -1), vec(0, 0), ground(10))
		g.space.SetBody(ball, vec(0, 0.45), vec(0, 0), body(physics.BodyTypeDynamic, circle(0.5)))
	})
	h.Tick()

	require.Len(t, g.space.Touching(), 1)
	assert.True(t, g.poses.Has(floor))
	assert.True(t, g.poses.Has(ball))

	// Churn bodies across ticks to exercise OnCommit compaction.
	for range 20 {
		var tmp world.ID

		h.Do(func(ctx *world.Context) {
			tmp = ctx.NextID()
			g.space.SetBody(tmp, vec(10, 10), vec(0, 0), zeroG(circle(0.5)))
		})
		h.Tick()
		assert.True(t, g.poses.Has(tmp))

		h.Do(func(*world.Context) {
			g.space.RemoveBody(tmp)
		})
		assert.False(t, g.poses.Has(tmp), "RemoveBody immediately deletes public transform")
		h.Tick()
	}

	assert.Equal(t, 2, g.space.Bodies.Len())
	assert.Equal(t, 2, g.poses.Len())

	// RequestReset drops Box2D world, clears internal bag tables, contacts, moved list, and poses.
	g.before = func(ctx *world.Context) { ctx.RequestReset() }

	h.Tick()

	g.before = nil

	require.Nil(t, physics.WorldOf(g.space))
	assert.Zero(t, g.space.Bodies.Len())
	assert.Empty(t, g.space.Touching())
	assert.Zero(t, g.poses.Len())

	movedAfterReset := 0

	g.space.ForEachMoved(func(_ world.ID, _, _ physics.Vec2) { movedAfterReset++ })
	assert.Zero(t, movedAfterReset)

	// Next tick reports no spurious End for wiped pairs and fresh bodies work cleanly.
	h.Tick()
	assert.Empty(t, g.last.End)

	var floor2, ball2 world.ID

	h.Do(func(ctx *world.Context) {
		floor2 = ctx.NextID()
		ball2 = ctx.NextID()

		g.space.SetBody(floor2, vec(0, -1), vec(0, 0), ground(10))
		g.space.SetBody(ball2, vec(0, 0.45), vec(0, 0), body(physics.BodyTypeDynamic, circle(0.5)))
	})
	h.Tick()
	require.Len(t, g.last.Begin, 1)
	assert.True(t, g.last.Begin[0].Involves(ball2) && g.last.Begin[0].Involves(floor2))
}

func TestDirectRemoveBodyPreservesExternalBagEntity(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	floor := h.spawn("floor", 0, groundY, ground(10))
	ball := h.spawn("ball", 0, 0.45, body(physics.BodyTypeDynamic, circle(0.5)))
	h.tickN(3)
	require.Equal(t, 1, h.countBetween(contactBegin, ball, floor))

	// RemoveBody on an external-bag Space must remove the physics body immediately without
	// destroying the entity in the external bag.
	h.do(func(*world.Context) {
		h.space().RemoveBody(ball)
	})
	assert.False(t, h.space().HasBody(ball))
	assert.True(t, h.alive(ball), "external bag entity must remain alive")
	assert.Equal(t, floor, h.raycast(0, 5, 0, -5, nil).Entity, "Box2D body removed immediately")

	h.tick()
	assert.Equal(t, 1, h.countBetween(contactEnd, ball, floor))
}

func TestSweepMoveWallsCornersAndEdgeCases(t *testing.T) {
	t.Parallel()

	const (
		catWall   uint64 = 1 << 0
		catPlayer uint64 = 1 << 1
		catEnemy  uint64 = 1 << 2
		catSensor uint64 = 1 << 3
		radius           = 0.5
		skin             = 0.25
	)

	wallFilter := physics.QueryFilter{CategoryBits: catPlayer, MaskBits: catWall}

	newSweepHarness := func(t *testing.T) *worldtest.Harness[*directGame] {
		t.Helper()
		return worldtest.New(t, newDirectGameFactory(physics.WithGravity(vec(0, 0))), world.Options{TickRate: 60})
	}

	t.Run("unobstructed_and_unstepped", func(t *testing.T) {
		t.Parallel()

		h := newSweepHarness(t)
		sp := h.Game().space

		// Before first Step (no Box2D world yet), SweepMove moves unobstructed.
		got, norm, hit := sp.SweepMove(vec(1, 2), vec(3, 4), radius, skin, 3, physics.QueryFilter{})
		assert.False(t, hit)
		assert.Equal(t, vec(0, 0), norm)
		assert.Equal(t, vec(4, 6), got)

		// After Step in an empty space, same unobstructed move.
		h.Tick()

		got, norm, hit = sp.SweepMove(vec(1, 2), vec(3, 4), radius, skin, 0, physics.QueryFilter{})
		assert.False(t, hit)
		assert.Equal(t, vec(0, 0), norm)
		assert.Equal(t, vec(4, 6), got)
	})

	t.Run("perpendicular_and_diagonal_wall_slide", func(t *testing.T) {
		t.Parallel()

		h := newSweepHarness(t)
		sp := h.Game().space

		// Vertical wall spanning X in [4.5, 5.5], Y in [-5, 5].
		h.Do(func(ctx *world.Context) {
			wallShape := withFilter(box(0.5, 5.0), catWall, catPlayer|catEnemy, 0)
			sp.SetBody(ctx.NextID(), vec(5, 0), vec(0, 0), body(physics.BodyTypeStatic, wallShape))
		})
		h.Tick()

		// Perpendicular move into wall stops at X = 4.5 - radius = 4.0 with outward normal (-1, 0).
		perp, norm, hit := sp.SweepMove(vec(3, 0), vec(3, 0), radius, skin, 3, wallFilter)
		require.True(t, hit)
		assert.InDelta(t, 4.5-radius, perp.X, 0.02)
		assert.InDelta(t, 0.0, perp.Y, 0.02)
		assert.InDelta(t, -1.0, norm.X, 0.01)
		assert.InDelta(t, 0.0, norm.Y, 0.01)

		// Diagonal move into wall slides smoothly along +Y while staying outside reduced-radius
		// clearance (4.5 - (radius - skin) = 4.25).
		diag, norm, hit := sp.SweepMove(vec(3, 0), vec(3, 2), radius, skin, 3, wallFilter)
		require.True(t, hit)
		assert.LessOrEqual(t, diag.X, 4.5-(radius-skin)+0.01)
		assert.GreaterOrEqual(t, diag.X, 4.5-radius-0.02)
		assert.Greater(t, diag.Y, 1.5, "slide must preserve tangential Y progress")
		assert.InDelta(t, -1.0, norm.X, 0.01)
		assert.InDelta(t, 0.0, norm.Y, 0.01)

		// maxSlides <= 0 defaults to 3 and produces identical slide.
		diagDef, normDef, hitDef := sp.SweepMove(vec(3, 0), vec(3, 2), radius, skin, 0, wallFilter)
		assert.Equal(t, hit, hitDef)
		assert.Equal(t, norm, normDef)
		assert.Equal(t, diag, diagDef)

		// maxSlides == 1 stops at first contact without sliding.
		noSlide, _, hitOne := sp.SweepMove(vec(3, 0), vec(3, 2), radius, skin, 1, wallFilter)
		require.True(t, hitOne)
		assert.Less(t, noSlide.Y, diag.Y-0.5, "maxSlides=1 stops at initial contact without sliding")
	})

	t.Run("inside_90_degree_corner", func(t *testing.T) {
		t.Parallel()

		h := newSweepHarness(t)
		sp := h.Game().space

		// Right wall: left face at X=4.5. Top wall: bottom face at Y=2.5.
		h.Do(func(ctx *world.Context) {
			wallShapeV := withFilter(box(0.5, 5.0), catWall, catPlayer, 0)
			wallShapeH := withFilter(box(5.0, 0.5), catWall, catPlayer, 0)

			sp.SetBody(ctx.NextID(), vec(5, 0), vec(0, 0), body(physics.BodyTypeStatic, wallShapeV))
			sp.SetBody(ctx.NextID(), vec(0, 3), vec(0, 0), body(physics.BodyTypeStatic, wallShapeH))
		})
		h.Tick()

		// Move rightward & upward so we hit the right wall first, then slide up into the top wall.
		got, norm, hit := sp.SweepMove(vec(3, 0), vec(4, 5), radius, skin, 3, wallFilter)
		require.True(t, hit)
		assert.LessOrEqual(t, got.X, 4.5-(radius-skin)+0.01, "stopped outside right wall reduced radius")
		assert.GreaterOrEqual(t, got.X, 4.5-radius-0.02, "did not back off past right wall radius")
		assert.InDelta(t, 2.5-radius, got.Y, 0.02, "slid up to top wall clearance")
		assert.InDelta(t, 0.0, norm.X, 0.01)
		assert.InDelta(t, -1.0, norm.Y, 0.01)
	})

	t.Run("obtuse_angled_corridor_and_acute_wedge", func(t *testing.T) {
		t.Parallel()

		h := newSweepHarness(t)
		sp := h.Game().space

		// Right wall (X=4.5) meeting a 45-degree diagonal wall that deflects upward-left (-X, +Y).
		// Wait: to keep slide.Dot(originalMove) > 0, angle wall by -45 deg so moving (+X, +Y) slides
		// up the vertical wall then diagonally up-left? Let's angle wall 2 so a move of (+3, +4)
		// hits wall 1 (normal (-1, 0)), slides (+Y), hits wall 2 (normal (-sin(30), -cos(30))? No,
		// normal (+sin(30), -cos(30)) deflects (+Y) into (+X, +Y)!
		// Even simpler: wall 1 is horizontal bottom-facing at Y=2 (normal (0, -1)) and wall 2 is
		// tilted 30 degrees (from (0, 2) to (6, 5.46)), wait: inside angle > 90 deg:
		// Chain with 2 segments forming a 135-degree obtuse turn:
		// Segment 1: (4.5, -4) -> (4.5, 1) (vertical wall, normal (-1, 0))
		// Segment 2: (4.5, 1) -> (1.5, 4) (45-deg wall, normal (-0.707, -0.707))
		// Moving (+4, +6) from (3, 0): hits seg 1 (x=4.5), slides +Y, hits seg 2, slides (-X, +Y)
		// where (-1, +1) . (+4, +6) = +2 > 0!
		h.Do(func(ctx *world.Context) {
			// Counter-clockwise chain puts solid side on the right of travel:
			// Going up along X=4.5 then up-left to (1.5, 4), solid is on right -> inward normal (-1, 0).
			// Wait: in Box2D, chain solid side is to the RIGHT of (p[i] -> p[i+1])? No, Box2D chain
			// normals point to the RIGHT of p[i] -> p[i+1] (CW loop has inward normals, CCW has outward).
			// Let's use two static boxes so orientation is unambiguous and two-sided!
			w1 := withFilter(box(0.5, 3.0), catWall, catPlayer, 0)
			sp.SetBody(ctx.NextID(), vec(5.0, -2.0), vec(0, 0), body(physics.BodyTypeStatic, w1))

			// 45-degree wall placed above-right so its inner face goes through (4.5, 1.0) toward (1.5, 4.0).
			// Center offset along outward normal (+0.707, +0.707) by half-thickness 0.5 from midpoint (3.0, 2.5).
			d := 0.5 * math.Sqrt2
			w2 := withFilter(box(3.0, 0.5), catWall, catPlayer, 0)
			sp.Attach(
				ctx.NextID(),
				physics.Transform2D{Position: vec(3.0+d*0.5, 2.5+d*0.5), Rotation: -math.Pi / 4},
				physics.Velocity2D{},
				body(physics.BodyTypeStatic, w2),
			)
		})
		h.Tick()

		// Move (+4, +6) from (3, -2): hits vertical wall at X=4.5, slides +Y, hits 45-deg wall,
		// then deflects up-left along the 45-deg wall!
		got, _, hit := sp.SweepMove(vec(3, -2), vec(4, 6), radius, skin, 3, wallFilter)
		require.True(t, hit)
		assert.Less(t, got.X, 4.5-radius+0.05, "must stay left of vertical wall")
		assert.Greater(t, got.Y, 1.0, "must slide past corner along angled wall")
		assert.Less(t, got.X, 3.8, "3rd iteration must deflect left along obtuse wall")

		// Acute V-wedge: two walls converging into a sharp pocket at (20, 0).
		h.Do(func(ctx *world.Context) {
			wTop := withFilter(box(4.0, 0.25), catWall, catPlayer, 0)
			wBot := withFilter(box(4.0, 0.25), catWall, catPlayer, 0)

			sp.Attach(
				ctx.NextID(),
				physics.Transform2D{Position: vec(18, 1.2), Rotation: -0.3},
				physics.Velocity2D{},
				body(physics.BodyTypeStatic, wTop),
			)
			sp.Attach(
				ctx.NextID(),
				physics.Transform2D{Position: vec(18, -1.2), Rotation: 0.3},
				physics.Velocity2D{},
				body(physics.BodyTypeStatic, wBot),
			)
		})
		h.Tick()

		wedgePos, _, wedgeHit := sp.SweepMove(vec(15, 0.2), vec(8, 0), radius, skin, 3, wallFilter)
		require.True(t, wedgeHit)
		assert.GreaterOrEqual(t, wedgePos.X, 15.0, "must not bounce backward out of acute wedge")
		assert.Less(t, wedgePos.X, 20.5, "must not tunnel through acute wedge apex")
	})

	t.Run("circular_chain_cage_and_shallow_seam", func(t *testing.T) {
		t.Parallel()

		h := newSweepHarness(t)
		sp := h.Game().space

		// Clockwise static chain loop of radius 8 centered at origin (faces inward).
		const segs = 32

		pts := make([]physics.Vec2, segs)
		for i := range segs {
			angle := -2.0 * math.Pi * float64(i) / float64(segs)
			pts[i] = vec(8.0*math.Cos(angle), 8.0*math.Sin(angle))
		}

		h.Do(func(ctx *world.Context) {
			cage := withFilter(chainLoop(pts...), catWall, catPlayer, 0)
			sp.SetBody(ctx.NextID(), vec(0, 0), vec(0, 0), body(physics.BodyTypeStatic, cage))
		})
		h.Tick()

		// Sweep outward from inside the ring: must remain contained inside radius - actorRadius.
		got, norm, hit := sp.SweepMove(vec(6.5, 0), vec(4, 0), radius, skin, 3, wallFilter)
		require.True(t, hit)
		assert.LessOrEqual(t, got.X, 8.0-radius+0.05)
		assert.Less(t, norm.X, -0.9, "inward normal points back toward center")

		// Tiny diagonal glide right into a shallow curved seam triggers the shallow-seam path cleanly.
		seamPos, _, seamHit := sp.SweepMove(vec(7.45, 0.0), vec(0.3, 0.15), radius, skin, 3, wallFilter)
		require.True(t, seamHit)
		assert.LessOrEqual(t, math.Hypot(seamPos.X, seamPos.Y), 8.0-radius+0.1)
	})

	t.Run("filters_sensors_and_skin_raycast_fallback", func(t *testing.T) {
		t.Parallel()

		h := newSweepHarness(t)
		sp := h.Game().space

		h.Do(func(ctx *world.Context) {
			// Player-only solid wall at X=5 (left face 4.5).
			playerWall := withFilter(box(0.5, 5.0), catWall, catPlayer, 0)
			sp.SetBody(ctx.NextID(), vec(5, 0), vec(0, 0), body(physics.BodyTypeStatic, playerWall))

			// Sensor gate at X=2 (left face 1.5).
			sensorGate := withFilter(asSensor(box(0.5, 5.0)), catSensor, catPlayer|catEnemy, 0)
			sp.SetBody(ctx.NextID(), vec(2, 0), vec(0, 0), body(physics.BodyTypeStatic, sensorGate))
		})
		h.Tick()

		// Zero QueryFilter hits solid wall and skips sensor.
		got, _, hit := sp.SweepMove(vec(0, 0), vec(6, 0), radius, skin, 3, physics.QueryFilter{})
		require.True(t, hit)
		assert.InDelta(t, 4.5-radius, got.X, 0.02)

		// IncludeSensors: true stops at sensor gate (1.5 - radius = 1.0).
		gotSens, _, hitSens := sp.SweepMove(vec(0, 0), vec(6, 0), radius, skin, 3,
			physics.QueryFilter{IncludeSensors: true})
		require.True(t, hitSens)
		assert.InDelta(t, 1.5-radius, gotSens.X, 0.02)

		// MaskBits-only filter defaults CategoryBits to all bits and hits the wall.
		gotMaskOnly, _, hitMaskOnly := sp.SweepMove(vec(0, 0), vec(6, 0), radius, skin, 3,
			physics.QueryFilter{MaskBits: catWall})
		require.True(t, hitMaskOnly)
		assert.InDelta(t, 4.5-radius, gotMaskOnly.X, 0.02)

		// Bidirectional filter: enemy passes through player-only wall.
		gotEnemy, _, hitEnemy := sp.SweepMove(vec(0, 0), vec(6, 0), radius, skin, 3,
			physics.QueryFilter{CategoryBits: catEnemy, MaskBits: catWall})
		assert.False(t, hitEnemy)
		assert.Equal(t, vec(6, 0), gotEnemy)

		// skinWidth == 0 works cleanly.
		gotZeroSkin, _, hitZeroSkin := sp.SweepMove(vec(3, 0), vec(3, 0), radius, 0, 3, wallFilter)
		require.True(t, hitZeroSkin)
		assert.InDelta(t, 4.5-radius, gotZeroSkin.X, 0.02)

		// radius <= skinWidth falls back to Raycast with skinWidth clearance.
		gotThin, _, hitThin := sp.SweepMove(vec(3, 0), vec(3, 0), 0.2, 0.25, 3, wallFilter)
		require.True(t, hitThin)
		assert.InDelta(t, 4.5-0.25, gotThin.X, 0.02)

		// radius == 0, skinWidth == 0 falls back to pure Raycast.
		gotRay, _, hitRay := sp.SweepMove(vec(3, 0), vec(3, 0), 0, 0, 3, wallFilter)
		require.True(t, hitRay)
		assert.InDelta(t, 4.5, gotRay.X, 0.02)

		// Negative skinWidth is clamped to 0.
		gotNegSkin, _, hitNegSkin := sp.SweepMove(vec(3, 0), vec(3, 0), radius, -1.0, 3, wallFilter)
		require.True(t, hitNegSkin)
		assert.InDelta(t, 4.5-radius, gotNegSkin.X, 0.02)
	})

	t.Run("invalid_and_degenerate_inputs", func(t *testing.T) {
		t.Parallel()

		h := newSweepHarness(t)
		sp := h.Game().space
		h.Tick()

		origin := vec(1, 2)

		for _, tc := range []struct {
			name   string
			pos    physics.Vec2
			delta  physics.Vec2
			radius float64
			skin   float64
		}{
			{"zero_delta", origin, vec(0, 0), radius, skin},
			{"tiny_delta", origin, vec(1e-5, 0), radius, skin},
			{"nan_pos", vec(math.NaN(), 0), vec(1, 0), radius, skin},
			{"inf_delta", origin, vec(math.Inf(1), 0), radius, skin},
			{"neg_radius", origin, vec(1, 0), -0.1, skin},
			{"nan_radius", origin, vec(1, 0), math.NaN(), skin},
			{"nan_skin", origin, vec(1, 0), radius, math.NaN()},
		} {
			got, norm, hit := sp.SweepMove(tc.pos, tc.delta, tc.radius, tc.skin, 3, physics.QueryFilter{})
			assert.False(t, hit, tc.name)
			assert.Equal(t, vec(0, 0), norm, tc.name)

			if math.IsNaN(tc.pos.X) {
				assert.True(t, math.IsNaN(got.X), tc.name)
			} else {
				assert.Equal(t, tc.pos, got, tc.name)
			}
		}
	})
}

func TestDirectSpaceSweepAndForEachMovedZeroAllocations(t *testing.T) {
	h := worldtest.New(t, newDirectGameFactory(physics.WithGravity(vec(0, 0))), world.Options{TickRate: 60})
	sp := h.Game().space

	h.Do(func(ctx *world.Context) {
		sp.SetBody(ctx.NextID(), vec(5, 0), vec(0, 0), body(physics.BodyTypeStatic, box(0.5, 5.0)))
		sp.SetBody(ctx.NextID(), vec(0, 0), vec(1, 0), body(physics.BodyTypeKinematic, circle(0.5)))
	})

	// Warm up Box2D world and internal buffers.
	h.Tick()
	h.Tick()

	filter := physics.QueryFilter{}

	sweepAllocs := testing.AllocsPerRun(50, func() {
		_, _, _ = sp.SweepMove(vec(3, 0), vec(3, 1.5), 0.5, 0.25, 3, filter)
	})
	assert.Zero(t, sweepAllocs, "SweepMove must not allocate on the hot path")

	var sink physics.Vec2

	movedAllocs := testing.AllocsPerRun(50, func() {
		sp.ForEachMoved(func(_ world.ID, pos, vel physics.Vec2) {
			sink.X += pos.X + vel.X
		})
	})
	assert.Zero(t, movedAllocs, "ForEachMoved must not allocate on the hot path")
	assert.NotZero(t, sink.X)
}
