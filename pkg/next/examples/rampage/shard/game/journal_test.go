package game_test

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/shard/game"
)

// journaled is a shard of the game with what a journal needs of it.
type journaled struct {
	shard   *cardinal.Shard
	catalog *wire.Catalog
	cfg     arena.Config
}

func newJournaled(tb testing.TB, cfg arena.Config) *journaled {
	tb.Helper()

	mods, err := game.Modules(cfg)
	require.NoError(tb, err)

	shard, catalog, err := game.Bind(cardinal.ShardOptions{}, mods)
	require.NoError(tb, err)

	return &journaled{shard: shard, catalog: catalog, cfg: cfg}
}

// options are a journal's, as the host gives them to it, with snapshots often and all kept, and
// with no record let through unchecked.
func (g *journaled) options() journal.Options {
	return journal.Options{
		Catalog: g.catalog, Lock: game.WireLock(), ModuleConfig: g.cfg.Encode(),
		SnapshotEvery: 64, KeepSnapshots: -1, Strict: true,
	}
}

func (g *journaled) start(
	tb testing.TB, storage journal.Storage,
) (*journal.Journal, *journal.Driver, journal.Recovery) {
	tb.Helper()

	j, err := journal.Open(storage, g.options())
	require.NoError(tb, err)

	recovery, err := j.Recover(g.shard)
	require.NoError(tb, err)

	driver, err := journal.NewDriver(j, g.shard)
	require.NoError(tb, err)

	return j, driver, recovery
}

func (g *journaled) rows(tb testing.TB, table string) []cardinal.Entity {
	tb.Helper()

	view, ok := g.shard.View().TableByName(table)
	require.True(tb, ok, table)

	return view.Entities()
}

// position returns where an entity stands, or the origin for one that stands nowhere.
func (g *journaled) position(tb testing.TB, e cardinal.Entity) combat.Position {
	tb.Helper()

	view, ok := g.shard.View().TableByName("combat.Position")
	require.True(tb, ok)

	if row, has := view.Lookup(e); has {
		return *(*combat.Position)(row)
	}

	return combat.Position{}
}

// heroOf returns the hero of an identity, or zero.
func (g *journaled) heroOf(tb testing.TB, id cardinal.Identity) cardinal.Entity {
	tb.Helper()

	view, ok := g.shard.View().TableByName("combat.PlayerTag")
	require.True(tb, ok)

	for i := range view.Len() {
		if e, row := view.Row(i); (*combat.PlayerTag)(row).Owner == id {
			return e
		}
	}

	return 0
}

// wave returns the arena's scoreboard.
func (g *journaled) wave(tb testing.TB) arena.Wave {
	tb.Helper()

	view := g.shard.View()

	for i := range view.Singletons() {
		if entry, value := view.Singleton(i); entry.Name == "arena.Wave" {
			return *(*arena.Wave)(value)
		}
	}

	require.Fail(tb, "the shard has no arena.Wave")

	return arena.Wave{}
}

// planner plans what a few players send. What it plans for a tick depends on the tick and on the
// entities the shard has, so it plans on the live shard and nowhere else.
type planner struct {
	r       *rand.Rand
	players int
	seq     uint64
}

func (p *planner) name(i int) string { return fmt.Sprintf("player-%d", i) }

func (p *planner) identity(i int) cardinal.Identity { return cardinal.PlayerIdentity(p.name(i)) }

// connects are the signals a host sends when every player opens a session.
func (p *planner) connects() []cardinal.Input {
	inputs := make([]cardinal.Input, 0, p.players)
	for i := range p.players {
		inputs = append(inputs, cardinal.Input{
			Sender: cardinal.HostIdentity, Body: transport.Connected{Identity: p.identity(i)},
		})
	}

	return inputs
}

// inputs plans one tick of play on a shard: the players fight what is nearest to them.
func (p *planner) inputs(tb testing.TB, g *journaled) []cardinal.Input {
	tb.Helper()

	var inputs []cardinal.Input

	mobs := g.rows(tb, "combat.EnemyTag")

	for i := range p.players {
		var body any

		here := g.position(tb, g.heroOf(tb, p.identity(i)))
		target, aim := cardinal.Entity(0), combat.Position{}

		for _, mob := range mobs {
			at := g.position(tb, mob)
			if target == 0 || math.Hypot(at.X-here.X, at.Y-here.Y) < math.Hypot(aim.X-here.X, aim.Y-here.Y) {
				target, aim = mob, at
			}
		}

		switch roll := p.r.IntN(100); {
		case roll < 40:
			if p.r.IntN(8) == 0 && len(mobs) > 0 {
				target = mobs[p.r.IntN(len(mobs))]
			}

			body = arena.Cast{Slot: p.r.Uint32N(arena.CastSlots + 1), Target: target}
		case roll < 60:
			body = arena.Swing{X: aim.X - here.X, Y: aim.Y - here.Y, Thrust: p.r.IntN(3) == 0}
		case roll < 72:
			body = arena.Move{X: -here.X + p.r.Float64() - 0.5, Y: -here.Y + p.r.Float64() - 0.5}
		case roll < 76:
			body = combat.AttackPlayerCommand{TargetNickname: p.name(p.r.IntN(p.players)), Damage: 20}
		case roll < 79:
			body = combat.InflictStatusEffectCommand{
				Target: target, StatusKind: combat.StatusKindBurning, DurationSeconds: 1.5, DPS: 8,
				StackBehavior: combat.StackBehaviorStack,
			}
		case roll == 99 && p.r.IntN(4) == 0:
			body = arena.Trip{}
		case roll == 98 && p.r.IntN(4) == 0:
			inputs = append(inputs, cardinal.Input{
				Sender: cardinal.HostIdentity, Body: transport.Disconnected{Identity: p.identity(i)},
			})
		case roll == 97:
			inputs = append(inputs, cardinal.Input{
				Sender: cardinal.HostIdentity, Body: transport.Connected{Identity: p.identity(i)},
			})
		}

		if body != nil {
			p.seq++
			inputs = append(inputs, cardinal.Input{Sender: p.identity(i), Seq: p.seq, Body: body})
		}
	}

	return inputs
}

