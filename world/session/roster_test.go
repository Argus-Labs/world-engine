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

type addPoints struct{ Amount int }
type playerScore struct{ Points int }

type rosterGame struct {
	roster *session.Roster
	scores world.Table[playerScore]
	adds   session.PlayerCommand[addPoints]

	// Optional test hooks for reset, Init-level Process calls, and mid-tick destruction.
	resetAtTick   world.TickNum
	processInInit bool
	destroyTarget world.Identity
	initPlayers   []world.Identity
}

func newRosterGameFactory(opts []session.RosterOption, configure func(*rosterGame)) world.Factory {
	return func(reg *world.Registry) world.Game {
		roster := session.NewRoster(reg, opts...)
		g := &rosterGame{
			roster: roster,
			scores: world.NewTable[playerScore](reg, "game.Score", world.Public),
			adds:   session.NewPlayerCommand[addPoints](reg, roster, "game.Add"),
		}

		if configure != nil {
			configure(g)
		}

		return g
	}
}

func (g *rosterGame) Init(ctx *world.Context) {
	if !g.processInInit {
		return
	}

	g.roster.Process(ctx)
	g.initPlayers = g.initPlayers[:0]

	for id := range g.roster.Players() {
		g.initPlayers = append(g.initPlayers, id)
	}
}

func (g *rosterGame) Update(ctx *world.Context) {
	g.roster.Process(ctx)

	if g.destroyTarget != "" {
		if e := g.roster.Entity(g.destroyTarget); !e.IsZero() {
			ctx.Entities.Destroy(e)
		}

		g.destroyTarget = ""
	}

	for player, cmd := range g.adds.All(ctx) {
		if cmd.Body.Amount < 0 {
			cmd.Reject("positive points only")

			continue
		}

		score, _ := g.scores.Get(player)
		score.Points += cmd.Body.Amount
		g.scores.Set(player, score)
	}

	if g.resetAtTick != 0 && ctx.Tick == g.resetAtTick {
		ctx.Reset()
	}
}

func connectInputs() worldtest.Option {
	return worldtest.WithConnectInputs(
		func(id world.Identity) any { return session.Connected{Identity: id} },
		func(id world.Identity) any { return session.Disconnected{Identity: id} },
	)
}

func TestHasSignals(t *testing.T) {
	t.Parallel()

	withSignals, err := world.New(func(reg *world.Registry) world.Game {
		session.NewSignals(reg)

		return &rosterGame{}
	})
	require.NoError(t, err)
	assert.True(t, session.HasSignals(withSignals.Schema()))

	withRoster, err := world.New(newRosterGameFactory(nil, nil))
	require.NoError(t, err)
	assert.True(t, session.HasSignals(withRoster.Schema()))

	withoutSignals, err := world.New(func(*world.Registry) world.Game { return &rosterGame{} })
	require.NoError(t, err)
	assert.False(t, session.HasSignals(withoutSignals.Schema()))

	onlyConnected, err := world.New(func(reg *world.Registry) world.Game {
		world.NewInput[session.Connected](reg, "session.Connected")

		return &rosterGame{}
	})
	require.NoError(t, err)
	assert.False(t, session.HasSignals(onlyConnected.Schema()))

	wrongSender, err := world.New(func(reg *world.Registry) world.Game {
		world.NewInput[session.Connected](reg, "session.Connected", world.From(world.Shards))
		world.NewInput[session.Disconnected](reg, "session.Disconnected", world.From(world.Shards))

		return &rosterGame{}
	})
	require.NoError(t, err)
	assert.False(t, session.HasSignals(wrongSender.Schema()))
}

