package game_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/examples/wake/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func players(t *testing.T) (*worldtest.W, world.Identity, world.Identity) {
	t.Helper()

	w := worldtest.New(t, world.MakeFactory(game.New), worldtest.WithConnectInputs(
		func(id world.Identity) any { return session.Connected{Identity: id} },
		func(id world.Identity) any { return session.Disconnected{Identity: id} },
	))
	a, b := w.Connect("a"), w.Connect("b")
	first, second := w.Send(a, game.Join{}), w.Send(b, game.Join{})
	w.Tick()
	require.True(t, first.Reply().OK())
	require.True(t, second.Reply().OK())

	return w, a, b
}

func TestTwoPlayersCanOnlyCollectOneGateOnce(t *testing.T) {
	t.Parallel()

	w, a, b := players(t)
	g := worldtest.Game[*game.Game](w)

	for gate := range uint32(8) {
		course := g.Route.Get()

		w.Do(func(*world.Context) {
			for _, id := range []world.Identity{a, b} {
				e := g.Roster.Entity(id)
				boat, ok := g.Boats.Get(e)
				require.True(t, ok)

				boat.X, boat.Z = course.X, course.Z
				g.Boats.Set(e, boat)
			}
		})

		cmd := game.Collect{Round: course.Round, Gate: gate, Viewed: w.TickNum()}
		first, second := w.Send(a, cmd), w.Send(b, cmd)
		w.Tick()
		require.NotEqual(t, first.Reply().OK(), second.Reply().OK())
		require.Len(t, worldtest.Events[game.Pickup](w), 1)
		require.Equal(t, gate+1, g.Route.Get().Reached)
	}

	require.Equal(t, []game.Finish{{Win: true}}, worldtest.Events[game.Finish](w))
	require.True(t, w.SendAndTick(a, game.Again{Round: 1}).OK())
	require.Equal(t, uint32(2), g.Route.Get().Round)
	require.Equal(t, world.CodeRejected, w.SendAndTick(b, game.Drive{
		Round: 1, First: 1, Steps: []game.Steering{{X: 100}},
	}).Code)
}

func TestGateCanBeCollectedAtItsDisplayedPositionAfterRecovery(t *testing.T) {
	t.Parallel()

	w, a, _ := players(t)
	g := worldtest.Game[*game.Game](w)
	e := g.Roster.Entity(a)
	course := g.Route.Get()

	w.Do(func(*world.Context) {
		boat, ok := g.Boats.Get(e)
		require.True(t, ok)

		boat.X, boat.Z = course.X-170, course.Z
		g.Boats.Set(e, boat)
	})

	displayed := game.Collect{Round: course.Round, Viewed: w.TickNum()}
	w.TickN(6)

	snap := w.Snapshot()
	require.Equal(t, world.CodeRejected, w.SendAndTick(a, game.Collect{Round: course.Round, Viewed: w.TickNum()}).Code)

	require.NoError(t, w.RestoreFrom(snap))
	w.Connect("a")
	require.True(t, w.SendAndTick(a, displayed).OK())

	expected := w.SnapshotHash()

	require.NoError(t, w.RestoreFrom(snap))
	w.Connect("a")
	require.True(t, w.SendAndTick(a, displayed).OK())
	require.Equal(t, expected, w.SnapshotHash())

	require.NoError(t, w.RestoreFrom(snap))
	w.TickN(2)
	w.Connect("a")
	require.Equal(t, world.CodeRejected, w.SendAndTick(a, displayed).Code)
}

func TestMotionCannotCrossTheCourseBoundaryOrResumeAsAnotherPlayer(t *testing.T) {
	t.Parallel()

	w, a, b := players(t)
	g := worldtest.Game[*game.Game](w)
	e := g.Roster.Entity(a)

	for i := uint32(1); i <= 105; i++ {
		reply := w.SendAndTick(a, game.Drive{
			Round: 1, First: i, Steps: []game.Steering{{X: 100, Boost: i < 20}},
		})
		require.True(t, reply.OK())
	}

	boat, ok := g.Boats.Get(e)
	require.True(t, ok)
	require.Positive(t, boat.X)
	require.LessOrEqual(t, boat.X, int32(1240))

	helm, _ := g.Helms.Get(e)
	require.Equal(t, uint32(105), helm.Cursor.Through)

	other, _ := g.Helms.Get(g.Roster.Entity(b))
	require.Zero(t, other.Cursor.Through)

	w.Disconnect(a)
	w.Tick()
	require.Equal(t, world.CodeRejected, w.SendAndTick(a, game.Drive{
		Round: 1, First: 106, Steps: []game.Steering{{}},
	}).Code)

	w.Connect("a")
	w.Tick()
	require.Equal(t, e, g.Roster.Entity(a))
	require.True(t, w.SendAndTick(a, game.Join{}).OK())

	resumed, _ := g.Boats.Get(e)
	require.Equal(t, boat, resumed)
}

func TestTimeoutAndConcurrentRestartAdvanceTheWholeCrewOnce(t *testing.T) {
	t.Parallel()

	w, a, b := players(t)
	g := worldtest.Game[*game.Game](w)
	e := g.Roster.Entity(a)
	first := g.Route.Get()

	require.True(t, w.SendAndTick(a, game.Drive{
		Round: first.Round, First: 1, Steps: []game.Steering{{X: 100, Boost: true}},
	}).OK())

	for w.TickNum() < first.Deadline {
		w.Tick()
	}

	require.Equal(t, []game.Finish{{}}, worldtest.Events[game.Finish](w))
	require.Equal(t, first.Deadline, g.Route.Get().Finished)

	restart := game.Again{Round: first.Round}
	left, right := w.Send(a, restart), w.Send(b, restart)
	old := w.Send(a, game.Drive{Round: first.Round, First: 2, Steps: []game.Steering{{X: 100}}})
	w.Tick()
	require.NotEqual(t, left.Reply().OK(), right.Reply().OK())
	require.Equal(t, world.CodeRejected, old.Reply().Code)

	second := g.Route.Get()
	require.Equal(t, first.Round+1, second.Round)
	require.Zero(t, second.Finished)
	require.Zero(t, second.Reached)
	require.Greater(t, second.Deadline, first.Deadline)

	boat, ok := g.Boats.Get(e)
	require.True(t, ok)
	require.Zero(t, boat.VX)
	require.EqualValues(t, 100, boat.Charge)

	helm, _ := g.Helms.Get(e)
	require.EqualValues(t, 1, helm.Cursor.Through)
}

func TestFourSeatsAndRejoinGrace(t *testing.T) {
	t.Parallel()

	w, a, _ := players(t)
	for _, name := range []string{"c", "d"} {
		id := w.Connect(name)
		require.True(t, w.SendAndTick(id, game.Join{}).OK())
	}

	waiting := w.Connect("e")
	require.Equal(t, world.CodeRejected, w.SendAndTick(waiting, game.Join{}).Code)

	w.Disconnect(a)
	require.Equal(t, world.CodeRejected, w.SendAndTick(waiting, game.Join{}).Code)

	w.TickN(10 * 20) // The first player's ten-second reservation has expired.
	require.True(t, w.SendAndTick(waiting, game.Join{}).OK())
}
