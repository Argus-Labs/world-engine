package physics_test

import (
	"bytes"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/bag"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type publicPoseGame struct {
	bag   *bag.Bag
	poses world.SyncMap[world.ID, physics.Transform2D]
	space *physics.Space

	before func(ctx *world.Context)
	last   physics.Contacts
}

func newPublicPoseGame(reg *world.Registry) *publicPoseGame {
	b := bag.New(reg)
	poses := world.NewSyncMap[world.ID, physics.Transform2D](reg, "game.Pose")

	return &publicPoseGame{
		bag:   b,
		poses: poses,
		space: physics.NewSpace(reg, b,
			physics.WithGravity(vec(0, -10)),
			physics.WithPublicTransforms(poses),
		),
	}
}

func (g *publicPoseGame) Update(ctx *world.Context) {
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
}

func (g *publicPoseGame) Close() error {
	g.space.Close()
	return nil
}

func (g *publicPoseGame) Snapshot(w io.Writer) error {
	var bagBuf, physBuf bytes.Buffer
	if err := g.bag.Encode(&bagBuf); err != nil {
		return err
	}

	if err := g.space.Encode(&physBuf); err != nil {
		return err
	}

	var buf []byte

	buf = msgpack.AppendArrayHeader(buf, 2)
	buf = msgpack.AppendBytes(buf, bagBuf.Bytes())
	buf = msgpack.AppendBytes(buf, physBuf.Bytes())

	_, err := w.Write(buf)

	return err
}

func (g *publicPoseGame) Restore(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	rd := msgpack.NewReader(raw)
	if n, err := rd.ReadArrayLen(); err != nil || n != 2 {
		return errors.New("publicPoseGame: bad snapshot")
	}

	bagBytes, err := rd.ReadBytesView()
	if err != nil {
		return err
	}

	physBytes, err := rd.ReadBytesView()
	if err != nil {
		return err
	}

	if err := g.bag.Decode(bytes.NewReader(bagBytes)); err != nil {
		return err
	}

	return g.space.Decode(bytes.NewReader(physBytes))
}

// TestWithPublicTransforms_SyncsCreatedMovedAndDestroyed verifies that WithPublicTransforms
// writes created and moved transforms into the SyncMap during Step, leaves untouched/sleeping
// bodies clean (no dirty upserts), ignores invalid/rejected bodies, deletes destroyed IDs in
// Bag.Destroy, and survives SnapshotAndRestore and RequestReset.
func TestWithPublicTransforms_SyncsCreatedMovedAndDestroyed(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, newPublicPoseGame, world.Options{TickRate: 60})
	g := h.Game()

	var floor, ball, invalid, plain world.ID

	h.Do(func(ctx *world.Context) {
		floor = g.bag.Spawn(ctx)
		g.space.Attach(floor, physics.Transform2D{Position: vec(0, -1)}, physics.Velocity2D{}, ground(10))

		ball = g.bag.Spawn(ctx)
		g.space.Attach(ball, physics.Transform2D{Position: vec(0, 3)}, physics.Velocity2D{},
			body(physics.BodyTypeDynamic, circle(0.5)))

		// Invalid body: must not be written into poses.
		invalid = g.bag.Spawn(ctx)
		g.space.Attach(invalid, physics.Transform2D{Position: vec(math.NaN(), 0)}, physics.Velocity2D{},
			body(physics.BodyTypeDynamic, circle(0.5)))

		// Non-physics bag entity: destroying it must not affect poses.
		plain = g.bag.Spawn(ctx)
	})

	h.Tick()

	floorPose, ok := g.poses.Get(floor)
	require.True(t, ok, "created static body is written to poses on Step")
	assert.Equal(t, physics.Transform2D{Position: vec(0, -1)}, floorPose)

	ballPose, ok := g.poses.Get(ball)
	require.True(t, ok, "created dynamic body is written to poses on Step")
	assert.Less(t, ballPose.Position.Y, 3.0)

	ballTable, _ := g.space.Transforms.Get(ball)
	assert.Equal(t, ballTable, ballPose, "poses matches Transforms after Step")
	assert.False(t, g.poses.Has(invalid), "rejected body is never written to poses")
	assert.False(t, g.poses.Has(plain), "non-physics entity is not written to poses")

	// Destroying a non-physics entity is safe and leaves poses untouched.
	h.Do(func(*world.Context) {
		require.True(t, g.bag.Destroy(plain))
	})
	assert.Equal(t, 2, g.poses.Len())

	// Let the ball settle and fall asleep.
	h.TickN(240)

	pb, _ := g.space.Bodies.Get(ball)
	require.False(t, pb.Awake, "ball fell asleep")

	// One more tick while nothing moves: poses must produce zero dirty upserts.
	h.Tick()

	syncMaps := h.World().SyncMaps()
	require.Len(t, syncMaps, 1)
	_, hasUpserts := syncMaps[0].AppendDeltaUpserts(nil)
	assert.False(t, hasUpserts, "sleeping and static bodies must not dirty poses")

	// Teleporting a static body writes its new transform into poses on Step.
	movedFloor := physics.Transform2D{Position: vec(2, -1), Rotation: 0.1}

	h.Do(func(*world.Context) {
		g.space.Transforms.Set(floor, movedFloor)
	})
	h.Tick()

	gotFloor, ok := g.poses.Get(floor)
	require.True(t, ok)
	assert.Equal(t, movedFloor, gotFloor)

	// SnapshotAndRestore keeps poses and active contacts in sync.
	restored := h.SnapshotAndRestore()
	rg := restored.Game()

	gotBall, ok := rg.poses.Get(ball)
	require.True(t, ok)

	wantBall, _ := rg.space.Transforms.Get(ball)
	assert.Equal(t, wantBall, gotBall)

	// Destroying ball removes it from poses immediately (before next Step).
	restored.Do(func(*world.Context) {
		require.True(t, rg.bag.Destroy(ball))
	})
	assert.False(t, rg.poses.Has(ball), "Bag.Destroy deletes the destroyed ID from poses immediately")
	assert.True(t, rg.poses.Has(floor))

	// RequestReset clears poses along with the bag and Box2D world.
	rg.before = func(ctx *world.Context) { ctx.RequestReset() }

	restored.Tick()

	rg.before = nil

	assert.Zero(t, rg.poses.Len(), "reset clears public transforms")
	assert.Zero(t, rg.space.Bodies.Len())
	assert.Empty(t, rg.space.Touching())
}