func TestRosterLifecycleAndSortedPlayers(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, newRosterGameFactory(nil, nil), connectInputs())
	g := worldtest.Game[*rosterGame](w)

	zoe, alice, bob := w.Player("zoe"), w.Player("alice"), w.Player("bob")

	var other world.Entity

	w.Do(func(ctx *world.Context) {
		other = ctx.Entities.Spawn(alice)
	})

	w.Input(world.HostIdentity, session.Connected{Identity: zoe})
	w.Input(world.HostIdentity, session.Connected{Identity: alice})
	w.Input(world.HostIdentity, session.Connected{Identity: bob})
	w.Tick()

	root := g.roster.Entity(alice)
	require.False(t, root.IsZero())
	assert.True(t, g.roster.Online(alice))

	var child world.Entity

	w.Do(func(ctx *world.Context) {
		assert.Equal(t, alice, ctx.Entities.Owner(root))
		child = ctx.Entities.SpawnChild(root)
	})

	// Players() yields online players in ascending identity order.
	var gotIDs []world.Identity
	for id, e := range g.roster.Players() {
		gotIDs = append(gotIDs, id)
		assert.Equal(t, g.roster.Entity(id), e)
	}

	assert.Equal(t, []world.Identity{alice, bob, zoe}, gotIDs)

	bobRoot := g.roster.Entity(bob)

	w.Input(world.HostIdentity, session.Disconnected{Identity: alice})
	w.Tick()

	assert.True(t, g.roster.Entity(alice).IsZero())
	assert.False(t, g.roster.Online(alice))
	assert.Equal(t, bobRoot, g.roster.Entity(bob))

	w.Do(func(ctx *world.Context) {
		assert.False(t, ctx.Entities.Alive(root))
		assert.False(t, ctx.Entities.Alive(child))
		assert.True(t, ctx.Entities.Alive(other), "independent entity owned by alice survives")
		assert.True(t, ctx.Entities.Alive(bobRoot))
	})
}

func TestRosterChurnWithinTick(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, newRosterGameFactory(nil, nil))
	g := worldtest.Game[*rosterGame](w)
	id := w.Player("lee")

	join := func() { w.Input(world.HostIdentity, session.Connected{Identity: id}) }
	leave := func() { w.Input(world.HostIdentity, session.Disconnected{Identity: id}) }

	join()
	leave()
	w.Tick()
	assert.False(t, g.roster.Online(id))
	assert.True(t, g.roster.Entity(id).IsZero())

	join()
	leave()
	join()
	w.Tick()

	old := g.roster.Entity(id)
	require.False(t, old.IsZero())

	leave()
	join()
	leave()
	join()
	w.Tick()

	next := g.roster.Entity(id)
	require.False(t, next.IsZero())
	assert.NotEqual(t, old, next)
	w.Do(func(ctx *world.Context) {
		assert.False(t, ctx.Entities.Alive(old))
		assert.True(t, ctx.Entities.Alive(next))
	})
}

func TestRosterReconnectGraceAndSameTickRefresh(t *testing.T) {
	t.Parallel()

	w := worldtest.New(
		t,
		newRosterGameFactory([]session.RosterOption{session.WithGrace(150 * time.Millisecond)}, nil),
		worldtest.WithOptions(world.Options{TickRate: 20}), // 150ms = 3 ticks
	)
	g := worldtest.Game[*rosterGame](w)
	lee, kim := w.Player("lee"), w.Player("kim")

	w.Input(world.HostIdentity, session.Connected{Identity: lee})
	w.Tick() // tick 1

	root := g.roster.Entity(lee)
	require.False(t, root.IsZero())

	w.Input(world.HostIdentity, session.Disconnected{Identity: lee})
	w.Tick() // tick 2: AwayUntil = 5
	assert.False(t, g.roster.Online(lee))
	assert.True(t, g.roster.Entity(lee).IsZero())
	w.Do(func(ctx *world.Context) { assert.True(t, ctx.Entities.Alive(root)) })

	// Reconnect before deadline reclaims the same entity.
	w.Tick() // tick 3
	w.Input(world.HostIdentity, session.Connected{Identity: lee})
	w.Tick() // tick 4
	assert.Equal(t, root, g.roster.Entity(lee))
	w.TickN(4) // ticks 5..8
	assert.Equal(t, root, g.roster.Entity(lee))

	// Disconnect and let grace expire.
	w.Input(world.HostIdentity, session.Disconnected{Identity: lee})
	w.Tick()   // tick 9: AwayUntil = 12
	w.TickN(2) // ticks 10, 11
	w.Do(func(ctx *world.Context) { assert.True(t, ctx.Entities.Alive(root)) })
	w.Tick() // tick 12: expires
	w.Do(func(ctx *world.Context) { assert.False(t, ctx.Entities.Alive(root)) })

	// Same-tick reconnect + disconnect during grace refreshes AwayUntil.
	w.Input(world.HostIdentity, session.Connected{Identity: kim})
	w.Tick() // tick 13

	kimRoot := g.roster.Entity(kim)

	w.Input(world.HostIdentity, session.Disconnected{Identity: kim})
	w.Tick() // tick 14: AwayUntil = 17
	w.Tick() // tick 15

	w.Input(world.HostIdentity, session.Connected{Identity: kim})
	w.Input(world.HostIdentity, session.Disconnected{Identity: kim})
	w.Tick() // tick 16: refreshed AwayUntil = 19

	w.Tick() // tick 17 (old deadline): still alive
	assert.False(t, g.roster.Online(kim))
	w.Do(func(ctx *world.Context) { assert.True(t, ctx.Entities.Alive(kimRoot)) })

	w.Tick() // tick 18: still alive
	w.Do(func(ctx *world.Context) { assert.True(t, ctx.Entities.Alive(kimRoot)) })

	w.Tick() // tick 19 (refreshed deadline): expires
	w.Do(func(ctx *world.Context) { assert.False(t, ctx.Entities.Alive(kimRoot)) })
}

