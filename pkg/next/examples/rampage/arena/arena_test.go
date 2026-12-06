package arena_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard/game"
)

func requireRejected(t *testing.T, want string, result cardinaltest.Result) {
	t.Helper()

	err := result.Err()
	require.Error(t, err)
	require.True(t, cardinal.IsRejection(err), "not a rejection: %v", err)
	require.ErrorContains(t, err, want)
}

func TestConfig(t *testing.T) {
	t.Parallel()

	require.NoError(t, arena.TierS().Validate())
	require.NoError(t, arena.TierR().Validate())

	for name, edit := range map[string]func(*arena.Config){
		"no seats":       func(c *arena.Config) { c.Seats = 0 },
		"too many seats": func(c *arena.Config) { c.Seats = arena.MaxSeats + 1 },
		"no spawns":      func(c *arena.Config) { c.SpawnsPerTick = 0 },
		"too small":      func(c *arena.Config) { c.HalfExtent = 1 },
		"not a number":   func(c *arena.Config) { c.HalfExtent = math.NaN() },
		"negative run":   func(c *arena.Config) { c.RunTicks = -1 },
		"empty wall":     func(c *arena.Config) { c.Walls = []arena.Wall{{MinX: 1, MaxX: 1, MinY: 0, MaxY: 1}} },
	} {
		cfg := arena.TierS()
		edit(&cfg)

		_, err := game.Modules(cfg)
		require.Error(t, err, name)
	}

	// The encoding names everything a run depends on.
	base := arena.TierS()
	other := base
	other.Walls = []arena.Wall{{MinX: -1, MinY: 7, MaxX: 1, MaxY: 9.5}}

	assert.Equal(t, base.Encode(), arena.TierS().Encode())
	assert.NotEqual(t, base.Encode(), other.Encode())
	assert.NotEqual(t, base.Encode(), arena.TierR().Encode())
}

// TestSeating: an identity that connects gets a hero with everything combat needs of a player,
// and is told which it is; it keeps the hero when it leaves and comes back; and an identity that
// finds every seat taken gets none.
func TestSeating(t *testing.T) {
	t.Parallel()

	w := newWorld(t, small())

	connect(w, 0)
	w.Tick()

	hero := heroOf(w, 0)
	require.False(t, hero.IsZero())

	welcomes := cardinaltest.Events[arena.Welcome](w)
	require.Equal(t, []arena.Welcome{{Identity: player(0), Hero: hero, Seat: 0}}, welcomes)

	tag, _ := cardinaltest.Get[combat.PlayerTag](w, hero)
	assert.Equal(t, combat.PlayerTag{Owner: player(0), Nickname: playerName(0), Level: 1}, tag)
	assert.True(t, cardinaltest.Has[combat.Health](w, hero))
	assert.True(t, cardinaltest.Has[combat.Stats](w, hero))
	assert.True(t, cardinaltest.Has[combat.MeleeHistory](w, hero))
	assert.Len(t, w.Children(hero), 2, "its abilities are its children")

	// A second session of an identity that is here changes nothing.
	connect(w, 0)
	w.Tick()

	assert.Equal(t, hero, heroOf(w, 0))
	assert.Empty(t, cardinaltest.Events[arena.Welcome](w))

	// It leaves: the hero stays, away.
	disconnect(w, 0)
	w.Tick()

	intent, _ := cardinaltest.Get[arena.Intent](w, hero)
	assert.True(t, intent.Away)

	// It comes back, to the same hero.
	connect(w, 0)
	w.Tick()

	intent, _ = cardinaltest.Get[arena.Intent](w, hero)
	assert.False(t, intent.Away)
	assert.Equal(t, hero, heroOf(w, 0))

	// The second seat, and then no more.
	connect(w, 1, 2)
	w.Tick()

	assert.False(t, heroOf(w, 1).IsZero())
	assert.True(t, heroOf(w, 2).IsZero())
	assert.Len(t, cardinaltest.Events[arena.Welcome](w), 1)

	watching := w.Send(player(2), arena.Move{X: 1})
	w.Tick()

	requireRejected(t, arena.RejectNoHero, watching)
}

// TestLobbyBalance: of an identity's sessions that open and end in one tick, the balance decides
// whether it is here.
func TestLobbyBalance(t *testing.T) {
	t.Parallel()

	w := newWorld(t, small())

	connect(w, 0)
	w.Tick()

	hero := heroOf(w, 0)

	away := func() bool {
		intent, _ := cardinaltest.Get[arena.Intent](w, hero)

		return intent.Away
	}

	// Its session ended and another opened: it is here.
	disconnect(w, 0)
	connect(w, 0)
	w.Tick()

	assert.False(t, away())

	// The host process started again: nobody is here until they connect.
	cardinaltest.SendSignal(w, transport.Started{StreamEpoch: 2})
	w.Tick()

	assert.True(t, away())

	// A start and the first session after it, in one tick.
	cardinaltest.SendSignal(w, transport.Started{StreamEpoch: 3})
	connect(w, 0)
	w.Tick()

	assert.False(t, away())
}

