// Package worldtest is an in-process test harness for one World game.
//
// New builds the game's world from its factory with a manual clock, and binds reflective wire
// codecs so that the world's state can be snapshotted exactly as a server would: tests need no
// world.lock and no generated code. Drive it with Tick (or TickN), act on the state directly with
// Do, and send player commands with Send, which queues a command for the next tick and hands back
// its reply once that tick has run. Events, Posted, Sent and Outbox read what the last tick
// produced.
//
// Snapshot, SnapshotHash and Restore exercise the restart path: Restore encodes the state, builds
// a fresh world from the same factory, loads the snapshot and carries on with it, so that every
// Registry.OnRestore hook and the game's OnRestore run as they would after a crash. FuzzRestore
// checks that restoring at any tick and continuing gives the same states, tick for tick, as never
// restoring.
//
// A world's handles (Table, Var, ...) belong to the game its factory built. After Restore the
// harness runs a new game: fetch it again with Game.
package worldtest

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/wire"
)

// Option configures New.
type Option func(*config)

type config struct {
	opts       world.Options
	connect    func(world.Identity) any
	disconnect func(world.Identity) any
	points     int
	drift      bool
}

// WithOptions sets the world.Options the world is built with. When its Codecs are nil, the
// catalog's reflective codecs are bound.
func WithOptions(opts world.Options) Option {
	return func(c *config) { c.opts = opts }
}

// WithConnectInputs makes Connect and Disconnect queue a host input for the next tick, built by
// connect and disconnect from the player's identity: how a game that tracks sessions learns of
// players joining and leaving. Either may be nil.
func WithConnectInputs(connect, disconnect func(id world.Identity) any) Option {
	return func(c *config) { c.connect, c.disconnect = connect, disconnect }
}

// W drives one world for a test.
type W struct {
	t       testing.TB
	factory world.Factory
	cfg     config

	world *world.World
	cat   *wire.Catalog
	last  world.TickResult

	queued   []world.InputItem
	outcomes []*Pending
	seqs     map[world.Identity]uint64
	online   map[world.Identity]bool
}

// New builds the world of factory, with reflective wire codecs bound. The world is closed when
// the test ends.
func New(t testing.TB, factory world.Factory, opts ...Option) *W {
	t.Helper()

	var cfg config
	for _, opt := range opts {
		opt(&cfg)
	}

	w := &W{
		t:       t,
		factory: factory,
		cfg:     cfg,
		seqs:    make(map[world.Identity]uint64),
		online:  make(map[world.Identity]bool),
	}

	wld, cat, err := build(factory, cfg.opts)
	if err != nil {
		t.Fatalf("worldtest.New: %v", err)
	}

	w.world, w.cat = wld, cat

	t.Cleanup(func() { _ = w.world.Close() })

	return w
}

// build makes a world and the reflective catalog of its schema, and binds the catalog's codecs
// unless opts brings its own.
func build(factory world.Factory, opts world.Options) (*world.World, *wire.Catalog, error) {
	wld, err := world.New(factory, opts)
	if err != nil {
		return nil, nil, err
	}

	view := wld.View()
	customs := make([]string, view.Customs())

	for i := range customs {
		customs[i] = view.Custom(i).Name()
	}

	cat, err := wire.ReflectCatalog(wld.Schema(), customs...)
	if err != nil {
		_ = wld.Close()
		return nil, nil, fmt.Errorf("catalog: %w", err)
	}

	if opts.Codecs == nil {
		if err := wld.BindCodecs(cat.Codecs()); err != nil {
			_ = wld.Close()
			return nil, nil, fmt.Errorf("bind codecs: %w", err)
		}
	}

	return wld, cat, nil
}

// World returns the world being driven. Restore replaces it.
func (w *W) World() *world.World {
	return w.world
}

// Catalog returns the reflective catalog the world's codecs come from.
func (w *W) Catalog() *wire.Catalog {
	return w.cat
}

