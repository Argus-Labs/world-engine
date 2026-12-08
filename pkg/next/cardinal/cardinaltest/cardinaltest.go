// Package cardinaltest is an in-process test harness for cardinal shards.
//
// A World wraps a shard with a manual clock. Tests seed state with Spawn, SpawnChild, Set and
// Push, queue commands with Send and acknowledgements with Ack, step with Tick, and read back with
// Get, Children, Queued, Events, Posted, Outbox and Changes.
//
// Every World also runs a second shard built from the same modules and fed the same edits and
// inputs. After every tick the two must agree on everything a tick produces: the digest, every
// reply, every event, every posted message, and what the ChangeSet lists as changed. Each shard's
// incremental digest must also equal one computed from scratch. Otherwise the test fails. Go
// randomises map iteration, so most ordering bugs in a system show up on the first run, whether
// the order reaches a table or only an event or a reply. A system that touches anything outside
// the shard runs twice per tick under this check: call DisableShadow for such tests.
package cardinaltest

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// World is an in-process shard with a manual clock.
type World struct {
	t      testing.TB
	shard  *cardinal.Shard
	shadow *cardinal.Shard
	schema map[reflect.Type]cardinal.SchemaEntry

	pending []cardinal.Input
	results []*outcome
	seq     uint64
	last    cardinal.TickResult
}

// outcome is where a queued input's reply lands once its tick has run.
type outcome struct {
	err     error
	signal  bool
	settled bool
}

// New builds a shard from modules with default options. Determinism checks run on every Tick.
func New(t testing.TB, mods ...cardinal.ModuleDef) *World {
	t.Helper()

	return NewWithOptions(t, cardinal.ShardOptions{}, mods...)
}

// NewWithOptions builds a shard from modules with the given ShardOptions.
func NewWithOptions(t testing.TB, opts cardinal.ShardOptions, mods ...cardinal.ModuleDef) *World {
	t.Helper()

	shard, err := cardinal.NewShard(opts, mods...)
	if err != nil {
		t.Fatalf("cardinaltest.New: %v", err)
	}

	// The second shard logs nothing: every record would be written twice.
	shadowOpts := opts
	shadowOpts.Log = nil

	shadow, err := cardinal.NewShard(shadowOpts, mods...)
	if err != nil {
		t.Fatalf("cardinaltest.New: second shard: %v", err)
	}

	w := &World{t: t, shard: shard, shadow: shadow, schema: make(map[reflect.Type]cardinal.SchemaEntry)}
	for _, entry := range shard.Schema() {
		w.schema[entry.Type] = entry
	}

	return w
}

// DisableShadow turns off the second shard. Use it when a system has effects outside the shard,
// such as a counter in the test, that must happen once per tick.
func (w *World) DisableShadow() {
	w.shadow = nil
}

// Shard returns the underlying Shard, for Schedule, Schema, View and the like.
func (w *World) Shard() *cardinal.Shard {
	return w.shard
}

// Player returns a signed-in client identity.
func (*World) Player(name string) cardinal.Identity {
	return cardinal.PlayerIdentity(name)
}

// each runs edit on the shard and on its shadow.
func (w *World) each(edit func(s *cardinal.Shard)) {
	edit(w.shard)

	if w.shadow != nil {
		edit(w.shadow)
	}
}

// Spawn creates an entity with the given components.
func (w *World) Spawn(owner cardinal.Identity, components ...any) cardinal.Entity {
	w.t.Helper()

	var spawned cardinal.Entity

	w.each(func(s *cardinal.Shard) {
		e, err := s.Spawn(owner, components...)
		if err != nil {
			w.t.Fatalf("cardinaltest.Spawn: %v", err)
		}

		if s != w.shard && e != spawned {
			w.t.Fatalf("cardinaltest.Spawn: the two shards disagree on the new entity: %s and %s", spawned, e)
		}

		spawned = e
	})

	return spawned
}

// SpawnChild creates a child of parent with the given components. The child has parent's owner
// and is destroyed with it.
func (w *World) SpawnChild(parent cardinal.Entity, components ...any) cardinal.Entity {
	w.t.Helper()

	var spawned cardinal.Entity

	w.each(func(s *cardinal.Shard) {
		e, err := s.SpawnChild(parent, components...)
		if err != nil {
			w.t.Fatalf("cardinaltest.SpawnChild: %v", err)
		}

		if s != w.shard && e != spawned {
			w.t.Fatalf("cardinaltest.SpawnChild: the two shards disagree on the new entity: %s and %s", spawned, e)
		}

		spawned = e
	})

	return spawned
}

