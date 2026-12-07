package host_test

import (
	"context"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
)

// -------------------------------------------------------------------------------------------------
// The Tier S world: the one combat's own benchmark ticks, behind a host
// -------------------------------------------------------------------------------------------------

const (
	tierSPlayers = 4
	tierSMobs    = 200
	// tierSHits is the number of ability hits that land each tick.
	tierSHits = 10
)

// tierSWorld is what the seed tells the benchmark about the world it made.
type tierSWorld struct {
	players []cardinal.Entity
	mobs    []cardinal.Entity
}

// SeedTierS is the Init system that populates a shard as combat's BenchmarkRampageCombatTick200Mobs
// populates its own: 4 players with 4 abilities each, 200 mobs and a boss, 40 DoTs and 40 buffs,
// 20 mobs stunned, marked and stacked, 10 active contacts. The players are the test's players, so
// that their clients can hit their heroes.
type SeedTierS struct {
	World *tierSWorld

	Entities  cardinal.Entities
	Tags      cardinal.Write[combat.PlayerTag]
	Health    cardinal.Write[combat.Health]
	Position  cardinal.Write[combat.Position]
	Velocity  cardinal.Write[combat.Velocity]
	Metric    cardinal.Write[combat.Metric]
	Stats     cardinal.Write[combat.Stats]
	Wildcards cardinal.Write[combat.PlayerWildcards]
	Abilities cardinal.Write[combat.AbilityInstance]
	Runtimes  cardinal.Write[combat.AbilityRuntime]
	Enemies   cardinal.Write[combat.EnemyTag]
	EnemyStat cardinal.Write[combat.EnemyStats]
	Bosses    cardinal.Write[combat.BossMetadata]
	Burns     cardinal.Write[combat.DoT]
	Buffs     cardinal.Write[combat.Buff]
	BuffLists cardinal.Write[combat.BuffList]
	Stunned   cardinal.Write[combat.Stunned]
	Marks     cardinal.Write[combat.RendMark]
	Stacks    cardinal.Write[combat.StackState]
	Flags     cardinal.WriteSingleton[combat.DebugFlags]
	Contacts  cardinal.WriteSingleton[combat.ActiveContacts]
}

