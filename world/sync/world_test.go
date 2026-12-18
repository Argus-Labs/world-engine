package sync_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// The test shard: tables at every visibility, vars at every visibility, and events of every
// audience. Every value that must stay with one identity, or stay on the server, carries a mark
// saying so, so that a leak can be read off the frame bytes.

const (
	markSecret = "SECRET"
	markOwn    = "OWN:"
	markTo     = "TO:"
	markEnd    = ";"
)

// ownMark is what an Owner row of an entity owned by id carries.
func ownMark(id world.Identity) string { return markOwn + string(id) + markEnd }

// toMark is what an event addressed to id carries.
func toMark(id string) string { return markTo + id + markEnd }

type (
	// Pub is a Public table.
	Pub struct {
		N   int64
		Tag string
	}
	// Pos is a second Public table whose zero value encodes to zero bytes.
	Pos struct {
		X float64
		Y float64
	}
	// Own is an Owner table.
	Own struct {
		Mark string
		N    int64
	}
	// Secret is a Private table.
	Secret struct {
		Mark string
		N    int64
	}

	// Score is a Public var.
	Score struct{ N int64 }
	// Season is a Public var that survives a reset.
	Season struct{ N int64 }
	// Purse is a Private var: nobody receives it.
	Purse struct {
		Mark string
		N    int64
	}
	// Vault is a Private var.
	Vault struct {
		Mark string
		N    int64
	}

	// Shout is an event broadcast to every session.
	Shout struct{ N int64 }
	// Seen is an event about an entity.
	Seen struct {
		Entity world.Entity
		N      int64
	}
	// Whisper is an event to one identity.
	Whisper struct {
		To   string
		Mark string
		N    int64
	}
	// Note is an event to one identity that also names an entity.
	Note struct {
		To     string
		Entity world.Entity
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
	opSetPos
	opSetOwn
	opSetSecret
	opDelPub
	opDelPos
	opDelOwn
	opDelSecret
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
	Entity world.Entity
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
	Ops    []Op
	Reject bool
}

type testGame struct {
	Cmds    world.Command[Do]
	Pub     world.Table[Pub]
	Pos     world.Table[Pos]
	Own     world.Table[Own]
	Secret  world.Table[Secret]
	Score   world.Var[Score]
	Season  world.Var[Season]
	Purse   world.Var[Purse]
	Vault   world.Var[Vault]
	Shout   world.Event[Shout]
	Seen    world.Event[Seen]
	Whisper world.Event[Whisper]
	Note    world.Event[Note]
}

func newTestGame(reg *world.Registry) *testGame {
	return &testGame{
		Cmds:    world.NewCommand[Do](reg, "t.Do"),
		Pub:     world.NewTable[Pub](reg, "t.Pub", world.Public),
		Pos:     world.NewTable[Pos](reg, "t.Pos", world.Public),
		Own:     world.NewTable[Own](reg, "t.Own", world.Owner),
		Secret:  world.NewTable[Secret](reg, "t.Secret", world.Private),
		Score:   world.NewVar[Score](reg, "t.Score", world.Public),
		Season:  world.NewVar[Season](reg, "t.Season", world.Public, world.PerWorld),
		Purse:   world.NewVar[Purse](reg, "t.Purse", world.Private),
		Vault:   world.NewVar[Vault](reg, "t.Vault", world.Private),
		Shout:   world.NewEvent[Shout](reg, "t.Shout"),
		Seen:    world.NewEvent[Seen](reg, "t.Seen"),
		Whisper: world.NewEvent[Whisper](reg, "t.Whisper"),
		Note:    world.NewEvent[Note](reg, "t.Note"),
	}
}

// Init runs at genesis and again after every reset, so a reset leaves a run that is not empty.
func (g *testGame) Init(ctx *world.Context) {
	if g.Pub.Len() == 0 {
		g.seed(ctx)
	}
}

func (g *testGame) seed(ctx *world.Context) {
	for _, owner := range []world.Identity{"", "p:a"} {
		root := ctx.Entities.Spawn(owner)
		g.Pub.Set(root, Pub{N: 1, Tag: "seed"})
		g.Pos.Set(root, Pos{X: 1})
		g.Own.Set(root, Own{Mark: ownMark(owner), N: 1})
		g.Secret.Set(root, Secret{Mark: markSecret, N: 1})

		child := ctx.Entities.SpawnChild(root)
		g.Pub.Set(child, Pub{N: 2, Tag: "seed"})
		g.Own.Set(child, Own{Mark: ownMark(owner), N: 2})
	}
}

func (g *testGame) Update(ctx *world.Context) {
	for c := range g.Cmds.All(ctx) {
		if c.Body.Reject {
			c.Reject("no:" + string(c.Sender))
			continue
		}

		var regs [registers]world.Entity

		for _, op := range c.Body.Ops {
			g.exec(ctx, op, &regs)
		}
	}
}

func (g *testGame) exec(ctx *world.Context, op Op, regs *[registers]world.Entity) {
	e := op.Entity
	if op.Reg > 0 {
		e = regs[(op.Reg-1)%registers]
	}

	out := func(spawned world.Entity) {
		if op.Out > 0 {
			regs[(op.Out-1)%registers] = spawned
		}
	}

	switch op.Kind {
	case opSpawn:
		out(ctx.Entities.Spawn(world.Identity(op.Who)))
	case opSpawnChild:
		out(ctx.Entities.SpawnChild(e))
	case opDestroy:
		ctx.Entities.Destroy(e)
	case opSetPub:
		g.Pub.Set(e, Pub{N: op.N, Tag: "pub"})
	case opSetPos:
		g.Pos.Set(e, Pos{X: float64(op.N), Y: float64(op.N) / 2})
	case opSetOwn:
		g.Own.Set(e, Own{Mark: ownMark(ctx.Entities.Owner(e)), N: op.N})
	case opSetSecret:
		g.Secret.Set(e, Secret{Mark: markSecret, N: op.N})
	case opDelPub:
		g.Pub.Delete(e)
	case opDelPos:
		g.Pos.Delete(e)
	case opDelOwn:
		g.Own.Delete(e)
	case opDelSecret:
		g.Secret.Delete(e)
	case opScore:
		g.Score.Set(Score{N: op.N})
	case opSeason:
		g.Season.Set(Season{N: op.N})
	case opPurse:
		g.Purse.Set(Purse{Mark: markSecret, N: op.N})
	case opVault:
		g.Vault.Set(Vault{Mark: markSecret, N: op.N})
	case opShout:
		g.Shout.Broadcast(ctx, Shout{N: op.N})
	case opSeen:
		g.Seen.About(ctx, e, Seen{Entity: e, N: op.N})
	case opWhisper:
		g.Whisper.To(ctx, world.Identity(op.Who), Whisper{To: op.Who, Mark: toMark(op.Who), N: op.N})
	case opNote:
		g.Note.To(ctx, world.Identity(op.Who), Note{To: op.Who, Entity: e, Mark: toMark(op.Who), N: op.N})
	case opReset:
		ctx.Reset()
	}
}

// testWorld is a test shard with its catalog and a builder.
type testWorld struct {
	t       testing.TB
	shard   *world.World
	game    *testGame
	catalog *wire.Catalog
	builder *sync.Builder
	// seq is the next command sequence number of each identity.
	seq map[world.Identity]uint64
}

func newWorld(tb testing.TB, opts ...sync.Option) *testWorld {
	tb.Helper()

	var game *testGame

	shard, err := world.New(func(reg *world.Registry) world.Game {
		game = newTestGame(reg)
		return game
	})
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = shard.Close() })

	catalog, err := wire.ReflectCatalog(shard.Schema())
	require.NoError(tb, err)
	require.NoError(tb, shard.BindCodecs(catalog.Codecs()))

	require.NoError(tb, shard.Do(func(ctx *world.Context) {
		game.seed(ctx)
	}))

	builder, err := sync.NewBuilder(shard, catalog, opts...)
	require.NoError(tb, err)

	return &testWorld{
		t:       tb,
		shard:   shard,
		game:    game,
		catalog: catalog,
		builder: builder,
		seq:     make(map[world.Identity]uint64),
	}
}

// typeID returns the type ID of the registered type T.
func typeID[T any](w *testWorld) uint32 {
	codec, err := wire.CodecFor[T](w.catalog)
	require.NoError(w.t, err)

	entry, ok := w.catalog.ByType(codec.Row().Type())
	require.True(w.t, ok)

	return entry.ID
}

// do builds a command input from sender that runs ops.
func (w *testWorld) do(sender world.Identity, ops ...Op) world.InputItem {
	w.seq[sender]++

	return world.InputItem{Sender: sender, Seq: w.seq[sender], Body: Do{Ops: ops}}
}

// tick runs one tick with the inputs and returns its result.
func (w *testWorld) tick(inputs ...world.InputItem) world.TickResult {
	w.t.Helper()

	result, err := w.shard.Tick(inputs...)
	require.NoError(w.t, err)

	return result
}

// step runs one tick and builds its frames.
func (w *testWorld) step(inputs ...world.InputItem) []sync.Frame {
	w.t.Helper()

	frames, err := w.builder.Build(w.tick(inputs...))
	require.NoError(w.t, err)

	return frames
}