// Destroy removes e and every descendant of e, with all their component rows, at once.
func (w *World) Destroy(e cardinal.Entity) {
	w.each(func(s *cardinal.Shard) { s.Destroy(e) })
}

// Parent returns the entity e was spawned as a child of, or the zero Entity.
func (w *World) Parent(e cardinal.Entity) cardinal.Entity {
	return w.shard.Parent(e)
}

// Children returns e's live children in spawn order.
func (w *World) Children(e cardinal.Entity) []cardinal.Entity {
	return slices.Collect(w.shard.Children(e))
}

// OwnedBy returns the live entities id owns, in spawn order.
func (w *World) OwnedBy(id cardinal.Identity) []cardinal.Entity {
	return slices.Collect(w.shard.OwnedBy(id))
}

// Alive reports whether e is currently live.
func (w *World) Alive(e cardinal.Entity) bool {
	return w.shard.Alive(e)
}

// Result is a pending command reply, filled in when the command's tick has run.
type Result struct {
	t   testing.TB
	out *outcome
}

// Err returns the command's reply error, or nil if it succeeded. A rejection satisfies
// cardinal.IsRejection; a command its system never reached is cardinal.ErrUnhandled; a command
// whose tick aborted wraps cardinal.ErrTickAborted. Calling it before the command's tick has run
// fails the test: there is no reply yet, and nil would read as success.
func (r Result) Err() error {
	r.t.Helper()

	if !r.out.settled {
		r.t.Fatalf("cardinaltest: Result.Err called before the command's tick has run")
	}

	return r.out.err
}

// Send queues a command for the next tick. cmd is a registered command or a pointer to one.
func (w *World) Send(from cardinal.Identity, cmd any) Result {
	w.t.Helper()

	cmdType := reflect.TypeOf(cmd)
	if cmdType != nil && cmdType.Kind() == reflect.Pointer {
		cmdType = cmdType.Elem()
	}

	if entry, ok := w.schema[cmdType]; !ok || entry.Kind != cardinal.KindCommand {
		w.t.Fatalf("cardinaltest.Send(%T): not a registered command", cmd)
	}

	return Result{t: w.t, out: w.queue(from, cmd, false)}
}

func (w *World) queue(from cardinal.Identity, body any, signal bool) *outcome {
	w.seq++
	out := &outcome{signal: signal}

	w.pending = append(w.pending, cardinal.Input{Sender: from, Seq: w.seq, Body: body})
	w.results = append(w.results, out)

	return out
}

// Tick runs one tick. It fails the test if a system panics, naming the system.
func (w *World) Tick() {
	w.t.Helper()

	if _, err := w.step(""); err != nil {
		w.t.Fatalf("cardinaltest.Tick: %v", err)
	}
}

// TickErr runs one tick and returns the error of an aborted tick instead of failing the test.
func (w *World) TickErr() (cardinal.TickResult, error) {
	w.t.Helper()

	return w.step("")
}

// TickN runs n consecutive ticks.
func (w *World) TickN(n int) {
	w.t.Helper()

	for range n {
		w.Tick()
	}
}

// step runs one tick on the shard and its shadow, running only the named system when one is
// given, and applies the determinism checks.
func (w *World) step(system string) (cardinal.TickResult, error) {
	w.t.Helper()

	in := cardinal.TickInput{Inputs: w.pending}
	before := w.shard.Digest()

	res, err := run(w.shard, system, in)
	if w.shadow != nil {
		w.checkShadow(system, in, res, err)
	}

	if inc, scratch := w.shard.Digest(), w.shard.RecomputeDigest(); inc != scratch {
		w.t.Fatalf("cardinaltest: incremental digest %016x differs from the recomputed %016x at tick %d",
			inc, scratch, w.shard.TickNum())
	}

	if err != nil && w.shard.Digest() != before {
		w.t.Fatalf("cardinaltest: an aborted tick changed the digest")
	}

	w.settle(res, err)

	return res, err
}