// TestJournalReplaysTheGame runs the game on a journal, through runs that end, ticks that abort
// and a crash of the process in the middle, and then replays the journal on another shard: every
// tick of the replay has the digest the live shard had, from the first tick and from a snapshot
// in the middle.
//
// This is what makes the arena's physics stand-in safe to keep outside the state: the shard that
// recovers and the shard that replays have a Field nothing has filled, and arrive where the live
// shard was all the same.
func TestJournalReplaysTheGame(t *testing.T) {
	t.Parallel()

	const (
		ticks   = 900
		crashAt = 437
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	cfg := arena.TierS()
	cfg.Mobs = 80
	cfg.RunTicks = 260
	cfg.Chaos = true

	plan := &planner{r: rand.New(rand.NewPCG(21, 12)), players: cfg.Seats}

	var (
		digests = make([]uint64, ticks+1)
		replies = make(map[cardinal.ReplyCode]int)
		aborted int
		heroes  int
		// slain counts the mobs killed in the runs that ended, and last is the count of the run
		// being played.
		slain, last uint64
	)

	drive := func(g *journaled, driver *journal.Driver, inputs []cardinal.Input) {
		res, err := driver.Tick(cardinal.TickInput{Inputs: inputs})
		require.NoError(t, err)
		require.Len(t, res.Replies, len(inputs))

		digests[res.Tick] = res.Digest

		for i, reply := range res.Replies {
			replies[reply.Code]++

			if _, tripped := inputs[i].Body.(arena.Trip); tripped {
				require.Equal(t, cardinal.CodeInternal, reply.Code)

				aborted++
			}
		}

		heroes = max(heroes, len(g.rows(t, "arena.Hero")))

		now := g.wave(t).Slain
		if now < last {
			slain += last
		}

		last = now
	}

	// The first process, until it is killed.
	storage := journal.NewMemStorage()
	first := newJournaled(t, cfg)

	j, driver, recovery := first.start(t, storage)
	require.True(t, recovery.Fresh)

	drive(first, driver, plan.connects())

	for first.shard.TickNum() < crashAt {
		drive(first, driver, plan.inputs(t, first))
	}

	require.NoError(t, j.Sync(ctx))

	left := storage.Crash()

	// The second process recovers from what the first left, and plays on. Its host tells the
	// shard that it started again, and its players connect again.
	second := newJournaled(t, cfg)

	j2, driver2, recovery := second.start(t, left)

	require.Equal(t, cardinal.TickNum(crashAt), recovery.Tick)
	require.Zero(t, recovery.Unverified)
	require.Positive(t, recovery.Replayed)
	require.Equal(t, digests[crashAt], second.shard.Digest())
	require.Equal(t, second.shard.Digest(), second.shard.RecomputeDigest())

	restart := append([]cardinal.Input{{Sender: cardinal.HostIdentity, Body: transport.Started{StreamEpoch: 2}}},
		plan.connects()...)
	drive(second, driver2, restart)

	for second.shard.TickNum() < ticks {
		drive(second, driver2, plan.inputs(t, second))
	}

	require.NoError(t, j2.Sync(ctx))

	slain += last

	t.Logf("%d ticks in %d runs: replies %v, %d ticks aborted, at most %d heroes, %d mobs slain",
		ticks, second.wave(t).Run, replies, aborted, heroes, slain)

	require.Positive(t, aborted, "no tick aborted")
	require.Greater(t, slain, uint64(ticks/10), "the heroes did not fight")
	require.Greater(t, second.wave(t).Run, uint32(2), "no run ended")
	require.Equal(t, cfg.Seats, heroes)
	require.Positive(t, replies[cardinal.CodeOK])
	require.Positive(t, replies[cardinal.CodeRejected])

	// The replay, from the first tick and from the middle.
	for _, from := range []cardinal.TickNum{1, 65, crashAt + 1, 800} {
		replica := newJournaled(t, cfg)
		seen := 0

		err := j2.Replay(replica.shard, from, ticks, func(res cardinal.TickResult) {
			require.Equal(t, digests[res.Tick], res.Digest, "tick %d of the replay from %d", res.Tick, from)

			seen++
		})
		require.NoError(t, err, "the replay from %d", from)
		require.Equal(t, ticks-int(from)+1, seen)
		assert.Equal(t, second.shard.Digest(), replica.shard.Digest())
	}

	require.NoError(t, j2.Close(ctx))
	require.NoError(t, j.Close(ctx))
}