// TestWithoutPublicTransforms_NoDuplicateSyncMap verifies that without WithPublicTransforms,
// NewSpace registers no SyncMap on the world.
func TestWithoutPublicTransforms_NoDuplicateSyncMap(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	h.spawn("ball", 0, 3, body(physics.BodyTypeDynamic, circle(0.5)))
	h.tickN(5)

	assert.Empty(t, h.h.World().SyncMaps(), "unset WithPublicTransforms creates no SyncMap")
}

// TestNewSpace_PanicsOnInvalidArgs checks fail-fast guards on nil bag and zero SyncMap.
func TestNewSpace_PanicsOnInvalidArgs(t *testing.T) {
	t.Parallel()

	assert.PanicsWithValue(t, "physics: nil bag", func() {
		_, _ = world.New(func(reg *world.Registry) world.Game {
			physics.NewSpace(reg, nil)
			return &testGame{}
		})
	})

	assert.PanicsWithValue(t, "physics: WithPublicTransforms requires a registered SyncMap", func() {
		var zero world.SyncMap[world.ID, physics.Transform2D]
		physics.WithPublicTransforms(zero)
	})
}

// TestSpaceEncodeDecode_ContactsRoundTripAndErrors verifies Space.Encode and Space.Decode for
// empty contacts, populated contacts (solid + sensor with filters), and corrupt bytes.
func TestSpaceEncodeDecode_ContactsRoundTripAndErrors(t *testing.T) {
	t.Parallel()

	h := newWorld(t)
	floor := h.spawn("floor", 0, groundY, body(physics.BodyTypeStatic,
		withFilter(box(10, 1), 0x1, 0x3, -2)))
	ball := h.spawn("ball", 0, 0.45, body(physics.BodyTypeDynamic,
		withFilter(circle(0.5), 0x2, 0x7, 4)))
	gate := h.spawn("gate", 0, 0.5, body(physics.BodyTypeStatic,
		withFilter(asSensor(box(2, 2)), 0x4, 0x2, 0)))

	// Encode before any contacts exist.
	var emptyBuf bytes.Buffer
	require.NoError(t, h.space().Encode(&emptyBuf))

	h.tickN(5)
	want := append([]physics.ContactPair(nil), h.space().Touching()...)
	require.Len(t, want, 2, "expected ball-floor and ball-gate pairs")
	assert.True(t, scenarioHasPair(want, ball, floor))
	assert.True(t, scenarioHasPair(want, ball, gate))

	var filledBuf bytes.Buffer
	require.NoError(t, h.space().Encode(&filledBuf))

	// Decode into a fresh space and verify exact round-trip.
	h2 := newWorld(t)
	require.NoError(t, h2.space().Decode(bytes.NewReader(filledBuf.Bytes())))
	assert.Equal(t, want, h2.space().Touching())

	// Decoding empty snapshot clears prior pairs.
	require.NoError(t, h2.space().Decode(bytes.NewReader(emptyBuf.Bytes())))
	assert.Empty(t, h2.space().Touching())

	// Corrupt/empty inputs fail with ErrCorruptSnapshot.
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"bad_type", []byte{0xc2}},
		{"truncated_array", []byte{0x91, 0x92}},
	} {
		err := h2.space().Decode(bytes.NewReader(tc.raw))
		require.ErrorIs(t, err, physics.ErrCorruptSnapshot, tc.name)
	}
}