// Run implements the system.
func (s SeedTierS) Run(cardinal.Tick) {
	const world cardinal.Identity = "world"

	w := s.World
	w.players, w.mobs = w.players[:0], w.mobs[:0]

	s.Flags.Set(combat.DebugFlags{EnableDebugCommands: true})

	for i := range tierSPlayers {
		owner := playerIdentity(i)
		p := s.Entities.Spawn(owner)

		s.Tags.Set(p, combat.PlayerTag{Owner: owner, Nickname: heroName(i)})
		s.Health.Set(p, combat.Health{HP: heroHP, MaxHP: heroHP, BaseMaxHP: heroHP})
		s.Position.Set(p, combat.Position{X: float64(i * 4)})
		s.Velocity.Set(p, combat.Velocity{})
		s.Metric.Set(p, combat.Metric{})
		s.Stats.Set(p, combat.Stats{
			Power: 120, OffensivePotency: 110, SupportivePotency: 100, DamageDealtMultiplier: 1,
		})
		s.Wildcards.Set(p, combat.PlayerWildcards{
			DamageMultiplier: 1.15, ProjectileDamageMultiplier: 1.1, CritDamageBonus: 0.25,
		})

		w.players = append(w.players, p)

		for slot := range 4 {
			ability := s.Entities.SpawnChild(p)

			s.Abilities.Set(ability, combat.AbilityInstance{
				Owner: p, Kit: combat.AbilityKit{AbilityID: fmt.Sprintf("ab_%d", slot)}, NumberOfCasts: 1,
			})
			s.Runtimes.Set(ability, combat.AbilityRuntime{
				OwnerEntity: p, IsAutoCast: slot < 3, Phase: combat.AbilityPhaseIdle,
				CooldownRemaining: 1000, CooldownStarted: true,
			})
		}
	}

	for i := range tierSMobs {
		m := s.Entities.Spawn(world)

		s.Enemies.Set(m, combat.EnemyTag{Type: "fodder", IsElite: i%20 == 0})
		s.EnemyStat.Set(m, combat.EnemyStats{ContactDamage: 5, PierceValue: 1, BodyRadius: 0.5})
		s.Health.Set(m, combat.Health{HP: heroHP, MaxHP: heroHP})
		s.Position.Set(m, combat.Position{X: float64(i%20) * 1.5, Y: float64(i/20) * 1.5})

		w.mobs = append(w.mobs, m)

		if i < 20 {
			var stacks combat.StackState

			stacks.Apply(combat.StackApplication{
				Key: "sliced", Count: 3, DurationTicks: 1 << 30, SlowPerStep: 0.15, SlowStepSize: 3,
			}, 0)

			s.Stunned.Set(m, combat.Stunned{UntilTick: 1 << 30, EffectID: "stun"})
			s.Marks.Set(m, combat.RendMark{UntilTick: 1 << 30})
			s.Stacks.Set(m, stacks)
		}

		if i < 40 {
			source := w.players[i%tierSPlayers]

			s.Burns.Set(s.Entities.SpawnChild(m), combat.DoT{
				Target: m, Source: source, DamagePerTick: 4, IsInfinite: true,
				TickInterval: 20, ElapsedTickInterval: uint32(i % 20), StatusKind: combat.StatusKindBurning,
				Tag: "burn",
			})
			s.Buffs.Set(s.Entities.SpawnChild(m), combat.Buff{
				Target: m, Source: source, BuffType: combat.BuffTypeMovementSpeed,
				ModifierAmount: -0.25, Infinite: true, Tag: "chill",
			})
			s.BuffLists.Set(m, combat.BuffList{MovementSpeedModifierSum: -0.25})
		}
	}

	boss := s.Entities.Spawn(world)

	s.Enemies.Set(boss, combat.EnemyTag{Type: "lava_wyrm", IsBoss: true})
	s.Bosses.Set(boss, combat.BossMetadata{BossID: "lava_wyrm", DefenseMultiplier: 15, Featured: true})
	s.Health.Set(boss, combat.Health{HP: heroHP, MaxHP: heroHP})
	s.Position.Set(boss, combat.Position{X: 15, Y: 15})

	contacts := make([]combat.ContactPair, 10)
	for i := range contacts {
		contacts[i] = combat.ContactPair{
			EntityA: w.players[i%tierSPlayers], EntityB: w.mobs[i],
			CategoryA: combat.CollisionCategoryPlayer, CategoryB: combat.CollisionCategoryEnemy,
		}
	}

	s.Contacts.Set(combat.ActiveContacts{Pairs: cardinal.ListOf(contacts...)})
}

// noPhysics answers combat's physics queries with nothing, as the stub of combat's benchmark does.
type noPhysics struct{}

func (noPhysics) OverlapAABB(_, _, _, _ float64) []cardinal.Entity { return nil }
func (noPhysics) WallBlocksLOS(_, _, _, _ float64) bool            { return false }

// tierSLink is the game's other shard, as far as the benchmark goes: every tick it admits the
// ability hits that land in it, and it counts the ticks.
type tierSLink struct {
	world *tierSWorld
	hits  [tierSHits]combat.ExecuteHookSignal
	kit   combat.AbilityKit
	spec  combat.HookSpec
	tick  int

	mu      sync.Mutex
	ran     int
	waiting int
	reached chan struct{}
}

var _ host.Link = (*tierSLink)(nil)

func (l *tierSLink) Recovered(*cardinal.Shard, uint64, cardinal.TickNum) error { return nil }

func (l *tierSLink) Admit(dst []cardinal.Input) []cardinal.Input {
	w := l.world

	// Before the first tick the world is not seeded.
	if len(w.mobs) == 0 {
		return dst
	}

	for k := range l.hits {
		l.hits[k] = combat.ExecuteHookSignal{Context: combat.HookContext{
			Caster:     w.players[k%tierSPlayers],
			Target:     w.mobs[(l.tick+k)%tierSMobs],
			AbilityID:  l.kit.AbilityID,
			Kit:        l.kit,
			HasKit:     true,
			Spec:       l.spec,
			EntityType: combat.EntityTypeEnemy,
			SourceKind: combat.SourceKindProjectile,
		}}

		dst = append(dst, cardinal.Input{Sender: cardinal.HostIdentity, Body: &l.hits[k]})
	}

	l.tick++

	return dst
}

func (l *tierSLink) Committed(*cardinal.TickResult, []cardinal.Reply) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.ran++

	if l.reached != nil && l.ran >= l.waiting {
		close(l.reached)
		l.reached = nil
	}
}

