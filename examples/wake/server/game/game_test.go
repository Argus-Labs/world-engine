package game_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/examples/wake/server/game"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func players(t *testing.T) (*worldtest.Harness[*game.Game], world.Identity, world.Identity) {
	t.Helper()

	h := worldtest.New(t, game.New)
	a, b := h.Player("a"), h.Player("b")
	h.Inject(session.Connected{Player: a})
	h.Inject(session.Connected{Player: b})
	h.Send(a, game.Join{})
	h.Send(b, game.Join{})
	res := h.Tick()
	require.True(t, res.Replies[0].OK())
	require.True(t, res.Replies[1].OK())

	return h, a, b
}

func TestTwoPlayersCanOnlyCollectOneGateOnce(t *testing.T) {
	t.Parallel()

	h, a, b := players(t)
	g := h.Game()

	for gate := range uint32(8) {
		course := g.Route.Get()

		h.Do(func(*world.Context) {
			for _, id := range []world.Identity{a, b} {
				bid, ok := g.Roster.ID(id)
				require.True(t, ok)

				boat, ok := g.Boats.Get(bid)
				require.True(t, ok)

				boat.X, boat.Z = course.X, course.Z
				g.Boats.Set(bid, boat)
			}
		})

		cmd := game.Collect{Round: course.Round, Gate: gate, Viewed: h.World().TickNum()}
		h.Send(a, cmd)
		h.Send(b, cmd)
		res := h.Tick()
		require.NotEqual(t, res.Replies[0].OK(), res.Replies[1].OK())
		require.Len(t, worldtest.Events(h, g.Pickups), 1)
		require.Equal(t, gate+1, g.Route.Get().Reached)
	}

	require.Equal(t, []game.Finish{{Win: true}}, worldtest.Events(h, g.Finishes))

	h.Send(a, game.Again{Round: 1})
	require.True(t, h.Tick().Replies[0].OK())
	require.Equal(t, uint32(2), g.Route.Get().Round)

	h.Send(b, game.Drive{Round: 1, First: 1, Steps: []game.Steering{{X: 100}}})
	require.Equal(t, world.ReplyRejected, h.Tick().Replies[0].Code)
}

func TestGateCanBeCollectedAtItsDisplayedPositionAfterRecovery(t *testing.T) {
	t.Parallel()

	h, a, _ := players(t)
	g := h.Game()
	bid, _ := g.Roster.ID(a)
	course := g.Route.Get()

	h.Do(func(*world.Context) {
		boat, ok := g.Boats.Get(bid)
		require.True(t, ok)

		boat.X, boat.Z = course.X-170, course.Z
		g.Boats.Set(bid, boat)
	})

	displayed := game.Collect{Round: course.Round, Viewed: h.World().TickNum()}
	h.TickN(6)

	h2 := h.SnapshotAndRestore()
	h3 := h.SnapshotAndRestore()
	h4 := h.SnapshotAndRestore()

	// Current position is now out of reach.
	h.Send(a, game.Collect{Round: course.Round, Viewed: h.World().TickNum()})
	require.Equal(t, world.ReplyRejected, h.Tick().Replies[0].Code)

	// Displayed position succeeds identically across two independent restores.
	h2.Inject(session.Connected{Player: a})
	h2.Send(a, displayed)
	require.True(t, h2.Tick().Replies[0].OK())

	h3.Inject(session.Connected{Player: a})
	h3.Send(a, displayed)
	require.True(t, h3.Tick().Replies[0].OK())
	require.Equal(t, h2.EngineBytes(), h3.EngineBytes())

	// Waiting two more ticks pushes the displayed tick outside the 400ms rewind budget.
	h4.TickN(2)
	h4.Inject(session.Connected{Player: a})
	h4.Send(a, displayed)
	require.Equal(t, world.ReplyRejected, h4.Tick().Replies[0].Code)
}