// TestMove: a hero walks where it is pointed, at the same pace whatever the length of the vector
// above one, and stops at the wall of the arena.
func TestMove(t *testing.T) {
	t.Parallel()

	cfg := small()
	cfg.Mobs = 0
	w := newWorld(t, cfg)

	connect(w, 0)
	w.Tick()

	hero := heroOf(w, 0)
	start := position(w, hero)

	ok := w.Send(player(0), arena.Move{X: 30})
	w.Tick()
	require.NoError(t, ok.Err())

	after := position(w, hero)
	assert.InDelta(t, 0.3, after.X-start.X, 1e-12)
	assert.InDelta(t, start.Y, after.Y, 1e-12)

	heading, _ := cardinaltest.Get[arena.Heading](w, hero)
	assert.Equal(t, arena.Heading{X: 1}, heading)

	w.TickN(100)

	assert.InDelta(t, cfg.HalfExtent, position(w, hero).X, 1e-12, "it stops at the edge")

	bad := w.Send(player(0), arena.Move{X: math.Inf(1)})
	stop := w.Send(player(0), arena.Move{})
	w.Tick()

	requireRejected(t, arena.RejectBadDirection, bad)
	require.NoError(t, stop.Err())

	at := position(w, hero)
	w.TickN(3)

	assert.Equal(t, at, position(w, hero), "the zero vector stops it")
}

// TestCast: a cast raises its hook on the target, which combat resolves in the same tick; and
// each thing that can be wrong with a cast is told to the client.
func TestCast(t *testing.T) {
	t.Parallel()

	cfg := small()
	cfg.Mobs = 1
	cfg.HalfExtent = 40
	cfg.Walls = []arena.Wall{{MinX: -1, MinY: 5, MaxX: 1, MaxY: 6}}
	w := newWorld(t, cfg)

	connect(w, 0)
	w.Tick()

	hero := heroOf(w, 0)
	mobs := enemies(t, w)
	require.Len(t, mobs, 2, "one mob and the boss")

	var mob, boss cardinal.Entity

	for _, e := range mobs {
		if tag, _ := cardinaltest.Get[combat.EnemyTag](w, e); tag.IsBoss {
			boss = e
		} else {
			mob = e
		}
	}

	// Far away: the mob was spawned on the rim.
	far := w.Send(player(0), arena.Cast{Target: mob})
	w.Tick()

	requireRejected(t, arena.RejectOutOfRange, far)

	// The boss is in the middle, in range. The bolt hurts it.
	before, _ := cardinaltest.Get[combat.Health](w, boss)
	bolt := w.Send(player(0), arena.Cast{Target: boss})
	w.Tick()
	require.NoError(t, bolt.Err())

	after, _ := cardinaltest.Get[combat.Health](w, boss)
	assert.Less(t, after.HP, before.HP)

	state, _ := cardinaltest.Get[arena.Hero](w, hero)
	assert.Equal(t, uint32(1), state.Casts)

	// The ability is not ready in the next tick, and is in the one after.
	soon := w.Send(player(0), arena.Cast{Target: boss})
	w.Tick()

	requireRejected(t, arena.RejectCooldown, soon)

	ready := w.Send(player(0), arena.Cast{Slot: 3, Target: boss})
	w.Tick()
	require.NoError(t, ready.Err())

	w.TickN(2)

	// What is not a target.
	noSlot := w.Send(player(0), arena.Cast{Slot: arena.CastSlots, Target: boss})
	self := w.Send(player(0), arena.Cast{Target: hero})
	nothing := w.Send(player(0), arena.Cast{})
	w.Tick()

	requireRejected(t, arena.RejectNoSlot, noSlot)
	requireRejected(t, arena.RejectNoTarget, self)
	requireRejected(t, arena.RejectNoTarget, nothing)

	// Behind the wall: the hero stands south of it and the mob is put north of it.
	cardinaltest.Set(w, hero, combat.Position{X: 0, Y: 3})
	cardinaltest.Set(w, mob, combat.Position{X: 0, Y: 8})

	hidden := w.Send(player(0), arena.Cast{Target: mob})
	w.Tick()

	requireRejected(t, arena.RejectNoSight, hidden)
}