// TickNum returns the last committed tick.
func (w *W) TickNum() world.TickNum {
	return w.world.TickNum()
}

// Tick runs one tick with the queued inputs followed by inputs, and fails the test if it errors.
func (w *W) Tick(inputs ...world.InputItem) world.TickResult {
	w.t.Helper()

	res, err := w.TickErr(inputs...)
	if err != nil {
		w.t.Fatalf("worldtest.Tick: tick %d: %v", w.world.TickNum()+1, err)
	}

	return res
}

// TickErr runs one tick with the queued inputs followed by inputs, and returns its error.
func (w *W) TickErr(inputs ...world.InputItem) (world.TickResult, error) {
	all := append(w.queued, inputs...) //nolint:gocritic // w.queued is dropped right after
	outcomes := w.outcomes
	w.queued, w.outcomes = nil, nil

	res, err := w.world.Tick(all...)
	if err != nil {
		for _, p := range outcomes {
			p.err = err
		}

		return res, err
	}

	w.last = res

	for i, p := range outcomes {
		p.reply, p.done = res.Replies[i], true
	}

	return res, nil
}

// TickN runs n ticks.
func (w *W) TickN(n int) {
	w.t.Helper()

	for range n {
		w.Tick()
	}
}

// Do runs fn in the world between ticks (world.World.Do) and fails the test if it errors.
func (w *W) Do(fn func(ctx *world.Context)) {
	w.t.Helper()

	if err := w.world.Do(fn); err != nil {
		w.t.Fatalf("worldtest.Do: %v", err)
	}
}

// Last returns the result of the last tick that committed. Its slices are valid until the next
// tick.
func (w *W) Last() world.TickResult {
	return w.last
}

// Changes returns the ChangeSet of the last tick that committed.
func (w *W) Changes() world.ChangeSet {
	return w.last.Changes
}

// Player returns the identity of the player with subject name.
func (*W) Player(name string) world.Identity {
	return world.PlayerIdentity(name)
}

// Connect returns the identity of player name and marks it online. With WithConnectInputs it
// queues the connect input for the next tick.
func (w *W) Connect(name string) world.Identity {
	id := world.PlayerIdentity(name)
	w.online[id] = true

	if w.cfg.connect != nil {
		w.Input(world.HostIdentity, w.cfg.connect(id))
	}

	return id
}

// Disconnect marks id offline. With WithConnectInputs it queues the disconnect input for the
// next tick.
func (w *W) Disconnect(id world.Identity) {
	delete(w.online, id)

	if w.cfg.disconnect != nil {
		w.Input(world.HostIdentity, w.cfg.disconnect(id))
	}
}

// Online reports whether id is connected.
func (w *W) Online(id world.Identity) bool {
	return w.online[id]
}

// Send queues a command from a player (or any identity) for the next tick, numbered with the
// sender's next sequence number. cmd is a value of a registered command type.
func (w *W) Send(from world.Identity, cmd any) *Pending {
	return w.queue(from, cmd, false)
}

// Input queues an input from a host or shard identity for the next tick.
func (w *W) Input(from world.Identity, body any) *Pending {
	return w.queue(from, body, false)
}

// InputDurable queues an input that asks for a snapshot (world.InputItem.Durable).
func (w *W) InputDurable(from world.Identity, body any) *Pending {
	return w.queue(from, body, true)
}

func (w *W) queue(from world.Identity, body any, durable bool) *Pending {
	w.seqs[from]++
	w.queued = append(w.queued, world.InputItem{Sender: from, Seq: w.seqs[from], Body: body, Durable: durable})
	p := &Pending{t: w.t}
	w.outcomes = append(w.outcomes, p)

	return p
}

// SendAndTick sends cmd and runs a tick, returning the command's reply.
func (w *W) SendAndTick(from world.Identity, cmd any) world.Reply {
	w.t.Helper()

	p := w.Send(from, cmd)
	w.Tick()

	return p.Reply()
}