func TestRosterDestroyOnRestorePolicy(t *testing.T) {
	t.Parallel()

	// Test both default (no policy option) and explicit WithDestroyOnRestore().
	for _, tc := range []struct {
		name string
		opts []session.RosterOption
	}{
		{"default", []session.RosterOption{session.WithGrace(time.Second)}},
		{"explicit", []session.RosterOption{session.WithGrace(time.Second), session.WithDestroyOnRestore()}},
		{"graceOnRestore_without_grace", []session.RosterOption{session.WithGraceOnRestore()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			w := worldtest.New(t, newRosterGameFactory(tc.opts, nil))
			g := worldtest.Game[*rosterGame](w)
			alice, bob := w.Player("alice"), w.Player("bob")

			var independent world.Entity

			w.Do(func(ctx *world.Context) {
				independent = ctx.Entities.Spawn(alice)
			})

			w.Input(world.HostIdentity, session.Connected{Identity: alice})
			w.Input(world.HostIdentity, session.Connected{Identity: bob})
			w.Tick()

			aliceRoot := g.roster.Entity(alice)
			bobRoot := g.roster.Entity(bob)

			// Put bob into disconnect grace when grace > 0.
			w.Input(world.HostIdentity, session.Disconnected{Identity: bob})
			w.Tick()

			snap := w.Snapshot()

			// Restore into a fresh world.
			restored := worldtest.New(t, newRosterGameFactory(tc.opts, nil))
			require.NoError(t, restored.RestoreFrom(snap))
			rg := worldtest.Game[*rosterGame](restored)

			assert.False(t, rg.roster.Online(alice))
			assert.False(t, rg.roster.Online(bob))
			assert.True(t, rg.roster.Entity(alice).IsZero())
			assert.True(t, rg.roster.Entity(bob).IsZero())

			restored.Do(func(ctx *world.Context) {
				assert.False(t, ctx.Entities.Alive(aliceRoot))
				assert.False(t, ctx.Entities.Alive(bobRoot))
				assert.True(t, ctx.Entities.Alive(independent), "non-roster entity survives restore")
			})

			// Reconnecting after restore spawns a brand new entity.
			restored.Input(world.HostIdentity, session.Connected{Identity: alice})
			restored.Tick()
			assert.True(t, rg.roster.Online(alice))
			assert.NotEqual(t, aliceRoot, rg.roster.Entity(alice))
		})
	}
}

