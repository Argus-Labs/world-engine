package replica_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// The test shard: one table at every visibility, with and without SyncEvery, a singleton at every
// visibility, and an event of every routing. Every value that must stay with one identity, or
// stay on the server, carries a mark saying so, so that a leak can be read off the frame bytes.

const (
	slowEvery    = 4
	ownSlowEvery = 3

	markSecret = "SECRET"
	markOwn    = "OWN:"
	markTo     = "TO:"
	markEnd    = ";"
)

// ownMark is what an Owner row of an entity owned by id carries.
func ownMark(id cardinal.Identity) string { return markOwn + string(id) + markEnd }

// toMark is what an event addressed to id carries.
func toMark(id string) string { return markTo + id + markEnd }

type (
	// Pub is a Public table sent every tick.
	Pub struct {
		N   int64
		Tag string
	}
	// Slow is a Public table declared SyncEvery(slowEvery).
	Slow struct {
		X float64
		Y float64
	}
	// Own is an Owner table sent every tick.
	Own struct {
		Mark string
		N    int64
	}
	// OwnSlow is an Owner table declared SyncEvery(ownSlowEvery).
	OwnSlow struct {
		Mark string
		N    int64
	}
	// Secret is a Private table.
	Secret struct {
		Mark string
		N    int64
	}

	// Score is a Public singleton.
	Score struct{ N int64 }
	// Season is a Public singleton that survives a reset.
	Season struct{ N int64 }
	// Purse is an Owner singleton: it has no owner, so nobody receives it.
	Purse struct {
		Mark string
		N    int64
	}
	// Vault is a Private singleton.
	Vault struct {
		Mark string
		N    int64
	}

	// Shout is an event for every session.
	Shout struct{ N int64 }
	// Seen is an event about an entity.
	Seen struct {
		Entity cardinal.Entity
		N      int64
	}
	// Whisper is an event to one identity.
	Whisper struct {
		To   string
		Mark string
		N    int64
	}
	// Note is an event to one identity that also names an entity: To decides.
	Note struct {
		To     string
		Entity cardinal.Entity
		Mark   string
		N      int64
	}
)

// Op kinds. An op names its entity directly, or, when Reg is above zero, as the entity an
// earlier op of the same command spawned into that register.
const (
	opSpawn uint8 = iota + 1
	opSpawnChild
	opDestroy
	opSetPub
	opSetSlow
	opSetOwn
	opSetOwnSlow
	opSetSecret
	opDelPub
	opDelSlow
	opDelOwn
	opDelOwnSlow
	opDelSecret
	opUrgentSlow
	opUrgentOwnSlow
	opScore
	opSeason
	opPurse
	opVault
	opShout
	opSeen
	opWhisper
	opNote
	opReset
	opKinds
)

const registers = 4

// Op is one step of a Do command.
type Op struct {
	Kind uint8
	// Entity is the op's entity when Reg is zero.
	Entity cardinal.Entity
	// Reg, above zero, takes the entity from register Reg-1.
	Reg uint8
	// Out, above zero, is the register a spawn puts its entity in.
	Out uint8
	// Who is a spawn's owner, or the identity an event is addressed to.
	Who string
	N   int64
}

// Do is the test shard's one command: a script of ops, which the command then accepts or rejects.
type Do struct {
	Ops    cardinal.List[Op]
	Reject bool
}

type runner struct {
	Cmds    cardinal.Cmds[Do]
	World   cardinal.Entities
	Pub     cardinal.Write[Pub]
	Slow    cardinal.Write[Slow]
	Own     cardinal.Write[Own]
	OwnSlow cardinal.Write[OwnSlow]
	Secret  cardinal.Write[Secret]
	Score   cardinal.WriteSingleton[Score]
	Season  cardinal.WriteSingleton[Season]
	Purse   cardinal.WriteSingleton[Purse]
	Vault   cardinal.WriteSingleton[Vault]
	Shout   cardinal.Emit[Shout]
	Seen    cardinal.Emit[Seen]
	Whisper cardinal.Emit[Whisper]
	Note    cardinal.Emit[Note]
	Reset   cardinal.Reset
}

func (s runner) Run(cardinal.Tick) {
	s.Cmds.Each(func(c cardinal.Cmd[Do]) error {
		var regs [registers]cardinal.Entity

		for _, op := range c.Body.Ops.All() {
			s.exec(op, &regs)
		}

		if c.Body.Reject {
			return cardinal.Reject("no:" + string(c.Sender))
		}

		return nil
	})
}