func TestMotionCannotCrossTheCourseBoundaryOrResumeAsAnotherPlayer(t *testing.T) {
	t.Parallel()

	h, a, b := players(t)
	g := h.Game()
	bid, _ := g.Roster.ID(a)

	for i := uint32(1); i <= 105; i++ {
		h.Send(a, game.Drive{
			Round: 1, First: i, Steps: []game.Steering{{X: 100, Boost: i < 20}},
		})
		require.True(t, h.Tick().Replies[0].OK())
	}

	boat, ok := g.Boats.Get(bid)
	require.True(t, ok)
	require.Positive(t, boat.X)
	require.LessOrEqual(t, boat.X, int32(1240))

	helm, _ := g.Helms.Get(a)
	require.Equal(t, uint32(105), helm.Cursor.Through)

	other, _ := g.Helms.Get(b)
	require.Zero(t, other.Cursor.Through)

	h.Inject(session.Disconnected{Player: a})
	h.Tick()
	h.Send(a, game.Drive{Round: 1, First: 106, Steps: []game.Steering{{}}})
	require.Equal(t, world.ReplyRejected, h.Tick().Replies[0].Code)

	h.Inject(session.Connected{Player: a})
	h.Tick()

	rejoined, _ := g.Roster.ID(a)
	require.Equal(t, bid, rejoined)

	h.Send(a, game.Join{})
	require.True(t, h.Tick().Replies[0].OK())

	resumed, _ := g.Boats.Get(bid)
	require.Equal(t, boat, resumed)
}

func TestTimeoutAndConcurrentRestartAdvanceTheWholeCrewOnce(t *testing.T) {
	t.Parallel()

	h, a, b := players(t)
	g := h.Game()
	bid, _ := g.Roster.ID(a)
	first := g.Route.Get()

	h.Send(a, game.Drive{Round: first.Round, First: 1, Steps: []game.Steering{{X: 100, Boost: true}}})
	require.True(t, h.Tick().Replies[0].OK())

	for h.World().TickNum() < first.Deadline {
		h.Tick()
	}

	require.Equal(t, []game.Finish{{}}, worldtest.Events(h, g.Finishes))
	require.Equal(t, first.Deadline, g.Route.Get().Finished)

	restart := game.Again{Round: first.Round}
	h.Send(a, restart)
	h.Send(b, restart)
	h.Send(a, game.Drive{Round: first.Round, First: 2, Steps: []game.Steering{{X: 100}}})
	res := h.Tick()
	require.NotEqual(t, res.Replies[0].OK(), res.Replies[1].OK())
	require.Equal(t, world.ReplyRejected, res.Replies[2].Code)

	second := g.Route.Get()
	require.Equal(t, first.Round+1, second.Round)
	require.Zero(t, second.Finished)
	require.Zero(t, second.Reached)
	require.Greater(t, second.Deadline, first.Deadline)

	boat, ok := g.Boats.Get(bid)
	require.True(t, ok)
	require.Zero(t, boat.VX)
	require.EqualValues(t, 100, boat.Charge)

	helm, _ := g.Helms.Get(a)
	require.EqualValues(t, 1, helm.Cursor.Through)
}

func TestFourSeatsAndRejoinGrace(t *testing.T) {
	t.Parallel()

	h, a, _ := players(t)
	for _, name := range []string{"c", "d"} {
		id := h.Player(name)
		h.Inject(session.Connected{Player: id})
		h.Send(id, game.Join{})
		require.True(t, h.Tick().Replies[0].OK())
	}

	waiting := h.Player("e")
	h.Inject(session.Connected{Player: waiting})
	h.Send(waiting, game.Join{})
	require.Equal(t, world.ReplyRejected, h.Tick().Replies[0].Code)

	h.Inject(session.Disconnected{Player: a})
	h.Send(waiting, game.Join{})
	require.Equal(t, world.ReplyRejected, h.Tick().Replies[0].Code)

	h.TickN(10 * 20)
	h.Send(waiting, game.Join{})
	require.True(t, h.Tick().Replies[0].OK())
}
