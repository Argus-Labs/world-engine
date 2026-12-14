package session_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/session"
	"github.com/argus-labs/world-engine/pkg/world/worldtest"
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