// checkShadow runs the tick the shard just ran on the shadow shard, and fails the test unless the
// two agree on whether it aborted, on everything it told the outside, and on the digest.
func (w *World) checkShadow(system string, in cardinal.TickInput, res cardinal.TickResult, err error) {
	w.t.Helper()

	shadowRes, shadowErr := run(w.shadow, system, in)
	if (err == nil) != (shadowErr == nil) {
		w.t.Fatalf("cardinaltest: determinism check failed: one shard aborted (%v) and the other did not (%v)",
			err, shadowErr)
	}

	if err == nil {
		if diff := diffOutputs(res, shadowRes); diff != "" {
			w.t.Fatalf("cardinaltest: determinism check failed at tick %d: %s", w.shard.TickNum(), diff)
		}
	}

	if a, b := w.shard.Digest(), w.shadow.Digest(); a != b {
		w.t.Fatalf("cardinaltest: determinism check failed at tick %d: digests %016x and %016x differ",
			w.shard.TickNum(), a, b)
	}
}

// diffOutputs says how what two shards told the outside differs: replies, events, and what the
// ChangeSet lists. Events, replies and urgent marks are not state, so the digest cannot show a
// system that computes them from something that is not state. It returns "" when the two agree.
func diffOutputs(a, b cardinal.TickResult) string {
	if diff := diffReplies(a.Replies, b.Replies); diff != "" {
		return diff
	}

	if diff := diffEvents(a.Changes.Events, b.Changes.Events); diff != "" {
		return diff
	}

	return diffChanges(a.Changes, b.Changes)
}

func diffReplies(a, b []cardinal.Reply) string {
	if len(a) != len(b) {
		return "the two shards replied to a different number of inputs"
	}

	for i := range a {
		if a[i].Code != b[i].Code || a[i].Message != b[i].Message {
			return fmt.Sprintf("reply %d is %s (%q) on one shard and %s (%q) on the other", i,
				a[i].Code, a[i].Message, b[i].Code, b[i].Message)
		}
	}

	return ""
}

func diffEvents(a, b []cardinal.EventBatch) string {
	if len(a) != len(b) {
		return "the two shards emitted different event types"
	}

	for i, batch := range a {
		other := b[i]
		if batch.Name != other.Name || batch.Count != other.Count {
			return "the two shards emitted different " + batch.Name + " events"
		}

		// Compared as the shard compares state, not with ==: an event that holds a NaN is the same
		// event on both shards.
		for j := range batch.Count {
			if !batch.Entry.Same(batch.At(j), other.At(j)) {
				return fmt.Sprintf("%s event %d differs between the two shards", batch.Name, j)
			}
		}
	}

	return ""
}

// diffChanges compares what two ChangeSets list as changed. The values the lists lead to are
// state, which the digest covers.
func diffChanges(x, y cardinal.ChangeSet) string {
	if x.Reset != y.Reset || !slices.Equal(x.Spawned, y.Spawned) || !slices.Equal(x.Destroyed, y.Destroyed) {
		return "the two shards spawned or destroyed different entities"
	}

	if len(x.Tables) != len(y.Tables) || len(x.Singletons) != len(y.Singletons) || len(x.Queues) != len(y.Queues) {
		return "the two shards changed different tables, singletons or queues"
	}

	for i, change := range x.Tables {
		other := y.Tables[i]
		if change.Name != other.Name || !slices.Equal(rowEntities(change.Inserted), rowEntities(other.Inserted)) ||
			!slices.Equal(rowEntities(change.Updated), rowEntities(other.Updated)) ||
			!slices.Equal(change.Deleted, other.Deleted) || !slices.Equal(change.Urgent, other.Urgent) {
			return "the two shards report different changes to " + change.Name
		}
	}

	for i, change := range x.Singletons {
		if change.Name != y.Singletons[i].Name {
			return "the two shards changed different singletons"
		}
	}

	for i, change := range x.Queues {
		other := y.Queues[i]
		if change.Name != other.Name || change.Popped != other.Popped || change.Pushed != other.Pushed {
			return "the two shards report different changes to queue " + change.Name
		}
	}

	return diffOutbox(x, y)
}