// Ack acknowledges durable messages, as a link does once their destinations have them.
func (w *W) Ack(ids ...world.OutboxID) {
	w.world.AckOutbox(ids...)
}

// Snapshot returns the snapshot of the world's state, as a server would write it.
func (w *W) Snapshot() []byte {
	w.t.Helper()

	data, err := snapshot.Encode(w.world.View(), w.cat, snapshot.Extra{})
	if err != nil {
		w.t.Fatalf("worldtest.Snapshot: %v", err)
	}

	return data
}

// SnapshotHash returns the SHA-256 of the snapshot's bytes. Two worlds of one game hash the same
// exactly when they hold the same state: the entity store, every row in dense order, every var,
// timer, unacknowledged outbox message and snapshotter section, the tick and the stream epoch.
// Tests compare it in place of a digest.
func (w *W) SnapshotHash() [32]byte {
	w.t.Helper()

	return sha256.Sum256(w.Snapshot())
}

// Restore snapshots the world, builds a fresh one from the same factory, loads the snapshot into
// it, and continues with the new world, closing the old. Inputs queued and not yet ticked are
// kept for the next tick. Fetch the game again with Game afterwards.
func (w *W) Restore() {
	w.t.Helper()

	if err := w.RestoreFrom(w.Snapshot()); err != nil {
		w.t.Fatalf("worldtest.Restore: %v", err)
	}
}

// RestoreFrom replaces the world with a fresh one from the same factory, loaded from data: a
// snapshot of a world of the same game.
func (w *W) RestoreFrom(data []byte) error {
	wld, cat, err := build(w.factory, w.cfg.opts)
	if err != nil {
		return err
	}

	snap, err := snapshot.Decode(data, cat)
	if err == nil {
		err = wld.Load(snap)
	}

	if err != nil {
		_ = wld.Close()
		return err
	}

	_ = w.world.Close()
	w.world, w.cat, w.last = wld, cat, world.TickResult{}

	return nil
}

// Pending is the reply to a queued input, known once its tick has run.
type Pending struct {
	t     testing.TB
	reply world.Reply
	done  bool
	err   error
}

// Reply returns the input's reply, and fails the test when its tick has not run or failed.
func (p *Pending) Reply() world.Reply {
	p.t.Helper()

	switch {
	case p.err != nil:
		p.t.Fatalf("worldtest: the input's tick failed: %v", p.err)
	case !p.done:
		p.t.Fatal("worldtest: the input's tick has not run yet")
	}

	return p.reply
}

// Err returns nil for an accepted input, and otherwise the reply's error, or the tick's. It fails
// the test when the tick has not run yet.
func (p *Pending) Err() error {
	p.t.Helper()

	switch {
	case p.err != nil:
		return p.err
	case !p.done:
		p.t.Fatal("worldtest: the input's tick has not run yet")
	case !p.reply.OK() && p.reply.Err != nil:
		return p.reply.Err
	case !p.reply.OK():
		return fmt.Errorf("worldtest: reply %s: %s", p.reply.Code, p.reply.Message)
	}

	return nil
}

// Game returns the game of the harness's current world, as G.
func Game[G world.Game](w *W) G {
	w.t.Helper()

	g, ok := w.world.Game().(G)
	if !ok {
		w.t.Fatalf("worldtest.Game: the game is a %T", w.world.Game())
	}

	return g
}

// Events returns the events of type T the last tick emitted.
func Events[T any](w *W) []T {
	return world.EventsOf[T](w.last.Changes)
}

// Posted returns the durable messages of type T the last tick posted.
func Posted[T any](w *W) []world.Posted[T] {
	return world.PostedOf[T](w.last.Changes)
}

// Sent returns the live messages of type T the last tick sent.
func Sent[T any](w *W) []world.Posted[T] {
	return world.SentOf[T](w.last.Changes)
}

// Outbox returns the durable messages of type T posted and not yet acknowledged.
func Outbox[T any](w *W) []world.Posted[T] {
	return world.OutboxOf[T](w.world)
}