// TestSwing: a swing is resolved by combat's melee system against the arena's field: it hits the
// mobs its shape touches, and not the one behind the hero or the one behind a wall.
func TestSwing(t *testing.T) {
	t.Parallel()

	cfg := small()
	cfg.Mobs = 3
	cfg.Walls = []arena.Wall{{MinX: 5.9, MinY: -1, MaxX: 6.1, MaxY: 1}}
	w := newWorld(t, cfg)

	connect(w, 0)
	w.TickN(2)

	hero := heroOf(w, 0)

	var mobs []cardinal.Entity

	for _, e := range enemies(t, w) {
		if tag, _ := cardinaltest.Get[combat.EnemyTag](w, e); !tag.IsBoss {
			mobs = append(mobs, e)
		} else {
			// Out of the way.
			cardinaltest.Set(w, e, combat.Position{X: -10, Y: -10})
		}
	}

	require.Len(t, mobs, 3)

	inFront, behind, walled := mobs[0], mobs[1], mobs[2]

	cardinaltest.Set(w, hero, combat.Position{X: 4, Y: 0})
	cardinaltest.Set(w, inFront, combat.Position{X: 4, Y: 2})
	cardinaltest.Set(w, behind, combat.Position{X: 4, Y: -2})
	cardinaltest.Set(w, walled, combat.Position{X: 6.5, Y: 0})

	hp := func(e cardinal.Entity) int {
		h, _ := cardinaltest.Get[combat.Health](w, e)

		return h.HP
	}

	// The mobs are of whatever kinds the spawner drew, each with its own health.
	full := map[cardinal.Entity]int{inFront: hp(inFront), behind: hp(behind), walled: hp(walled)}

	// An arc to the north takes the mob in front.
	arc := w.Send(player(0), arena.Swing{Y: 5})
	w.Tick()
	require.NoError(t, arc.Err())

	assert.Less(t, hp(inFront), full[inFront])
	assert.Equal(t, full[behind], hp(behind))
	assert.Equal(t, full[walled], hp(walled))

	state, _ := cardinaltest.Get[arena.Hero](w, hero)
	assert.Equal(t, uint32(1), state.Swings)

	// The weapon is not ready at once.
	again := w.Send(player(0), arena.Swing{Y: 1})
	w.Tick()

	requireRejected(t, arena.RejectCooldown, again)

	// The mobs walk between swings: put them back.
	place := func() {
		w.TickN(6)
		cardinaltest.Set(w, hero, combat.Position{X: 4, Y: 0})
		cardinaltest.Set(w, inFront, combat.Position{X: 4, Y: 2})
		cardinaltest.Set(w, behind, combat.Position{X: 4, Y: -2})
		cardinaltest.Set(w, walled, combat.Position{X: 6.5, Y: 0})
	}

	// A jab to the east reaches where the walled mob stands, and the wall is in the way.
	place()

	jab := w.Send(player(0), arena.Swing{X: 1, Thrust: true})
	w.Tick()
	require.NoError(t, jab.Err())

	assert.Equal(t, full[walled], hp(walled), "the wall hides it")

	// A jab to the south takes the mob behind.
	place()

	south := w.Send(player(0), arena.Swing{Y: -1, Thrust: true})
	w.Tick()
	require.NoError(t, south.Err())

	assert.Less(t, hp(behind), full[behind])

	none := w.Send(player(0), arena.Swing{})
	w.Tick()

	requireRejected(t, arena.RejectNoDirection, none)
}

// TestContactAndRevive: a mob that reaches a hero hurts it through combat's contact damage; a
// hero that goes down cannot act, is left alone by the mobs, and is on its feet again after a
// while, at full health.
func TestContactAndRevive(t *testing.T) {
	t.Parallel()

	cfg := small()
	cfg.Mobs = 4
	w := newWorld(t, cfg)

	connect(w, 0)
	w.Tick()

	hero := heroOf(w, 0)

	// The mobs walk in from the rim and reach the hero.
	hurtAt := 0

	for tick := range 400 {
		w.Tick()

		if hp, _ := cardinaltest.Get[combat.Health](w, hero); hp.HP < hp.MaxHP {
			hurtAt = tick

			break
		}
	}

	require.Positive(t, hurtAt, "no mob reached the hero")

	contacts := cardinaltest.GetSingleton[combat.ActiveContacts](w)
	require.Positive(t, contacts.Pairs.Len())

	// Nearly dead: the next contact brings it down.
	cardinaltest.Set(w, hero, combat.Health{HP: 1, MaxHP: 1500, BaseMaxHP: 1500})

	downAt := cardinal.TickNum(0)

	for range 40 {
		w.Tick()

		if down, _ := cardinaltest.Get[combat.DownedState](w, hero); down.IsDowned {
			downAt = w.TickNum()

			break
		}
	}

	require.NotZero(t, downAt, "the hero did not go down")

	cast := w.Send(player(0), arena.Cast{Target: enemies(t, w)[0]})
	swing := w.Send(player(0), arena.Swing{X: 1})
	w.Tick()

	requireRejected(t, arena.RejectDown, cast)
	requireRejected(t, arena.RejectDown, swing)

	var revived []arena.HeroRevived

	for w.TickNum() < downAt+80 && len(revived) == 0 {
		w.Tick()

		revived = cardinaltest.Events[arena.HeroRevived](w)
	}

	require.Equal(t, []arena.HeroRevived{{Hero: hero, HP: 1500}}, revived)
	assert.Equal(t, downAt+60, w.TickNum())

	down, _ := cardinaltest.Get[combat.DownedState](w, hero)
	assert.False(t, down.IsDowned)
	assert.Equal(t, 1, down.ConsecutiveDownedCount)

	hp, _ := cardinaltest.Get[combat.Health](w, hero)
	assert.Equal(t, 1500, hp.HP)
}

