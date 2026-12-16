package game_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/examples/wake/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func players(t *testing.T) (*worldtest.Harness, world.Identity, world.Identity) {
	t.Helper()
	w := worldtest.New(t, game.Definition())
	a, b := w.Player("a"), w.Player("b")
	worldtest.SendSignal(w, session.Connected{Identity: a})
	worldtest.SendSignal(w, session.Connected{Identity: b})
	first, second := w.Send(a, game.Join{}), w.Send(b, game.Join{})
	w.Tick()
	require.NoError(t, first.Err())
	require.NoError(t, second.Err())

	return w, a, b
}

func TestTwoPlayersCanOnlyCollectOneGateOnce(t *testing.T) {
	t.Parallel()
	w, a, b := players(t)

	roster := worldtest.GetSingleton[session.Roster](w)
	for gate := range uint32(8) {
		course := worldtest.GetSingleton[game.Course](w)

		for _, id := range []world.Identity{a, b} {
			e := roster.Entity(id)
			boat, ok := worldtest.Get[game.Skiff](w, e)
			require.True(t, ok)

			boat.X, boat.Z = course.X, course.Z
			worldtest.Set(w, e, boat)
		}

		cmd := game.Collect{Round: course.Round, Gate: gate, Viewed: w.TickNum()}
		first, second := w.Send(a, cmd), w.Send(b, cmd)
		w.Tick()
		require.NotEqual(t, first.Err() == nil, second.Err() == nil)
		require.Len(t, worldtest.Events[game.Pickup](w), 1)
		require.Equal(t, gate+1, worldtest.GetSingleton[game.Course](w).Reached)
	}

	require.Equal(t, []game.Finish{{Order: 2, Win: true}}, worldtest.Events[game.Finish](w))
	require.NoError(t, w.SendAndTick(a, game.Again{Round: 1}))
	require.Equal(t, uint32(2), worldtest.GetSingleton[game.Course](w).Round)
	require.Error(t, w.SendAndTick(b, game.Drive{Round: 1, First: 1, Steps: world.ListOf(game.Steering{X: 100})}))
}

func TestGateCanBeCollectedAtItsDisplayedPositionAfterRecovery(t *testing.T) {
	t.Parallel()
	w, a, _ := players(t)
	e := worldtest.GetSingleton[session.Roster](w).Entity(a)
	course := worldtest.GetSingleton[game.Course](w)
	boat, ok := worldtest.Get[game.Skiff](w, e)
	require.True(t, ok)

	boat.X, boat.Z = course.X-170, course.Z
	worldtest.Set(w, e, boat)
	displayed := game.Collect{Round: course.Round, Viewed: w.TickNum()}
	w.TickN(6)
	checkpoint := w.Checkpoint()
	require.Error(t, w.SendAndTick(a, game.Collect{Round: course.Round, Viewed: w.TickNum()}))
	w.Restore(checkpoint)
	require.NoError(t, w.SendAndTick(a, displayed))
	expected := w.Digest()
	w.Restore(checkpoint)
	require.NoError(t, w.SendAndTick(a, displayed))
	require.Equal(t, expected, w.Digest())
	w.Restore(checkpoint)
	w.TickN(2)
	require.Error(t, w.SendAndTick(a, displayed))
}

func TestMotionCannotCrossTheCourseBoundaryOrResumeAsAnotherPlayer(t *testing.T) {
	t.Parallel()
	w, a, b := players(t)
	roster := worldtest.GetSingleton[session.Roster](w)

	e := roster.Entity(a)
	for i := uint32(1); i <= 105; i++ {
		err := w.SendAndTick(
			a,
			game.Drive{Round: 1, First: i, Steps: world.ListOf(game.Steering{X: 100, Boost: i < 20})},
		)
		require.NoError(t, err)
	}

	boat, ok := worldtest.Get[game.Skiff](w, e)
	require.True(t, ok)
	require.Positive(t, boat.X)
	require.LessOrEqual(t, boat.X, int32(1240))

	helm, _ := worldtest.Get[game.Helm](w, e)
	require.Equal(t, uint32(105), helm.Cursor.Through)

	other, _ := worldtest.Get[game.Helm](w, roster.Entity(b))
	require.Zero(t, other.Cursor.Through)
	worldtest.SendSignal(w, session.Disconnected{Identity: a})
	w.Tick()
	require.Error(t, w.SendAndTick(a, game.Drive{Round: 1, First: 106, Steps: world.ListOf(game.Steering{})}))
	worldtest.SendSignal(w, session.Connected{Identity: a})
	w.Tick()
	require.Equal(t, e, worldtest.GetSingleton[session.Roster](w).Entity(a))
	require.NoError(t, w.SendAndTick(a, game.Join{}))
	resumed, _ := worldtest.Get[game.Skiff](w, e)
	require.Equal(t, boat, resumed)
}

func TestTimeoutAndConcurrentRestartAdvanceTheWholeCrewOnce(t *testing.T) {
	t.Parallel()
	w, a, b := players(t)
	e := worldtest.GetSingleton[session.Roster](w).Entity(a)
	first := worldtest.GetSingleton[game.Course](w)
	require.NoError(t, w.SendAndTick(a, game.Drive{
		Round: first.Round, First: 1, Steps: world.ListOf(game.Steering{X: 100, Boost: true}),
	}))

	for w.TickNum() < first.Deadline {
		w.Tick()
	}

	require.Equal(t, []game.Finish{{Order: 2}}, worldtest.Events[game.Finish](w))
	require.Equal(t, first.Deadline, worldtest.GetSingleton[game.Course](w).Finished)
	restart := game.Again{Round: first.Round}
	left, right := w.Send(a, restart), w.Send(b, restart)
	old := w.Send(a, game.Drive{Round: first.Round, First: 2, Steps: world.ListOf(game.Steering{X: 100})})
	w.Tick()
	require.NotEqual(t, left.Err() == nil, right.Err() == nil)
	require.Error(t, old.Err())

	second := worldtest.GetSingleton[game.Course](w)
	require.Equal(t, first.Round+1, second.Round)
	require.Zero(t, second.Finished)
	require.Zero(t, second.Reached)
	require.Greater(t, second.Deadline, first.Deadline)

	boat, ok := worldtest.Get[game.Skiff](w, e)
	require.True(t, ok)
	require.Zero(t, boat.VX)
	require.EqualValues(t, 100, boat.Charge)

	helm, _ := worldtest.Get[game.Helm](w, e)
	require.EqualValues(t, 1, helm.Cursor.Through)
}

func TestFourSeatsAndRejoinGrace(t *testing.T) {
	t.Parallel()

	w, a, _ := players(t)
	for _, name := range []string{"c", "d"} {
		id := w.Player(name)
		worldtest.SendSignal(w, session.Connected{Identity: id})
		require.NoError(t, w.SendAndTick(id, game.Join{}))
	}

	waiting := w.Player("e")
	worldtest.SendSignal(w, session.Connected{Identity: waiting})
	require.Error(t, w.SendAndTick(waiting, game.Join{}))
	worldtest.SendSignal(w, session.Disconnected{Identity: a})
	require.Error(t, w.SendAndTick(waiting, game.Join{}))
	w.TickN(10 * 20) // The first player's ten-second reservation has expired.
	require.NoError(t, w.SendAndTick(waiting, game.Join{}))
}
