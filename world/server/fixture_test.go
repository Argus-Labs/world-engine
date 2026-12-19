package server_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

// -------------------------------------------------------------------------------------------------
// Self-contained v3 test game fixture
// -------------------------------------------------------------------------------------------------

// heroHP is more damage than any test deals: a hero that died would stop taking hits.
const heroHP = 1 << 40

type Health struct {
	HP    int64
	MaxHP int64
}

type PlayerTag struct {
	Nickname string
}

type Position struct {
	X float64
	Y float64
}

type Velocity struct {
	VX float64
	VY float64
}

type DebugFlags struct {
	Enabled bool
}

type AttackPlayerCommand struct {
	TargetNickname string
	Damage         int64
}

type Pulse struct {
	Value int
}

type Boom struct{}

type Poison struct{}

type Ping struct {
	Tag string
}

type Letter struct {
	N uint64
}

type MailLog struct {
	Posted   uint64
	Full     uint64
	TooLarge uint64
}

type counterSnap struct {
	value uint64
}

func (c *counterSnap) SaveSnapshot() (uint32, []byte, error) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], c.value)

	return 1, b[:], nil
}

func (c *counterSnap) LoadSnapshot(version uint32, data []byte) error {
	if version == 0 && len(data) == 0 {
		c.value = 0

		return nil
	}

	if len(data) < 8 {
		return fmt.Errorf("counter snapshot truncated: %d bytes", len(data))
	}

	c.value = binary.LittleEndian.Uint64(data)

	return nil
}

// gameConfig configures a test world.Factory.
type gameConfig struct {
	players        int
	mobs           int
	sessionSignals bool
	trouble        bool
	mailer         bool
	perWorld       bool
	timers         bool
	snapshotter    bool
	slowTick       time.Duration
	onTick         func(*world.Context)
	onRestore      func(*world.RestoreContext)
	onClose        func()
	ran            *atomic.Int32
}

type arenaGame struct {
	cfg gameConfig

	tags     world.Table[PlayerTag]
	health   world.Table[Health]
	position world.Table[Position]
	velocity world.Table[Velocity]
	flags    world.Var[DebugFlags]

	attacks world.Command[AttackPlayerCommand]
	pulses  world.Input[Pulse]

	hasSignals bool
	signals    session.Signals

	hasTrouble bool
	booms      world.Command[Boom]
	poisons    world.Input[Poison]

	hasMailer bool
	outbox    world.Outbox[Letter]
	mailLog   world.Var[MailLog]

	hasTimers bool
	pings     world.Timers[Ping]

	counter *counterSnap
}

var (
	_ world.Game        = (*arenaGame)(nil)
	_ world.Initializer = (*arenaGame)(nil)
	_ world.Closer      = (*arenaGame)(nil)
)

func newGameFactory(cfg gameConfig) world.Factory {
	return func(reg *world.Registry) world.Game {
		g := &arenaGame{
			cfg:      cfg,
			tags:     world.NewTable[PlayerTag](reg, "combat.PlayerTag", world.Public),
			health:   world.NewTable[Health](reg, "combat.Health", world.Public),
			position: world.NewTable[Position](reg, "combat.Position", world.Public),
			velocity: world.NewTable[Velocity](reg, "combat.Velocity", world.Public),
			flags:    world.NewVar[DebugFlags](reg, "combat.DebugFlags", world.Public),
			attacks:  world.NewCommand[AttackPlayerCommand](reg, "combat.AttackPlayerCommand"),
			pulses:   world.NewInput[Pulse](reg, "combat.Pulse"),
		}

		if cfg.sessionSignals {
			g.hasSignals = true
			g.signals = session.NewSignals(reg)
		}

		if cfg.trouble {
			g.hasTrouble = true
			g.booms = world.NewCommand[Boom](reg, "trouble.Boom")
			g.poisons = world.NewInput[Poison](reg, "trouble.Poison")
		}

		if cfg.mailer || cfg.perWorld {
			g.mailLog = world.NewVar[MailLog](reg, "mailer.MailLog", world.PerWorld)
		}

		if cfg.mailer {
			g.hasMailer = true
			g.outbox = world.NewOutbox[Letter](reg, "mailer.Letter")
		}

		if cfg.timers {
			g.hasTimers = true
			g.pings = world.NewTimers[Ping](reg, "combat.Ping")
		}

		if cfg.snapshotter {
			g.counter = &counterSnap{}
			world.RegisterSnapshotter(reg, "combat.Counter", g.counter)
		}

		if cfg.onRestore != nil {
			reg.OnRestore(cfg.onRestore)
		}

		return g
	}
}

func (g *arenaGame) Init(ctx *world.Context) {
	g.flags.Set(DebugFlags{Enabled: true})

	for i := range g.cfg.players {
		e := ctx.Entities.Spawn(playerIdentity(i))
		g.tags.Set(e, PlayerTag{Nickname: heroName(i)})
		g.health.Set(e, Health{HP: heroHP, MaxHP: heroHP})
		g.position.Set(e, Position{X: float64(i)})
		g.velocity.Set(e, Velocity{})
	}

	for i := range g.cfg.mobs {
		e := ctx.Entities.Spawn(world.HostIdentity)
		g.position.Set(e, Position{X: float64(i)})
	}

	if g.hasTimers {
		g.pings.After(ctx, 1000, Ping{Tag: "heartbeat"})
	}
}