// TestRegen: a hero that is hurt gets health back through combat's queue of health intents, which
// holds the intent across a tick boundary.
func TestRegen(t *testing.T) {
	t.Parallel()

	cfg := small()
	cfg.Mobs = 0
	w := newWorld(t, cfg)

	connect(w, 0)
	w.Tick()

	hero := heroOf(w, 0)

	// The boss would walk over and hurt the hero.
	for _, e := range enemies(t, w) {
		w.Destroy(e)
	}

	cardinaltest.Set(w, hero, combat.Health{HP: 1000, MaxHP: 1500, BaseMaxHP: 1500})

	queued := false

	for range 20 {
		w.Tick()

		if intents := cardinaltest.Queued[combat.HealthIntent](w); len(intents) > 0 {
			require.Equal(t, []combat.HealthIntent{{Player: hero, DeltaHP: 15}}, intents)

			queued = true

			break
		}
	}

	require.True(t, queued, "no intent was queued")

	hp, _ := cardinaltest.Get[combat.Health](w, hero)
	assert.Equal(t, 1000, hp.HP, "the intent waits for the next tick")

	w.Tick()

	hp, _ = cardinaltest.Get[combat.Health](w, hero)
	assert.Equal(t, 1015, hp.HP)
	assert.Empty(t, cardinaltest.Queued[combat.HealthIntent](w))
}

// TestRunEnds: a run that has lasted its ticks is reset, and the next one seats the identities
// that are still connected, with the scoreboard started again and other random numbers.
func TestRunEnds(t *testing.T) {
	t.Parallel()

	cfg := small()
	cfg.RunTicks = 50
	w := newWorld(t, cfg)

	connect(w, 0, 1)
	w.TickN(10)
	disconnect(w, 1)

	first := cardinaltest.GetSingleton[arena.Wave](w)
	require.Equal(t, uint32(1), first.Run)

	var over []arena.RunOver

	for len(over) == 0 {
		require.Less(t, w.TickNum(), cardinal.TickNum(60))
		w.Tick()

		over = cardinaltest.Events[arena.RunOver](w)
	}

	require.Len(t, over, 1)
	assert.Equal(t, uint32(1), over[0].Run)
	assert.Empty(t, enemies(t, w), "the reset took every entity")
	assert.True(t, heroOf(w, 0).IsZero())

	w.Tick()

	second := cardinaltest.GetSingleton[arena.Wave](w)
	assert.Equal(t, uint32(2), second.Run)
	assert.Equal(t, w.TickNum(), second.StartedAt)

	// Player 0 is still here and is seated again; player 1 left and is not.
	assert.False(t, heroOf(w, 0).IsZero())
	assert.True(t, heroOf(w, 1).IsZero())
	assert.Equal(t, []arena.Welcome{{Identity: player(0), Hero: heroOf(w, 0), Seat: 0}},
		cardinaltest.Events[arena.Welcome](w))

	flags := cardinaltest.GetSingleton[combat.DebugFlags](w)
	assert.True(t, flags.EnableDebugCommands, "combat's switches are set again")

	// Player 1 comes back, into the new run.
	connect(w, 1)
	w.Tick()

	assert.False(t, heroOf(w, 1).IsZero())
}

// TestTrip: in an arena built for it a Trip aborts its tick, and the state is as it was.
func TestTrip(t *testing.T) {
	t.Parallel()

	calm := newWorld(t, small())
	connect(calm, 0)

	refused := calm.Send(player(0), arena.Trip{})
	calm.Tick()

	requireRejected(t, arena.RejectNoChaos, refused)

	cfg := small()
	cfg.Chaos = true
	w := newWorld(t, cfg)

	connect(w, 0)
	w.TickN(5)

	digest, tick := w.Digest(), w.TickNum()

	w.Send(player(0), arena.Trip{})

	_, err := w.TickErr()
	require.ErrorIs(t, err, cardinal.ErrTickAborted)
	assert.Equal(t, digest, w.Digest())
	assert.Equal(t, tick, w.TickNum())
}