func TestRosterGraceOnRestorePolicy(t *testing.T) {
	t.Parallel()

	opts := []session.RosterOption{
		session.WithGrace(150 * time.Millisecond), // 3 ticks at 20Hz
		session.WithGraceOnRestore(),
	}
	wOpts := worldtest.WithOptions(world.Options{TickRate: 20})

	w := worldtest.New(t, newRosterGameFactory(opts, nil), wOpts)
	g := worldtest.Game[*rosterGame](w)
	alice, bob, carol := w.Player("alice"), w.Player("bob"), w.Player("carol")

	w.Input(world.HostIdentity, session.Connected{Identity: alice})
	w.Input(world.HostIdentity, session.Connected{Identity: bob})
	w.Input(world.HostIdentity, session.Connected{Identity: carol})
	w.Tick() // tick 1

	aliceRoot := g.roster.Entity(alice)
	bobRoot := g.roster.Entity(bob)
	carolRoot := g.roster.Entity(carol)

	// Carol enters grace on tick 2 (AwayUntil = 5); alice and bob stay online.
	w.Input(world.HostIdentity, session.Disconnected{Identity: carol})
	w.Tick() // tick 2

	snap := w.Snapshot()

	restored := worldtest.New(t, newRosterGameFactory(opts, nil), wOpts)
	require.NoError(t, restored.RestoreFrom(snap))
	rg := worldtest.Game[*rosterGame](restored)

	// Immediately after restore nobody is online, yet all three entities remain alive in grace.
	assert.False(t, rg.roster.Online(alice))
	assert.False(t, rg.roster.Online(bob))
	assert.False(t, rg.roster.Online(carol))
	restored.Do(func(ctx *world.Context) {
		assert.True(t, ctx.Entities.Alive(aliceRoot))
		assert.True(t, ctx.Entities.Alive(bobRoot))
		assert.True(t, ctx.Entities.Alive(carolRoot))
	})

	// Tick 3: first live tick after restore resolves alice and bob's deadline to 3 + 3 = 6.
	// Carol keeps her original deadline (5). Alice reconnects immediately on tick 3 and reclaims.
	restored.Input(world.HostIdentity, session.Connected{Identity: alice})
	aliceCmd := restored.Send(alice, addPoints{Amount: 5})
	bobCmd := restored.Send(bob, addPoints{Amount: 5})
	restored.Tick() // tick 3

	require.NoError(t, aliceCmd.Err())
	require.ErrorContains(t, bobCmd.Err(), "session ended")
	assert.Equal(t, aliceRoot, rg.roster.Entity(alice))
	assert.False(t, rg.roster.Online(bob))
	restored.Do(func(ctx *world.Context) {
		assert.True(t, ctx.Entities.Alive(bobRoot))
		assert.True(t, ctx.Entities.Alive(carolRoot))
	})

	// Tick 4: carol and bob still alive.
	restored.Tick() // tick 4
	restored.Do(func(ctx *world.Context) {
		assert.True(t, ctx.Entities.Alive(bobRoot))
		assert.True(t, ctx.Entities.Alive(carolRoot))
	})

	// Tick 5: carol's pre-crash deadline (5) expires; bob (deadline 6) still alive.
	restored.Tick() // tick 5
	restored.Do(func(ctx *world.Context) {
		assert.False(t, ctx.Entities.Alive(carolRoot))
		assert.True(t, ctx.Entities.Alive(bobRoot))
	})

	// Tick 6: bob's post-restore grace deadline (6) expires; alice remains online.
	restored.Tick() // tick 6
	restored.Do(func(ctx *world.Context) {
		assert.False(t, ctx.Entities.Alive(bobRoot))
		assert.True(t, ctx.Entities.Alive(aliceRoot))
	})
	assert.Equal(t, aliceRoot, rg.roster.Entity(alice))
}