func (l *tierSLink) Durable(cardinal.TickNum)    {}
func (l *tierSLink) Close(context.Context) error { return nil }

// after returns a channel that is closed when the shard has run ticks more ticks.
func (l *tierSLink) after(ticks int) <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()

	reached := make(chan struct{})
	l.waiting, l.reached = l.ran+ticks, reached

	return reached
}

// -------------------------------------------------------------------------------------------------
// The benchmark
// -------------------------------------------------------------------------------------------------

// tierSMeasured is what the host's metrics, and the process, say at one moment.
type tierSMeasured struct {
	phases map[string]series
	whole  series
	frames series
	held   series
	cpu    time.Duration
}

func measureTierS(tb testing.TB, reader *sdkmetric.ManualReader) tierSMeasured {
	tb.Helper()

	got := collect(tb, reader)

	var usage syscall.Rusage

	require.NoError(tb, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))

	// Combat declares no command durable: no reply is held, and nothing is recorded of it.
	var held series
	if _, ok := got[host.MetricRepliesHeld]; ok {
		held = got.histogram(tb, host.MetricRepliesHeld, "")[""]
	}

	return tierSMeasured{
		phases: got.histogram(tb, host.MetricTickPhase, "cardinal.tick.phase"),
		whole:  got.histogram(tb, host.MetricTickDuration, "")[""],
		frames: got.histogram(tb, host.MetricTickFrameSize, "")[""],
		held:   held,
		cpu:    time.Duration(usage.Utime.Nano() + usage.Stime.Nano()),
	}
}

// BenchmarkTierSHost measures what the host costs around a Tier S combat tick: a real host on a
// loopback port with a file journal that syncs every batch, four clients that each mirror the
// shard over the real transport and send one command a tick, and ten ability hits a tick from a
// link. One iteration is one tick. The numbers are the host's own phase metrics over the measured
// ticks, in nanoseconds a tick:
//
//   - admit-ns: taking what the sessions received and asking the link;
//   - tick-ns: the shard's systems and commit, which is what combat's own benchmark measures;
//   - journal-ns: encoding the tick's record and handing it to the journal's writer, and on a
//     snapshot tick encoding the snapshot;
//   - build-ns: building the four sessions' frames;
//   - write-ns: copying each frame to its session's queue and handing out the replies;
//   - host-ns: the whole boundary, which is the sum of the five;
//   - around-ns: host-ns less tick-ns, the cost of being a server;
//   - release-ns: the loop's work when the journal has made ticks durable, a tick: queueing the
//     held replies to durable commands for their sessions and telling the link. It is not in
//     host-ns: it runs when the journal's writer says so, after the tick or between two ticks;
//   - held-ns: how long the replies to durable commands waited for the journal, on average: a
//     tick's commit record goes to storage with the next tick's record, so up to about a tick
//     interval and a sync, and no work of the loop's. Combat declares no command durable, so this
//     world reports none.
//
// These are the tick loop's goroutine alone. The sessions' writers put the frames on their sockets
// and the journal's writer syncs the log on goroutines of their own: cpu-ns is the processor time
// of the whole process a tick, which has those in it, and the four clients too, since they run in
// the benchmark's process. frame-B is the size of a tick's four frames together.
//
// The 20Hz case is a shard at Rampage's tick rate: between two ticks the processor has gone on to
// other things, and every tick starts cold. The 2000Hz case leaves it no time to.
//
//	taskset -c 0-5 go test ./pkg/cardinal/host -run '^$' -bench TierSHost -benchtime 600x
func BenchmarkTierSHost(b *testing.B) {
	for _, rate := range []int{20, 2000} {
		b.Run(fmt.Sprintf("%dHz", rate), func(b *testing.B) { benchTierSHost(b, rate) })
	}
}

// tierSGame returns the modules of the Tier S game, and the link that feeds it its ability hits.
func tierSGame() ([]cardinal.ModuleDef, *tierSLink) {
	world := &tierSWorld{}
	link := &tierSLink{
		world: world,
		kit:   combat.AbilityKit{AbilityID: "firebolt", Crit: combat.CritConfig{Chance: 0.25, Multiplier: 1.5}},
		spec:  combat.HookSpec{Kind: combat.HookApplyDamage, Damage: 25, ModifierAmount: 10, Tag: "firebolt"},
	}

	return []cardinal.ModuleDef{
		combat.Module(combat.Config{Physics: noPhysics{}}),
		combat.ProjectileStub(),
		cardinal.Module("seed", cardinal.Init(SeedTierS{World: world})),
		transport.Module(),
	}, link
}