func (g *arenaGame) Update(ctx *world.Context) {
	if g.cfg.ran != nil {
		g.cfg.ran.Add(1)
	}

	if g.cfg.slowTick > 0 {
		time.Sleep(g.cfg.slowTick)
	}

	if g.cfg.onTick != nil {
		g.cfg.onTick(ctx)
	}

	if g.counter != nil {
		g.counter.value++
	}

	if g.hasSignals {
		for range g.signals.Connected.All(ctx) {
		}

		for range g.signals.Disconnected.All(ctx) {
		}
	}

	ctx.Phase("combat", func() {
		ctx.Phase("attacks", func() {
			for cmd := range g.attacks.All(ctx) {
				var target world.Entity

				for e, tag := range g.tags.All() {
					if tag.Nickname == cmd.Body.TargetNickname {
						target = e

						break
					}
				}

				if target.IsZero() {
					cmd.Reject("target not found")

					continue
				}

				if h, ok := g.health.Get(target); ok {
					h.HP -= cmd.Body.Damage
					g.health.Set(target, h)
				}
			}
		})

		if g.hasTrouble {
			ctx.Phase("trouble", func() {
				for range g.poisons.All(ctx) {
					panic("poisoned")
				}

				for range g.booms.All(ctx) {
					panic("boom")
				}
			})
		}
	})

	ctx.Phase("movement", func() {
		for range g.pulses.All(ctx) {
		}

		if g.hasTimers {
			for range g.pings.Fire(ctx) {
			}
		}

		if g.hasMailer {
			log := g.mailLog.Get()
			err := g.outbox.PostDurable(ctx, world.ShardAddress("test", "far"), Letter{N: log.Posted + 1})

			switch {
			case err == nil:
				log.Posted++
			case errors.Is(err, world.ErrOutboxFull):
				log.Full++
			case errors.Is(err, world.ErrMessageTooLarge):
				log.TooLarge++
			}

			g.mailLog.Set(log)
		}
	})
}

func (g *arenaGame) Close() error {
	if g.cfg.onClose != nil {
		g.cfg.onClose()
	}

	return nil
}

// -------------------------------------------------------------------------------------------------
// Hand-written generated codecs for strict wire.BindText (no reflection fallback)
// -------------------------------------------------------------------------------------------------

func codecFor(lock *wire.Lock, name string) (wire.Generated, bool) {
	fp, ok := lock.Fingerprint(name)
	if !ok {
		return wire.Generated{}, false
	}

	build, ok := codecBuilders[name]
	if !ok {
		return wire.Generated{}, false
	}

	return build(fp), true
}