func TestRosterResetRespawnsOnlineAndDropsAway(t *testing.T) {
	t.Parallel()

	opts := []session.RosterOption{
		session.WithGrace(time.Second),
		session.WithGraceOnRestore(),
	}
	configure := func(g *rosterGame) {
		g.resetAtTick = 2
		g.processInInit = true
	}

	w := worldtest.New(t, newRosterGameFactory(opts, configure))
	g := worldtest.Game[*rosterGame](w)
	alice, bob := w.Player("alice"), w.Player("bob")

	w.Input(world.HostIdentity, session.Connected{Identity: alice})
	w.Input(world.HostIdentity, session.Connected{Identity: bob})
	w.Tick() // tick 1

	oldAlice := g.roster.Entity(alice)
	oldBob := g.roster.Entity(bob)

	// Tick 2: bob enters grace and the tick requests a run reset.
	w.Input(world.HostIdentity, session.Disconnected{Identity: bob})
	w.Tick() // tick 2 (resets at commit)
	require.True(t, w.Changes().Reset)

	// Between the reset commit and the next tick's Process, dead handles are never returned.
	assert.True(t, g.roster.Entity(alice).IsZero())
	assert.False(t, g.roster.Online(alice))

	// A snapshot taken right on a reset tick restores cleanly without dead entities.
	resetSnap := w.Snapshot()
	restored := worldtest.New(t, newRosterGameFactory(opts, nil))
	require.NoError(t, restored.RestoreFrom(resetSnap))
	rg := worldtest.Game[*rosterGame](restored)
	assert.False(t, rg.roster.Online(alice))
	assert.False(t, rg.roster.Online(bob))
	restored.Tick()
	assert.False(t, rg.roster.Online(alice))

	// Tick 3: Init calls Process (and Update calls Process again idempotently).
	// Alice is respawned with a fresh entity; away bob is dropped.
	w.Tick() // tick 3

	newAlice := g.roster.Entity(alice)
	require.False(t, newAlice.IsZero())
	assert.NotEqual(t, oldAlice, newAlice)
	assert.False(t, g.roster.Online(bob))
	assert.Equal(t, []world.Identity{alice}, g.initPlayers)

	w.Do(func(ctx *world.Context) {
		assert.False(t, ctx.Entities.Alive(oldAlice))
		assert.False(t, ctx.Entities.Alive(oldBob))
		assert.True(t, ctx.Entities.Alive(newAlice))
		assert.Equal(t, alice, ctx.Entities.Owner(newAlice))
	})
}

func TestRosterOnDestroyPrunesRosterImmediately(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, newRosterGameFactory([]session.RosterOption{session.WithGrace(time.Second)}, nil))
	g := worldtest.Game[*rosterGame](w)
	alice := w.Player("alice")

	w.Input(world.HostIdentity, session.Connected{Identity: alice})
	w.Tick()
	require.True(t, g.roster.Online(alice))

	// Game destroys alice's entity mid-tick before command handling.
	g.destroyTarget = alice
	cmd := w.Send(alice, addPoints{Amount: 10})
	w.Tick()

	assert.False(t, g.roster.Online(alice))
	assert.True(t, g.roster.Entity(alice).IsZero())
	require.ErrorContains(t, cmd.Err(), "session ended")

	// A later disconnect for alice is a clean no-op.
	w.Input(world.HostIdentity, session.Disconnected{Identity: alice})
	w.Tick()
	assert.False(t, g.roster.Online(alice))
}

func TestPlayerCommandDispatchAndRejection(t *testing.T) {
	t.Parallel()

	w := worldtest.New(t, newRosterGameFactory([]session.RosterOption{session.WithGrace(time.Second)}, nil))
	g := worldtest.Game[*rosterGame](w)
	alice, bob := w.Player("alice"), w.Player("bob")

	var other world.Entity

	w.Do(func(ctx *world.Context) {
		other = ctx.Entities.Spawn(alice)
	})

	w.Input(world.HostIdentity, session.Connected{Identity: alice})
	first := w.Send(alice, addPoints{Amount: 10})
	rejected := w.Send(alice, addPoints{Amount: -5})
	last := w.Send(alice, addPoints{Amount: 2})
	offline := w.Send(bob, addPoints{Amount: 10})
	w.Tick()

	require.NoError(t, first.Err())
	require.ErrorContains(t, rejected.Err(), "positive points only")
	require.NoError(t, last.Err())
	require.ErrorContains(t, offline.Err(), "session ended")

	assert.False(t, g.scores.Has(other))

	root := g.roster.Entity(alice)
	require.False(t, root.IsZero())

	score, ok := g.scores.Get(root)
	require.True(t, ok)
	assert.Equal(t, 12, score.Points)

	// Disconnected (in grace): command rejected with "session ended", entity stays alive.
	w.Input(world.HostIdentity, session.Disconnected{Identity: alice})
	away := w.Send(alice, addPoints{Amount: 99})
	w.Tick()
	require.ErrorContains(t, away.Err(), "session ended")
	w.Do(func(ctx *world.Context) { assert.True(t, ctx.Entities.Alive(root)) })

	// Reconnected within grace: command runs on the reclaimed entity.
	w.Input(world.HostIdentity, session.Connected{Identity: alice})
	back := w.Send(alice, addPoints{Amount: 3})
	w.Tick()
	require.NoError(t, back.Err())

	score, ok = g.scores.Get(root)
	require.True(t, ok)
	assert.Equal(t, 15, score.Points)
}