// BenchmarkTierSLoop is the tick loop alone at Tier S: a host with its file journal and its
// telemetry and no session, ticked back to back on the benchmark's goroutine. One iteration is one
// tick boundary: taking the link's ten ability hits, the tick through the journal's driver, a
// frame build for nobody. Set beside combat's own benchmark of the tick, the difference is what
// the loop adds when the processor is warm, and allocs/op what it allocates, with the journal's
// writer, which runs beside it, counted in.
//
//   - NoExporter is a host whose process exports no metrics.
//   - SDK is a host whose metrics are collected.
func BenchmarkTierSLoop(b *testing.B) {
	for _, c := range []struct {
		name   string
		meters func() metric.MeterProvider
	}{
		{"NoExporter", func() metric.MeterProvider { return noop.NewMeterProvider() }},
		{"SDK", func() metric.MeterProvider {
			return sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			mods, link := tierSGame()

			opts := options(b, b.TempDir(), mods)
			opts.MeterProvider = c.meters()
			opts.Links = []host.Link{link}

			h, err := host.New(opts, mods...)
			require.NoError(b, err)

			b.Cleanup(func() { _ = h.Close() })

			tick := h.Ticker()

			for range 200 {
				tick()
			}

			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				tick()
			}
		})
	}
}

func benchTierSHost(b *testing.B, rate int) {
	b.Helper()

	// The measured ticks follow a second of warm-up: the sessions' baselines, and the pools filling.
	warmUp := rate

	reader := sdkmetric.NewManualReader()
	meters := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	b.Cleanup(func() { _ = meters.Shutdown(context.Background()) })

	mods, link := tierSGame()

	opts := options(b, b.TempDir(), mods)
	opts.TickRate = rate
	opts.MeterProvider = meters
	opts.Links = []host.Link{link}
	opts.Sessions.CommandRate = 1_000_000
	opts.Sessions.CommandBurst = 1_000_000

	r := serve(b, opts, mods)
	catalog := r.host.Catalog()

	streams := make([]*stream, tierSPlayers)

	for i := range streams {
		p := newPlayer(b, i, r.url, catalog)
		// One command for every message the session receives: one a tick.
		p.eachMessage = func(l *stream) { p.hit(l) }

		b.Cleanup(p.closeIdle)

		l, err := p.open(nil)
		require.NoError(b, err)

		streams[i] = l
	}

	for i, l := range streams {
		require.Eventually(b, l.live, time.Minute, time.Millisecond, "player %d has no frames", i)
	}

	<-link.after(warmUp)

	before := measureTierS(b, reader)

	b.ReportAllocs()
	b.ResetTimer()

	<-link.after(b.N)

	b.StopTimer()

	after := measureTierS(b, reader)

	for i, l := range streams {
		require.True(b, l.open(), "player %d lost its session during the measurement", i)
	}

	require.NoError(b, r.stop())

	ticks := float64(after.whole.count - before.whole.count)
	perTick := func(now, then series) float64 { return (now.sum - then.sum) * 1e9 / ticks }

	for _, phase := range []string{"admit", "tick", "journal", "build", "write"} {
		b.ReportMetric(perTick(after.phases[phase], before.phases[phase]), phase+"-ns/op")
	}

	whole := perTick(after.whole, before.whole)

	b.ReportMetric(whole, "host-ns/op")
	b.ReportMetric(whole-perTick(after.phases["tick"], before.phases["tick"]), "around-ns/op")
	b.ReportMetric(perTick(after.phases["release"], before.phases["release"]), "release-ns/op")

	if released := after.held.count - before.held.count; released > 0 {
		b.ReportMetric((after.held.sum-before.held.sum)*1e9/float64(released), "held-ns/op")
	}

	b.ReportMetric(float64(after.cpu-before.cpu)/ticks, "cpu-ns/op")
	b.ReportMetric((after.frames.sum-before.frames.sum)/ticks, "frame-B/op")
	b.ReportMetric(ticks, "ticks")
}
