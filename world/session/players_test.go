package session_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/worldtest"
)

func TestPlayersLifecycle(t *testing.T) {
	t.Parallel()
	w := worldtest.NewWithOptions(t, world.Options{}, session.Module(), session.Players(0))
	alice, bob := w.Player("alice"), w.Player("bob")
	other := w.Spawn(alice)
	roster := func() session.Roster { return worldtest.GetSingleton[session.Roster](w) }

	worldtest.SendSignal(w, session.Connected{Identity: alice})
	worldtest.SendSignal(w, session.Connected{Identity: bob})
	w.Tick()

	root := roster().Entity(alice)
	require.Equal(t, alice, w.Owner(root))
	child := w.SpawnChild(root)
	second := roster().Entity(bob)

	worldtest.SendSignal(w, session.Disconnected{Identity: alice})
	w.Tick()
	assert.True(t, roster().Entity(alice).IsZero())
	assert.False(t, w.Alive(child))
	assert.False(t, w.Alive(root))
	assert.True(t, w.Alive(other))
	assert.Equal(t, second, roster().Entity(bob))

	worldtest.SendSignal(w, session.Started{StreamEpoch: 2})
	worldtest.SendSignal(w, session.Connected{Identity: alice})
	w.Tick()
	assert.False(t, w.Alive(second))
	assert.True(t, w.Alive(other))
	assert.Equal(t, alice, w.Owner(roster().Entity(alice)))
	assert.True(t, roster().Entity(bob).IsZero())
}

func TestPlayersChurnWithinTick(t *testing.T) {
	t.Parallel()
	w := worldtest.NewWithOptions(t, world.Options{}, session.Module(), session.Players(0))
	id := w.Player("lee")
	join := func() { worldtest.SendSignal(w, session.Connected{Identity: id}) }
	leave := func() { worldtest.SendSignal(w, session.Disconnected{Identity: id}) }

	join()
	leave()
	w.Tick()
	assert.Empty(t, w.OwnedBy(id))
	join()
	leave()
	join()
	w.Tick()
	require.Len(t, w.OwnedBy(id), 1)
	old := w.OwnedBy(id)[0]

	leave()
	join()
	leave()
	join()
	w.Tick()
	require.Len(t, w.OwnedBy(id), 1)
	assert.NotEqual(t, old, w.OwnedBy(id)[0])
	assert.Equal(t, w.OwnedBy(id)[0], worldtest.GetSingleton[session.Roster](w).Entity(id))
}

type resetOnce struct{ Reset world.Reset }

func (s resetOnce) Run(t world.Tick) {
	if t.Number == 1 {
		s.Reset.Request()
	}
}

func TestPlayersReset(t *testing.T) {
	t.Parallel()
	w := worldtest.NewWithOptions(t, world.Options{}, session.Module(), session.Players(0),
		world.Module("game", world.System(resetOnce{})))
	id := w.Player("lee")
	w.Spawn(id)
	worldtest.SendSignal(w, session.Connected{Identity: id})
	w.Tick()
	require.True(t, w.Changes().Reset)
	w.Tick()
	require.Len(t, w.OwnedBy(id), 1)
	assert.Equal(t, w.OwnedBy(id)[0], worldtest.GetSingleton[session.Roster](w).Entity(id))
}

func TestPlayersReconnectGrace(t *testing.T) {
	t.Parallel()
	w := worldtest.NewWithOptions(
		t,
		world.Options{TickRate: 20},
		session.Module(),
		session.Players(150*time.Millisecond),
	)
	id := w.Player("lee")
	worldtest.SendSignal(w, session.Connected{Identity: id})
	w.Tick()
	root := w.OwnedBy(id)[0]
	worldtest.SendSignal(w, session.Disconnected{Identity: id})
	w.Tick()
	assert.True(t, w.Alive(root))
	assert.True(t, worldtest.GetSingleton[session.Roster](w).Entity(id).IsZero())
	w.Tick()
	worldtest.SendSignal(w, session.Connected{Identity: id})
	w.Tick()
	assert.Equal(t, root, worldtest.GetSingleton[session.Roster](w).Entity(id))
	w.TickN(4)
	assert.True(t, w.Alive(root))
	worldtest.SendSignal(w, session.Disconnected{Identity: id})
	w.Tick()
	w.TickN(3)
	assert.False(t, w.Alive(root))
	assert.Empty(t, w.OwnedBy(id))
}

