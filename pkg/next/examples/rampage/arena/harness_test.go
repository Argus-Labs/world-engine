package arena_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/cardinaltest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard/game"
)

// small is an arena a test can read at a glance: two seats, a few mobs, no wall.
func small() arena.Config {
	return arena.Config{Seats: 2, Mobs: 6, SpawnsPerTick: 2, HalfExtent: 12, Seed: 7, DebugCommands: true}
}

func modules(tb testing.TB, cfg arena.Config) []cardinal.ModuleDef {
	tb.Helper()

	mods, err := game.Modules(cfg)
	require.NoError(tb, err)

	return mods
}

func newWorld(tb testing.TB, cfg arena.Config) *cardinaltest.World {
	tb.Helper()

	return cardinaltest.New(tb, modules(tb, cfg)...)
}

func playerName(i int) string { return fmt.Sprintf("player-%d", i) }

func player(i int) cardinal.Identity { return cardinal.PlayerIdentity(playerName(i)) }

// connect tells the shard, as its host would, that the players have opened sessions.
func connect(w *cardinaltest.World, players ...int) {
	for _, i := range players {
		cardinaltest.SendSignal(w, transport.Connected{Identity: player(i)})
	}
}

func disconnect(w *cardinaltest.World, players ...int) {
	for _, i := range players {
		cardinaltest.SendSignal(w, transport.Disconnected{Identity: player(i)})
	}
}

// heroOf returns the hero of a player, or zero.
func heroOf(w *cardinaltest.World, i int) cardinal.Entity {
	for _, e := range w.OwnedBy(player(i)) {
		if cardinaltest.Has[arena.Hero](w, e) {
			return e
		}
	}

	return 0
}

// enemies returns the mobs and the boss, in the order of combat's table of them.
func enemies(tb testing.TB, w *cardinaltest.World) []cardinal.Entity {
	tb.Helper()

	view, ok := w.Shard().View().TableByName("combat.EnemyTag")
	require.True(tb, ok)

	return append([]cardinal.Entity(nil), view.Entities()...)
}

func position(w *cardinaltest.World, e cardinal.Entity) combat.Position {
	pos, _ := cardinaltest.Get[combat.Position](w, e)

	return pos
}

func distance(a, b combat.Position) float64 {
	return math.Hypot(a.X-b.X, a.Y-b.Y)
}

// nearestMob returns the living enemy nearest to a place, or zero when there is none.
func nearestMob(w *cardinaltest.World, mobs []cardinal.Entity, from combat.Position) cardinal.Entity {
	var (
		best cardinal.Entity
		near = math.Inf(1)
	)

	for _, mob := range mobs {
		if d := distance(from, position(w, mob)); d < near {
			best, near = mob, d
		}
	}

	return best
}

// sent is one command a script sent, and what became of it.
type sent struct {
	kind   string
	result cardinaltest.Result
}

// script plays the players of an arena. What it sends in a tick depends on the tick's number and
// on the shard's state alone, so two worlds in the same state are sent the same things: that is
// what lets RequireDeterministic step two worlds with one script.
type script struct {
	seed    uint64
	players int
	// chaos makes a player send a Trip now and then.
	chaos bool
	// churn makes the players leave and come back now and then.
	churn bool
}

// step queues the inputs of the tick with the given index and returns the commands among them.
func (s script) step(tb testing.TB, w *cardinaltest.World, tick int) []sent {
	tb.Helper()

	if tick == 0 {
		for i := range s.players {
			connect(w, i)
		}

		return nil
	}

	mobs := enemies(tb, w)

	var out []sent

	for i := range s.players {
		r := rand.New(rand.NewPCG(s.seed, uint64(tick)<<8|uint64(i)))

		if s.churn && r.IntN(300) == 0 {
			disconnect(w, i)
		}

		if s.churn && r.IntN(100) == 0 {
			connect(w, i)
		}

		out = s.act(w, r, i, mobs, out)
	}

	return out
}

// act queues what one player does in one tick.
func (s script) act(
	w *cardinaltest.World, r *rand.Rand, i int, mobs []cardinal.Entity, out []sent,
) []sent {
	id := player(i)

	send := func(kind string, body any) {
		out = append(out, sent{kind: kind, result: w.Send(id, body)})
	}

	hero := heroOf(w, i)
	here := position(w, hero)
	target := nearestMob(w, mobs, here)
	aim := position(w, target)

	switch roll := r.IntN(100); {
	case roll < 45:
		// Mostly at what is nearest, sometimes at anything, which is often too far.
		if r.IntN(6) == 0 && len(mobs) > 0 {
			target = mobs[r.IntN(len(mobs))]
		}

		send("cast", arena.Cast{Slot: uint32(r.IntN(arena.CastSlots)), Target: target})
	case roll < 65:
		send("swing", arena.Swing{X: aim.X - here.X, Y: aim.Y - here.Y, Thrust: r.IntN(3) == 0})
	case roll < 75:
		// Toward the middle more often than not, so that the heroes stay where the mobs are.
		x, y := r.Float64()*2-1, r.Float64()*2-1
		if r.IntN(2) == 0 {
			x, y = -here.X, -here.Y
		}

		send("move", arena.Move{X: x, Y: y})
	case roll < 78:
		send("attack", combat.AttackPlayerCommand{TargetNickname: playerName(r.IntN(s.players)), Damage: 20})
	case roll < 80:
		cmd := combat.InflictStatusEffectCommand{
			Target: target, StatusKind: combat.StatusKindBurning, DurationSeconds: 1.5, DPS: 8,
			StackBehavior: combat.StackBehaviorStack,
		}

		switch r.IntN(8) {
		case 0:
			cmd.Target, cmd.TargetSelector = 0, "all_mobs"
		case 1:
			cmd.StatusKind = "no such status"
		}

		send("inflict", cmd)
	case roll < 82:
		// What a client must not be able to do: a hook that is not there, a direction that is
		// not a number, a swing at nothing, a cast at a hero.
		switch r.IntN(4) {
		case 0:
			send("cast", arena.Cast{Slot: 99, Target: target})
		case 1:
			send("move", arena.Move{X: math.NaN(), Y: 1})
		case 2:
			send("swing", arena.Swing{})
		default:
			send("cast", arena.Cast{Target: hero})
		}
	case s.chaos && roll == 99 && r.IntN(8) == 0:
		send("trip", arena.Trip{})
	}

	return out
}