// diffOutbox compares what two ChangeSets list as posted to other shards and as acknowledged. A
// posted message leaves the shard, so it is compared in full: ID, destination, type and body.
func diffOutbox(x, y cardinal.ChangeSet) string {
	if len(x.Outbox) != len(y.Outbox) {
		return "the two shards posted a different number of messages"
	}

	for i, msg := range x.Outbox {
		other := y.Outbox[i]
		if msg.ID != other.ID || msg.To != other.To || msg.Entry.Type != other.Entry.Type ||
			!msg.Entry.Same(msg.Body, other.Body) {
			return fmt.Sprintf("posted message %s differs between the two shards", msg.ID)
		}
	}

	if !slices.Equal(x.OutboxAcked, y.OutboxAcked) {
		return "the two shards acknowledged different messages"
	}

	return ""
}

func rowEntities(rows []cardinal.Row) []cardinal.Entity {
	out := make([]cardinal.Entity, len(rows))
	for i, row := range rows {
		out[i] = row.Entity
	}

	return out
}

func run(s *cardinal.Shard, system string, in cardinal.TickInput) (cardinal.TickResult, error) {
	if system == "" {
		return s.Tick(in)
	}

	return s.TickSystem(system, in)
}

// settle hands each queued input its reply and remembers the tick's result.
func (w *World) settle(res cardinal.TickResult, err error) {
	w.t.Helper()

	for i, out := range w.results {
		out.settled = true

		switch {
		case err != nil:
			out.err = err
		case out.signal && !res.Replies[i].OK():
			w.t.Fatalf("cardinaltest.SendSignal(%T): %v", w.pending[i].Body, res.Replies[i].Err)
		default:
			out.err = res.Replies[i].Err
		}
	}

	w.pending = w.pending[:0]
	w.results = w.results[:0]
	w.last = res
}

// TickNum returns the last committed tick number.
func (w *World) TickNum() cardinal.TickNum {
	return w.shard.TickNum()
}

// Digest returns the shard's state digest.
func (w *World) Digest() uint64 {
	return w.shard.Digest()
}

// Changes returns the ChangeSet of the last tick, or an empty one if that tick aborted. Its
// contents are valid until the next tick.
func (w *World) Changes() cardinal.ChangeSet {
	return w.last.Changes
}

// Snapshot is a copy of a World's state taken by World.Snapshot.
type Snapshot struct {
	main   *cardinal.Checkpoint
	shadow *cardinal.Checkpoint
}

// Snapshot copies the world's whole state.
func (w *World) Snapshot() *Snapshot {
	snap := &Snapshot{main: w.shard.Checkpoint()}
	if w.shadow != nil {
		snap.shadow = w.shadow.Checkpoint()
	}

	return snap
}

// Restore puts the world back to a snapshot taken from it. Inputs still queued stay queued.
func (w *World) Restore(snap *Snapshot) {
	w.t.Helper()

	if err := w.shard.Restore(snap.main); err != nil {
		w.t.Fatalf("cardinaltest.Restore: %v", err)
	}

	if w.shadow != nil {
		if err := w.shadow.Restore(snap.shadow); err != nil {
			w.t.Fatalf("cardinaltest.Restore: second shard: %v", err)
		}
	}

	w.last = cardinal.TickResult{}
}

// Get reads component T on entity e.
func Get[T any](w *World, e cardinal.Entity) (T, bool) {
	return cardinal.Get[T](w.shard, e)
}

// Has reports whether entity e has component T.
func Has[T any](w *World, e cardinal.Entity) bool {
	return cardinal.Has[T](w.shard, e)
}

// Set writes component T on entity e outside a tick.
func Set[T any](w *World, e cardinal.Entity, v T) {
	w.t.Helper()

	w.each(func(s *cardinal.Shard) {
		if err := cardinal.Set(s, e, v); err != nil {
			w.t.Fatalf("cardinaltest.Set[%T]: %v", v, err)
		}
	})
}

// Delete removes component T from entity e outside a tick.
func Delete[T any](w *World, e cardinal.Entity) {
	w.t.Helper()

	w.each(func(s *cardinal.Shard) {
		if err := cardinal.Delete[T](s, e); err != nil {
			w.t.Fatalf("cardinaltest.Delete: %v", err)
		}
	})
}

// GetSingleton reads singleton T.
func GetSingleton[T any](w *World) T {
	w.t.Helper()

	v, ok := cardinal.GetSingleton[T](w.shard)
	if !ok {
		w.t.Fatalf("cardinaltest.GetSingleton[%T]: not registered", v)
	}

	return v
}