func (s runner) exec(op Op, regs *[registers]cardinal.Entity) {
	e := op.Entity
	if op.Reg > 0 {
		e = regs[(op.Reg-1)%registers]
	}

	out := func(spawned cardinal.Entity) {
		if op.Out > 0 {
			regs[(op.Out-1)%registers] = spawned
		}
	}

	switch op.Kind {
	case opSpawn:
		out(s.World.Spawn(cardinal.Identity(op.Who)))
	case opSpawnChild:
		out(s.World.SpawnChild(e))
	case opDestroy:
		s.World.Destroy(e)
	case opSetPub:
		s.Pub.Set(e, Pub{N: op.N, Tag: "pub"})
	case opSetSlow:
		s.Slow.Set(e, Slow{X: float64(op.N), Y: float64(op.N) / 2})
	case opSetOwn:
		s.Own.Set(e, Own{Mark: ownMark(s.World.Owner(e)), N: op.N})
	case opSetOwnSlow:
		s.OwnSlow.Set(e, OwnSlow{Mark: ownMark(s.World.Owner(e)), N: op.N})
	case opSetSecret:
		s.Secret.Set(e, Secret{Mark: markSecret, N: op.N})
	case opDelPub:
		s.Pub.Delete(e)
	case opDelSlow:
		s.Slow.Delete(e)
	case opDelOwn:
		s.Own.Delete(e)
	case opDelOwnSlow:
		s.OwnSlow.Delete(e)
	case opDelSecret:
		s.Secret.Delete(e)
	case opUrgentSlow:
		s.Slow.Urgent(e)
	case opUrgentOwnSlow:
		s.OwnSlow.Urgent(e)
	case opScore:
		s.Score.Set(Score{N: op.N})
	case opSeason:
		s.Season.Set(Season{N: op.N})
	case opPurse:
		s.Purse.Set(Purse{Mark: markSecret, N: op.N})
	case opVault:
		s.Vault.Set(Vault{Mark: markSecret, N: op.N})
	case opShout:
		s.Shout.Send(Shout{N: op.N})
	case opSeen:
		s.Seen.Send(Seen{Entity: e, N: op.N})
	case opWhisper:
		s.Whisper.Send(Whisper{To: op.Who, Mark: toMark(op.Who), N: op.N})
	case opNote:
		s.Note.Send(Note{To: op.Who, Entity: e, Mark: toMark(op.Who), N: op.N})
	case opReset:
		s.Reset.Request()
	}
}

// seed is the Init system: it runs at genesis and again after every reset, so a reset leaves a
// run that is not empty.
type seed struct {
	World   cardinal.Entities
	Pub     cardinal.Write[Pub]
	Slow    cardinal.Write[Slow]
	Own     cardinal.Write[Own]
	OwnSlow cardinal.Write[OwnSlow]
	Secret  cardinal.Write[Secret]
}

func (s seed) Run(cardinal.Tick) {
	for _, owner := range []cardinal.Identity{"", "p:a"} {
		root := s.World.Spawn(owner)
		s.Pub.Set(root, Pub{N: 1, Tag: "seed"})
		s.Slow.Set(root, Slow{X: 1})
		s.Own.Set(root, Own{Mark: ownMark(owner), N: 1})
		s.OwnSlow.Set(root, OwnSlow{Mark: ownMark(owner), N: 1})
		s.Secret.Set(root, Secret{Mark: markSecret, N: 1})

		child := s.World.SpawnChild(root)
		s.Pub.Set(child, Pub{N: 2, Tag: "seed"})
		s.Own.Set(child, Own{Mark: ownMark(owner), N: 2})
	}
}

func testModule() cardinal.ModuleDef {
	return cardinal.Module("t",
		cardinal.Component[Pub](cardinal.Public),
		cardinal.Component[Slow](cardinal.Public, cardinal.SyncEvery(slowEvery)),
		cardinal.Component[Own](cardinal.Owner),
		cardinal.Component[OwnSlow](cardinal.Owner, cardinal.SyncEvery(ownSlowEvery)),
		cardinal.Component[Secret](cardinal.Private),
		cardinal.Singleton[Score](cardinal.Public),
		cardinal.Singleton[Season](cardinal.Public, cardinal.PerShard),
		cardinal.Singleton[Purse](cardinal.Owner),
		cardinal.Singleton[Vault](cardinal.Private),
		cardinal.Event[Shout](),
		cardinal.Event[Seen](cardinal.About(func(e Seen) cardinal.Entity { return e.Entity })),
		cardinal.Event[Whisper](cardinal.To(func(e Whisper) cardinal.Identity { return cardinal.Identity(e.To) })),
		cardinal.Event[Note](
			cardinal.To(func(e Note) cardinal.Identity { return cardinal.Identity(e.To) }),
			cardinal.About(func(e Note) cardinal.Entity { return e.Entity }),
		),
		cardinal.Command[Do](),
		cardinal.Init[seed](),
		cardinal.System[runner](),
	)
}

// world is a test shard with its catalog and a builder.
type world struct {
	t       testing.TB
	shard   *cardinal.Shard
	catalog *wire.Catalog
	builder *replica.Builder
	// seq is the next command sequence number of each identity.
	seq map[cardinal.Identity]uint64
}

func newWorld(t testing.TB, opts ...replica.Option) *world {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, testModule())
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	catalog, err := wire.Bind(shard.Schema(), wire.NewLock(schema))
	require.NoError(t, err)

	builder, err := replica.NewBuilder(shard, catalog, opts...)
	require.NoError(t, err)

	return &world{t: t, shard: shard, catalog: catalog, builder: builder, seq: make(map[cardinal.Identity]uint64)}
}

// typeID returns the type ID of the registered type T.
func typeID[T any](w *world) uint32 {
	codec, err := wire.CodecFor[T](w.catalog)
	require.NoError(w.t, err)

	entry, ok := w.catalog.ByType(codec.Row().Type())
	require.True(w.t, ok)

	return entry.ID
}

// do builds a command input from sender that runs ops.
func (w *world) do(sender cardinal.Identity, ops ...Op) cardinal.Input {
	w.seq[sender]++

	return cardinal.Input{Sender: sender, Seq: w.seq[sender], Body: Do{Ops: cardinal.ListOf(ops...)}}
}

// tick runs one tick with the inputs and returns its result.
func (w *world) tick(inputs ...cardinal.Input) cardinal.TickResult {
	w.t.Helper()

	result, err := w.shard.Tick(cardinal.TickInput{Inputs: inputs})
	require.NoError(w.t, err)

	return result
}

// step runs one tick and builds its frames.
func (w *world) step(inputs ...cardinal.Input) []replica.Frame {
	w.t.Helper()

	frames, err := w.builder.Build(w.tick(inputs...))
	require.NoError(w.t, err)

	return frames
}