var codecBuilders = map[string]func(uint64) wire.Generated{
	"combat.Health": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *Health) []byte {
				b = wire.AppendSint(b, 1, v.HP)

				return wire.AppendSint(b, 2, v.MaxHP)
			},
			func(r *wire.Reader, v *Health) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.HP = wire.ReadSint[int64](r)
					case 2:
						v.MaxHP = wire.ReadSint[int64](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *Health) bool { return *a == *b },
		)
	},
	"combat.PlayerTag": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *PlayerTag) []byte { return wire.AppendString(b, 1, v.Nickname) },
			func(r *wire.Reader, v *PlayerTag) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.Nickname = wire.ReadString[string](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *PlayerTag) bool { return *a == *b },
		)
	},
	"combat.Position": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *Position) []byte {
				b = wire.AppendFloat64(b, 1, v.X)

				return wire.AppendFloat64(b, 2, v.Y)
			},
			func(r *wire.Reader, v *Position) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.X = wire.ReadFloat64[float64](r)
					case 2:
						v.Y = wire.ReadFloat64[float64](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *Position) bool { return *a == *b },
		)
	},
	"combat.Velocity": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *Velocity) []byte {
				b = wire.AppendFloat64(b, 1, v.VX)

				return wire.AppendFloat64(b, 2, v.VY)
			},
			func(r *wire.Reader, v *Velocity) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.VX = wire.ReadFloat64[float64](r)
					case 2:
						v.VY = wire.ReadFloat64[float64](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *Velocity) bool { return *a == *b },
		)
	},
	"combat.DebugFlags": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *DebugFlags) []byte { return wire.AppendBool(b, 1, v.Enabled) },
			func(r *wire.Reader, v *DebugFlags) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.Enabled = wire.ReadBool[bool](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *DebugFlags) bool { return *a == *b },
		)
	},
	"combat.AttackPlayerCommand": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *AttackPlayerCommand) []byte {
				b = wire.AppendString(b, 1, v.TargetNickname)

				return wire.AppendSint(b, 2, v.Damage)
			},
			func(r *wire.Reader, v *AttackPlayerCommand) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.TargetNickname = wire.ReadString[string](r)
					case 2:
						v.Damage = wire.ReadSint[int64](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *AttackPlayerCommand) bool { return *a == *b },
		)
	},
	"combat.Pulse": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *Pulse) []byte { return wire.AppendSint(b, 1, v.Value) },
			func(r *wire.Reader, v *Pulse) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.Value = wire.ReadSint[int](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *Pulse) bool { return *a == *b },
		)
	},
	"trouble.Boom": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, _ *Boom) []byte { return b },
			func(r *wire.Reader, _ *Boom) {
				for r.Next() {
					r.Skip()
				}
			},
			func(_, _ *Boom) bool { return true },
		)
	},
	"trouble.Poison": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, _ *Poison) []byte { return b },
			func(r *wire.Reader, _ *Poison) {
				for r.Next() {
					r.Skip()
				}
			},
			func(_, _ *Poison) bool { return true },
		)
	},
	"combat.Ping": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *Ping) []byte { return wire.AppendString(b, 1, v.Tag) },
			func(r *wire.Reader, v *Ping) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.Tag = wire.ReadString[string](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *Ping) bool { return *a == *b },
		)
	},
	"mailer.Letter": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *Letter) []byte { return wire.AppendUint(b, 1, v.N) },
			func(r *wire.Reader, v *Letter) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.N = wire.ReadUint[uint64](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *Letter) bool { return *a == *b },
		)
	},
	"mailer.MailLog": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *MailLog) []byte {
				b = wire.AppendUint(b, 1, v.Posted)
				b = wire.AppendUint(b, 2, v.Full)

				return wire.AppendUint(b, 3, v.TooLarge)
			},
			func(r *wire.Reader, v *MailLog) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.Posted = wire.ReadUint[uint64](r)
					case 2:
						v.Full = wire.ReadUint[uint64](r)
					case 3:
						v.TooLarge = wire.ReadUint[uint64](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *MailLog) bool { return *a == *b },
		)
	},
	"session.Connected": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *session.Connected) []byte { return wire.AppendString(b, 1, v.Identity) },
			func(r *wire.Reader, v *session.Connected) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.Identity = wire.ReadString[world.Identity](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *session.Connected) bool { return *a == *b },
		)
	},
	"session.Disconnected": func(fp uint64) wire.Generated {
		return wire.GeneratedCodec(fp,
			func(b []byte, v *session.Disconnected) []byte { return wire.AppendString(b, 1, v.Identity) },
			func(r *wire.Reader, v *session.Disconnected) {
				for r.Next() {
					switch r.Num() {
					case 1:
						v.Identity = wire.ReadString[world.Identity](r)
					default:
						r.Skip()
					}
				}
			},
			func(a, b *session.Disconnected) bool { return *a == *b },
		)
	},
}

// wireForFactory builds a world.lock and generated codecs for factory so tests exercise the strict
// wire.BindText path without reflection fallback.
func wireForFactoryErr(factory world.Factory) (string, []wire.Generated, error) {
	sim, err := world.New(factory)
	if err != nil {
		return "", nil, fmt.Errorf("build test game: %w", err)
	}
	defer func() { _ = sim.Close() }()

	view := sim.View()

	var snapshotters []string
	for i := range view.Customs() {
		snapshotters = append(snapshotters, view.Custom(i).Name())
	}

	schema, err := wire.Reflect(sim.Schema(), snapshotters...)
	if err != nil {
		return "", nil, fmt.Errorf("reflect test game: %w", err)
	}

	lock := wire.NewLock(schema)
	codecs := make([]wire.Generated, 0, len(lock.Types))

	for i := range lock.Types {
		name := lock.Types[i].Name
		if lock.Types[i].Kind == wire.KindSnapshotter {
			continue
		}

		c, ok := codecFor(lock, name)
		if !ok {
			return "", nil, fmt.Errorf("no test generated codec for %q", name)
		}

		codecs = append(codecs, c)
	}

	return string(lock.Format()), codecs, nil
}

func wireForFactory(tb testing.TB, factory world.Factory) (string, []wire.Generated) {
	tb.Helper()

	lock, codecs, err := wireForFactoryErr(factory)
	require.NoError(tb, err)

	return lock, codecs
}

func playerName(i int) string             { return fmt.Sprintf("player-%d", i) }
func heroName(i int) string               { return fmt.Sprintf("Hero%d", i) }
func playerIdentity(i int) world.Identity { return world.PlayerIdentity(playerName(i)) }

// game builds the default test game factory with n seeded players and optional config tweaks.
func game(players int, edits ...func(*gameConfig)) world.Factory {
	cfg := gameConfig{players: players}
	for _, edit := range edits {
		edit(&cfg)
	}

	return newGameFactory(cfg)
}

func withSignals(c *gameConfig)     { c.sessionSignals = true }
func withTrouble(c *gameConfig)     { c.trouble = true }
func withMailer(c *gameConfig)      { c.mailer = true }
func withPerWorld(c *gameConfig)    { c.perWorld = true }
func withTimers(c *gameConfig)      { c.timers = true }
func withSnapshotter(c *gameConfig) { c.snapshotter = true }
func withSlowTick(d time.Duration) func(*gameConfig) {
	return func(c *gameConfig) { c.slowTick = d }
}