// SetSingleton replaces singleton T outside a tick.
func SetSingleton[T any](w *World, v T) {
	w.t.Helper()

	w.each(func(s *cardinal.Shard) {
		if err := cardinal.SetSingleton(s, v); err != nil {
			w.t.Fatalf("cardinaltest.SetSingleton[%T]: %v", v, err)
		}
	})
}

// Push appends v at the back of queue T outside a tick, as a system holding Push[T] would inside
// one.
func Push[T any](w *World, v T) {
	w.t.Helper()

	w.each(func(s *cardinal.Shard) {
		if err := cardinal.PushQueue(s, v); err != nil {
			w.t.Fatalf("cardinaltest.Push[%T]: %v", v, err)
		}
	})
}

// Queued returns what queue T holds, front first.
func Queued[T any](w *World) []T {
	return cardinal.QueueItems[T](w.shard)
}

// SendSignal queues a value of a signal for the next tick. For a signal declared External that is
// what the host does, and it is how a test drives one module in place of the modules that would
// feed it. A signal that is not External can be queued only for RunSystem, where it stands for
// what an earlier system would have sent; Tick fails the test on one, because in a whole tick the
// sender runs.
func SendSignal[T any](w *World, v T) {
	w.t.Helper()

	if entry, ok := w.schema[reflect.TypeFor[T]()]; !ok || entry.Kind != cardinal.KindSignal {
		w.t.Fatalf("cardinaltest.SendSignal[%T]: not a declared signal", v)
	}

	w.queue(cardinal.HostIdentity, v, true)
}

// Signals returns the signals of type T sent during the last tick, in stream order. With
// RunSystem it shows what one system sent.
func Signals[T any](w *World) []T {
	return cardinal.SignalsOf[T](w.shard)
}

// Events returns the events of type T emitted by the last tick, or none if that tick aborted.
func Events[T any](w *World) []T {
	events := cardinal.EventsOf[T](w.last.Changes)
	if len(events) == 0 {
		return nil
	}

	return append([]T(nil), events...)
}

// Ack queues, for the next tick, the host's acknowledgement of the posted message with this ID,
// as a host sends it once the message has been published.
func (w *World) Ack(id cardinal.OutboxID) {
	w.queue(cardinal.HostIdentity, cardinal.OutboxAck{ID: id}, true)
}

// Posted returns the messages of type T the last tick posted to other shards, in posting order,
// or none if that tick aborted.
func Posted[T any](w *World) []cardinal.Posted[T] {
	return cardinal.PostedOf[T](w.last.Changes)
}

// Outbox returns what outbox T holds: the messages posted and not yet acknowledged, oldest first.
func Outbox[T any](w *World) []cardinal.Posted[T] {
	return cardinal.OutboxOf[T](w.shard)
}

// RunSystem runs one tick in which only system S runs, against the state the test prepared.
// Queued commands and signals are delivered to it; read what it did with Get, Events and Signals.
// It fails the test if S is not in the shard's schedule or if it panics.
func RunSystem[S interface{ Run(cardinal.Tick) }](w *World) {
	w.t.Helper()

	want := reflect.TypeFor[S]()

	for _, sys := range w.shard.Schedule() {
		if sys.Type != want {
			continue
		}

		if _, err := w.step(sys.Name); err != nil {
			w.t.Fatalf("cardinaltest.RunSystem[%s]: %v", want.String(), err)
		}

		return
	}

	w.t.Fatalf("cardinaltest.RunSystem[%s]: no such system in the schedule", want.String())
}

// RequireDeterministic runs a scenario twice, in two worlds built by build, and fails the test at
// the first tick whose digests differ. step is called before each tick, with the tick's index
// from 0, to queue that tick's inputs; it may be nil.
func RequireDeterministic(t testing.TB, ticks int, build func() *World, step func(w *World, tick int)) {
	t.Helper()

	a, b := build(), build()
	if a.Digest() != b.Digest() {
		t.Fatalf("cardinaltest.RequireDeterministic: digests differ before the first tick")
	}

	for i := range ticks {
		if step != nil {
			step(a, i)
			step(b, i)
		}

		a.Tick()
		b.Tick()

		if a.Digest() != b.Digest() {
			t.Fatalf("cardinaltest.RequireDeterministic: digests %016x and %016x differ at tick %d",
				a.Digest(), b.Digest(), a.TickNum())
		}
	}
}
