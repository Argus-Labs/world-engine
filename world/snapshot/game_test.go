package snapshot_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

type pos struct {
	X, Y int32
}

type bag struct {
	Items  []string
	Counts map[string]int32
	Owner  world.Entity
}

type score struct {
	N     int64
	Names []string
}

type alarm struct {
	Note string
}

type report struct {
	Total int64
}

type hit struct {
	Damage int32
}

type move struct {
	DX, DY int32
}

type extra struct {
	V int32
}

// blob is a custom snapshotter.
type blob struct {
	version uint32
	data    []byte
}

func (b *blob) SaveSnapshot() (uint32, []byte, error) {
	return b.version, append([]byte(nil), b.data...), nil
}

func (b *blob) LoadSnapshot(version uint32, data []byte) error {
	b.version, b.data = version, append([]byte(nil), data...)
	return nil
}

// game exercises every kind of durable state: public and private tables, with slices and maps,
// parents and owners, vars, timers, durable outbox messages and a custom section.
type game struct {
	pos     world.Table[pos]
	bags    world.Table[bag]
	score   world.Var[score]
	alarms  world.Timers[alarm]
	reports world.Outbox[report]
	hits    world.Event[hit]
	moves   world.Command[move]
	extra   world.Table[extra]
	custom  *blob

	restored int
}

// gameFactory builds the test game. With withExtra it registers one more table, as a later build
// of the game would.
func gameFactory(withExtra bool) world.Factory {
	return world.MakeFactory(func(reg *world.Registry) *game {
		g := &game{
			pos:     world.NewTable[pos](reg, "test.Pos", world.Public),
			bags:    world.NewTable[bag](reg, "test.Bag"),
			score:   world.NewVar[score](reg, "test.Score", world.Public),
			alarms:  world.NewTimers[alarm](reg, "test.Alarm"),
			reports: world.NewOutbox[report](reg, "test.Report"),
			hits:    world.NewEvent[hit](reg, "test.Hit"),
			moves:   world.NewCommand[move](reg, "test.Move"),
			custom:  &blob{},
		}
		if withExtra {
			g.extra = world.NewTable[extra](reg, "test.Extra")
		}

		world.RegisterSnapshotter(reg, "test.Blob", g.custom)
		reg.OnRestore(func(*world.RestoreContext) { g.restored++ })

		return g
	})
}

func (g *game) Init(ctx *world.Context) {
	root := ctx.Entities.Spawn("p:alice")
	g.pos.Set(root, pos{X: 1, Y: 2})
	child := ctx.Entities.SpawnChild(root)
	g.bags.Set(child, bag{Items: []string{"sword"}, Counts: map[string]int32{"gold": 3}, Owner: root})
}

func (g *game) Update(ctx *world.Context) {
	for cmd := range g.moves.All(ctx) {
		e, p, ok := g.pos.FirstOwnedBy(cmd.Sender)
		if !ok {
			cmd.Reject("no body")
			continue
		}

		g.pos.Set(e, pos{X: p.X + cmd.Body.DX, Y: p.Y + cmd.Body.DY})
		g.hits.Broadcast(ctx, hit{Damage: cmd.Body.DX})
	}

	g.score.Update(func(s *score) {
		s.N++
		s.Names = append(s.Names, fmt.Sprint(ctx.Tick))
	})

	if ctx.Tick%3 == 0 {
		e := ctx.Entities.Spawn(world.PlayerIdentity(fmt.Sprint("p", ctx.Tick%2)))
		g.pos.Set(e, pos{X: int32(ctx.Tick)})
		g.bags.Set(e, bag{Counts: map[string]int32{"t": int32(ctx.Tick), "a": 1}})
		g.alarms.After(ctx, 2, alarm{Note: fmt.Sprint("spawned ", e)})
	}

	if ctx.Tick%5 == 0 {
		for e := range g.bags.All() {
			if g.pos.Has(e) && ctx.Entities.Parent(e).IsZero() {
				ctx.Entities.Destroy(e)
				break
			}
		}
	}

	for a := range g.alarms.Fire(ctx) {
		if err := g.reports.PostDurable(ctx, "proj.other", report{Total: int64(len(a.Note))}); err != nil {
			panic(err)
		}
	}

	g.custom.version = 2
	g.custom.data = append(g.custom.data, byte(ctx.Tick))
}

// newWorld builds a world of factory with the reflective catalog of its schema bound, as a test
// host would.
func newWorld(t testing.TB, factory world.Factory) (*world.World, *wire.Catalog) {
	t.Helper()

	w, err := world.New(factory)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = w.Close() })

	cat, err := wire.ReflectCatalog(w.Schema(), customNames(w)...)
	if err != nil {
		t.Fatal(err)
	}

	if err := w.BindCodecs(cat.Codecs()); err != nil {
		t.Fatal(err)
	}

	return w, cat
}

// newWorldLocked builds a world of factory bound to lock, as a server with an embedded world.lock
// would.
func newWorldLocked(t testing.TB, factory world.Factory, lock *wire.Lock) (*world.World, *wire.Catalog) {
	t.Helper()

	w, err := world.New(factory)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = w.Close() })

	cat, err := wire.Bind(w.Schema(), lock, wire.WithReflection(), wire.WithSnapshotters(customNames(w)...))
	if err != nil {
		t.Fatal(err)
	}

	if err := w.BindCodecs(cat.Codecs()); err != nil {
		t.Fatal(err)
	}

	return w, cat
}

func customNames(w *world.World) []string {
	view := w.View()
	names := make([]string, view.Customs())

	for i := range names {
		names[i] = view.Custom(i).Name()
	}

	return names
}

// schemaOf returns the wire schema of factory's game.
func schemaOf(t testing.TB, factory world.Factory) wire.Schema {
	t.Helper()

	w, err := world.New(factory)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = w.Close() }()

	schema, err := wire.Reflect(w.Schema(), customNames(w)...)
	if err != nil {
		t.Fatal(err)
	}

	return schema
}

// run ticks w n times, with a move from alice every other tick, and fails on any error.
func run(t testing.TB, w *world.World, n int) {
	t.Helper()

	for range n {
		var in []world.InputItem
		if w.TickNum()%2 == 0 {
			in = append(in, world.InputItem{Sender: "p:alice", Seq: uint64(w.TickNum()), Body: move{DX: 1, DY: -1}})
		}

		if _, err := w.Tick(in...); err != nil {
			t.Fatal(err)
		}
	}
}

func mustNot(t testing.TB, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func mustIs(t testing.TB, err, target error) {
	t.Helper()

	if !errors.Is(err, target) {
		t.Fatalf("err = %v, want %v", err, target)
	}
}