func TestPlayersSameTickReconnectAndDisconnectRefreshesGrace(t *testing.T) {
	t.Parallel()
	w := worldtest.NewWithOptions(
		t,
		world.Options{TickRate: 20},
		session.Module(),
		session.Players(150*time.Millisecond), // 3 ticks
	)
	id := w.Player("lee")

	worldtest.SendSignal(w, session.Connected{Identity: id})
	w.Tick() // tick 1
	root := w.OwnedBy(id)[0]

	worldtest.SendSignal(w, session.Disconnected{Identity: id})
	w.Tick() // tick 2: AwayUntil = 5
	assert.True(t, w.Alive(root))

	w.TickN(2) // ticks 3, 4: still within grace
	assert.True(t, w.Alive(root))

	// Tick 5 would have expired at 5 unless refreshed, so test on tick 4 instead:
	// let's check a fresh player with exact tick tracking.
	id2 := w.Player("kim")
	worldtest.SendSignal(w, session.Connected{Identity: id2})
	w.Tick() // tick 5 (lee expires at 5)
	assert.False(t, w.Alive(root))

	root2 := w.OwnedBy(id2)[0]
	worldtest.SendSignal(w, session.Disconnected{Identity: id2})
	w.Tick() // tick 6: AwayUntil = 9

	w.Tick() // tick 7: still within grace

	// Tick 8: kim reconnects and disconnects in the same tick; grace must refresh to 8 + 3 = 11.
	worldtest.SendSignal(w, session.Connected{Identity: id2})
	worldtest.SendSignal(w, session.Disconnected{Identity: id2})
	w.Tick() // tick 8

	// Tick 9 (old deadline) and tick 10: root2 must still be alive.
	w.Tick() // tick 9
	assert.True(t, w.Alive(root2))
	assert.True(t, worldtest.GetSingleton[session.Roster](w).Entity(id2).IsZero())

	w.Tick() // tick 10
	assert.True(t, w.Alive(root2))

	// Tick 11 (refreshed deadline): root2 expires now.
	w.Tick() // tick 11
	assert.False(t, w.Alive(root2))
	assert.Empty(t, w.OwnedBy(id2))
}

type Add struct{ Amount int }
type Score struct{ Points int }

type scoreSystem struct {
	Adds   session.PlayerCmds[Add]
	Scores world.Write[Score]
}

func (s scoreSystem) Run(world.Tick) {
	s.Adds.Each(func(e world.Entity, add Add) error {
		score, _ := s.Scores.Get(e)
		score.Points += add.Amount
		s.Scores.Set(e, score)

		if add.Amount < 0 {
			return world.Reject("positive points only")
		}

		return nil
	})
}

func TestPlayerCmds(t *testing.T) {
	t.Parallel()

	game := world.Module("game", world.Component[Score](), world.Command[Add](), world.System(scoreSystem{}))
	w := worldtest.NewWithOptions(t, world.Options{}, session.Module(), session.Players(time.Second), game)
	alice, bob := w.Player("alice"), w.Player("bob")
	other := w.Spawn(alice)
	worldtest.SendSignal(w, session.Connected{Identity: alice})
	first := w.Send(alice, Add{Amount: 10})
	rejected := w.Send(alice, Add{Amount: -5})
	last := w.Send(alice, Add{Amount: 2})
	offline := w.Send(bob, Add{Amount: 10})
	w.Tick()

	require.NoError(t, first.Err())
	require.ErrorContains(t, rejected.Err(), "positive points only")
	require.NoError(t, last.Err())
	require.ErrorContains(t, offline.Err(), "session ended")
	require.False(t, worldtest.Has[Score](w, other))
	root := worldtest.GetSingleton[session.Roster](w).Entity(alice)
	require.False(t, root.IsZero())
	score, ok := worldtest.Get[Score](w, root)
	require.True(t, ok)
	assert.Equal(t, 12, score.Points)

	worldtest.SendSignal(w, session.Disconnected{Identity: alice})
	away := w.Send(alice, Add{Amount: 99})
	w.Tick()
	require.ErrorContains(t, away.Err(), "session ended")
	require.True(t, w.Alive(root))

	worldtest.SendSignal(w, session.Connected{Identity: alice})
	back := w.Send(alice, Add{Amount: 3})
	w.Tick()
	require.NoError(t, back.Err())

	score, ok = worldtest.Get[Score](w, root)
	require.True(t, ok)
	assert.Equal(t, 15, score.Points)

	// The grouped fields still appear in the schedule and take part in
	// duplicate handler and missing module checks.
	schedule := w.Schedule()
	sys := schedule[len(schedule)-1]
	assert.Contains(t, sys.Reads, "players.Roster")
	assert.Contains(t, sys.Commands, "game.Add")

	_, err := world.New(game)
	require.ErrorIs(t, err, world.ErrUndeclaredType)
	_, err = world.NewWithOptions(world.Options{}, session.Module(), session.Players(0), game,
		world.Module("duplicate", world.System(scoreSystem{})))
	require.ErrorIs(t, err, world.ErrDuplicateCommandHandler)
}
