// Package worldtest is an in-process test harness for World simulations.
//
// A Harness drives a world with a manual clock. Use [Harness.SendAndTick] for a
// single command, or queue several with [Harness.Send] before [Harness.Tick].
// Tests seed state with Spawn, SpawnChild, Set and PushQueue and read back with
// Get, Children, QueueItems, Events, Posted, Outbox and Changes.
//
// The harness runs a second world with the same modules, edits and
// inputs. After every tick the two must agree on everything a tick produces: the digest, every
// reply, every event, every posted message, and what the ChangeSet lists as changed. Each world's
// incremental digest must also equal one computed from scratch. Otherwise the test fails. Go
// randomises map iteration, so most ordering bugs in a system show up on the first run, whether
// the order reaches a table or only an event or a reply. A system that touches anything outside
// the world runs twice per tick under this check: call DisableShadow for such tests.
package worldtest

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"weak"

	"github.com/argus-labs/world-engine/world"
)

// Harness drives a [world.World] and checks its output against a second copy.
type Harness struct {
	t       testing.TB
	primary *world.World
	shadow  *world.World
	schema  map[reflect.Type]world.SchemaEntry

	pending []world.Input
	results []*outcome
	seq     uint64
	last    world.TickResult
}

// outcome is where a queued input's reply lands once its tick has run.
type outcome struct {
	err     error
	signal  bool
	settled bool
}

// New tests a single module or the same definition passed to world.New.
// Each copy starts independently, without opening the server. Test-end invalidation of derived
// resources is registered via a weak reference and is best-effort for harnesses already garbage
// collected before test cleanup runs.
func New(t testing.TB, def world.Manifest) *Harness {
	t.Helper()

	opts, mods, err := world.SimulationConfig(def)
	if err != nil {
		t.Fatalf("worldtest.New: %v", err)
	}

	return NewWithOptions(t, opts, mods...)
}

// NewWithOptions builds a world from modules with the given world.Options.
func NewWithOptions(t testing.TB, opts world.Options, mods ...world.ModuleDef) *Harness {
	t.Helper()

	primary, err := world.NewWithOptions(opts, mods...)
	if err != nil {
		t.Fatalf("worldtest.New: %v", err)
	}

	// Only the primary world should emit logs and observer callbacks.
	shadowOpts := opts
	shadowOpts.Log = nil
	shadowOpts.Observer = nil

	shadow, err := world.NewWithOptions(shadowOpts, mods...)
	if err != nil {
		primary.InvalidateResources()
		t.Fatalf("worldtest.New: second world: %v", err)
	}

	w := &Harness{t: t, primary: primary, shadow: shadow, schema: make(map[reflect.Type]world.SchemaEntry)}
	for _, entry := range primary.Schema() {
		w.schema[entry.Type] = entry
	}

	// Hold only a weak reference from t.Cleanup so short-lived harnesses created in loops can be
	// reclaimed by GC before the test ends, while live harnesses release derived resources on exit.
	hw := weak.Make(w)

	t.Cleanup(func() {
		if h := hw.Value(); h != nil {
			h.primary.InvalidateResources()

			if h.shadow != nil {
				h.shadow.InvalidateResources()
			}
		}
	})

	return w
}

// DisableShadow turns off the second world. Use it when a system has effects outside the world,
// such as a counter in the test, that must happen once per tick.
func (w *Harness) DisableShadow() {
	if w.shadow != nil {
		w.shadow.InvalidateResources()
		w.shadow = nil
	}
}

// Owner returns the entity's owner, or "" if it is not alive.
func (w *Harness) Owner(e world.Entity) world.Identity {
	return w.primary.Owner(e)
}

// Schedule returns the systems in execution order.
func (w *Harness) Schedule() []world.ScheduledSystem {
	return w.primary.Schedule()
}

// Schema returns a copy of the world's registered types.
func (w *Harness) Schema() []world.SchemaEntry {
	return w.primary.Schema()
}

// Player returns a signed-in client identity.
func (*Harness) Player(name string) world.Identity {
	return world.PlayerIdentity(name)
}

// each runs edit on the world and on its shadow.
func (w *Harness) each(edit func(s *world.World)) {
	edit(w.primary)

	if w.shadow != nil {
		edit(w.shadow)
	}
}

// eachErr runs edit on the world and on its shadow, stopping on the first error.
func (w *Harness) eachErr(edit func(s *world.World) error) error {
	if err := edit(w.primary); err != nil {
		return err
	}

	if w.shadow != nil {
		return edit(w.shadow)
	}

	return nil
}

// Spawn creates an entity with the given components.
func (w *Harness) Spawn(owner world.Identity, components ...any) world.Entity {
	w.t.Helper()

	spawned, err := w.primary.Spawn(owner, components...)
	if err != nil {
		w.t.Fatalf("worldtest.Spawn: %v", err)
	}

	if w.shadow != nil {
		other, err := w.shadow.Spawn(owner, components...)
		if err != nil {
			w.t.Fatalf("worldtest.Spawn: %v", err)
		}

		if other != spawned {
			w.t.Fatalf("worldtest.Spawn: the two worlds disagree on the new entity: %s and %s", spawned, other)
		}
	}

	return spawned
}

// SpawnChild creates a child of parent with the given components. The child has parent's owner
// and is destroyed with it.
func (w *Harness) SpawnChild(parent world.Entity, components ...any) world.Entity {
	w.t.Helper()

	spawned, err := w.primary.SpawnChild(parent, components...)
	if err != nil {
		w.t.Fatalf("worldtest.SpawnChild: %v", err)
	}

	if w.shadow != nil {
		other, err := w.shadow.SpawnChild(parent, components...)
		if err != nil {
			w.t.Fatalf("worldtest.SpawnChild: %v", err)
		}

		if other != spawned {
			w.t.Fatalf("worldtest.SpawnChild: the two worlds disagree on the new entity: %s and %s", spawned, other)
		}
	}

	return spawned
}

// Destroy removes e and every descendant of e, with all their component rows, at once.
func (w *Harness) Destroy(e world.Entity) {
	w.each(func(s *world.World) { s.Destroy(e) })
}

// Parent returns the entity e was spawned as a child of, or the zero Entity.
func (w *Harness) Parent(e world.Entity) world.Entity {
	return w.primary.Parent(e)
}

// Children returns e's live children in spawn order.
func (w *Harness) Children(e world.Entity) []world.Entity {
	return slices.Collect(w.primary.Children(e))
}

// OwnedBy returns the live entities id owns, in spawn order.
func (w *Harness) OwnedBy(id world.Identity) []world.Entity {
	return slices.Collect(w.primary.OwnedBy(id))
}

// Alive reports whether e is currently live.
func (w *Harness) Alive(e world.Entity) bool {
	return w.primary.Alive(e)
}

// Result is a pending command reply, filled in when the command's tick has run.
type Result struct {
	t   testing.TB
	out *outcome
}

// Err returns the command's reply error, or nil if it succeeded. A rejection satisfies
// world.IsRejection; a command its system never reached is world.ErrUnhandled; a command
// whose tick aborted wraps world.ErrTickAborted. Calling it before the command's tick has run
// fails the test: there is no reply yet, and nil would read as success.
func (r Result) Err() error {
	r.t.Helper()

	if !r.out.settled {
		r.t.Fatalf("worldtest: Result.Err called before the command's tick has run")
	}

	return r.out.err
}

// Send queues a command for the next tick. cmd is a registered command or a pointer to one.
func (w *Harness) Send(from world.Identity, cmd any) Result {
	w.t.Helper()

	cmdType := reflect.TypeOf(cmd)
	if cmdType != nil && cmdType.Kind() == reflect.Pointer {
		cmdType = cmdType.Elem()
	}

	if entry, ok := w.schema[cmdType]; !ok || entry.Kind != world.KindCommand {
		w.t.Fatalf("worldtest.Send(%T): not a registered command", cmd)
	}

	return Result{t: w.t, out: w.queue(from, cmd, false)}
}

// SendAndTick queues cmd, runs one tick including any inputs already queued,
// and returns this command's reply error. An aborted tick fails the test as
// [Harness.Tick] does. Use [Harness.Send] and [Harness.TickErr] to test aborts.
func (w *Harness) SendAndTick(from world.Identity, cmd any) error {
	w.t.Helper()

	reply := w.Send(from, cmd)
	w.Tick()

	return reply.Err()
}

func (w *Harness) queue(from world.Identity, body any, signal bool) *outcome {
	w.seq++
	out := &outcome{signal: signal}

	w.pending = append(w.pending, world.Input{Sender: from, Seq: w.seq, Body: body})
	w.results = append(w.results, out)

	return out
}

// Tick runs one tick. It fails the test if a system panics, naming the system.
func (w *Harness) Tick() {
	w.t.Helper()

	if _, err := w.step(""); err != nil {
		w.t.Fatalf("worldtest.Tick: %v", err)
	}
}

// TickErr runs one tick and returns the error of an aborted tick instead of failing the test.
func (w *Harness) TickErr() (world.TickResult, error) {
	w.t.Helper()

	return w.step("")
}

// TickN runs n consecutive ticks.
func (w *Harness) TickN(n int) {
	w.t.Helper()

	for range n {
		w.Tick()
	}
}

// step runs one tick on the world and its shadow, running only the named system when one is
// given, and applies the determinism checks.
func (w *Harness) step(system string) (world.TickResult, error) {
	w.t.Helper()

	in := w.pending
	before := w.primary.Digest()

	res, err := run(w.primary, system, in)
	if w.shadow != nil {
		w.checkShadow(system, in, res, err)
	}

	if inc, scratch := w.primary.Digest(), w.primary.RecomputeDigest(); inc != scratch {
		w.t.Fatalf("worldtest: incremental digest %016x differs from the recomputed %016x at tick %d",
			inc, scratch, w.primary.TickNum())
	}

	if err != nil && w.primary.Digest() != before {
		w.t.Fatalf("worldtest: an aborted tick changed the digest")
	}

	w.settle(res, err)

	return res, err
}

// checkShadow runs the tick the world just ran on the shadow world, and fails the test unless the
// two agree on whether it aborted, on everything it told the outside, and on the digest.
func (w *Harness) checkShadow(system string, in []world.Input, res world.TickResult, err error) {
	w.t.Helper()

	shadowRes, shadowErr := run(w.shadow, system, in)
	if (err == nil) != (shadowErr == nil) {
		w.t.Fatalf("worldtest: determinism check failed: one world aborted (%v) and the other did not (%v)",
			err, shadowErr)
	}

	if err == nil {
		if diff := diffOutputs(res, shadowRes); diff != "" {
			w.t.Fatalf("worldtest: determinism check failed at tick %d: %s", w.primary.TickNum(), diff)
		}
	}

	if a, b := w.primary.Digest(), w.shadow.Digest(); a != b {
		w.t.Fatalf("worldtest: determinism check failed at tick %d: digests %016x and %016x differ",
			w.primary.TickNum(), a, b)
	}
}

// diffOutputs says how what two worlds told the outside differs: replies, events, and what the
// ChangeSet lists. Events, replies and urgent marks are not state, so the digest cannot show a
// system that computes them from something that is not state. It returns "" when the two agree.
func diffOutputs(a, b world.TickResult) string {
	if diff := diffReplies(a.Replies, b.Replies); diff != "" {
		return diff
	}

	if diff := diffEvents(a.Changes.Events, b.Changes.Events); diff != "" {
		return diff
	}

	return diffChanges(a.Changes, b.Changes)
}

func diffReplies(a, b []world.Reply) string {
	if len(a) != len(b) {
		return "the two worlds replied to a different number of inputs"
	}

	for i := range a {
		if a[i].Code != b[i].Code || a[i].Message != b[i].Message {
			return fmt.Sprintf("reply %d is %s (%q) on one world and %s (%q) on the other", i,
				a[i].Code, a[i].Message, b[i].Code, b[i].Message)
		}
	}

	return ""
}

func diffEvents(a, b []world.EventBatch) string {
	if len(a) != len(b) {
		return "the two worlds emitted different event types"
	}

	for i, batch := range a {
		other := b[i]
		if batch.Name != other.Name || batch.Count != other.Count {
			return "the two worlds emitted different " + batch.Name + " events"
		}

		// Compared as the world compares state, not with ==: an event that holds a NaN is the same
		// event on both worlds.
		for j := range batch.Count {
			if !batch.Entry.Same(batch.At(j), other.At(j)) {
				return fmt.Sprintf("%s event %d differs between the two worlds", batch.Name, j)
			}
		}
	}

	return ""
}

// diffChanges compares what two ChangeSets list as changed. The values the lists lead to are
// state, which the digest covers.
func diffChanges(x, y world.ChangeSet) string {
	if x.Reset != y.Reset || !slices.Equal(x.Spawned, y.Spawned) || !slices.Equal(x.Destroyed, y.Destroyed) {
		return "the two worlds spawned or destroyed different entities"
	}

	if len(x.Tables) != len(y.Tables) || len(x.Singletons) != len(y.Singletons) || len(x.Queues) != len(y.Queues) {
		return "the two worlds changed different tables, singletons or queues"
	}

	for i, change := range x.Tables {
		other := y.Tables[i]
		if change.Name != other.Name || !slices.Equal(rowEntities(change.Inserted), rowEntities(other.Inserted)) ||
			!slices.Equal(rowEntities(change.Updated), rowEntities(other.Updated)) ||
			!slices.Equal(change.Deleted, other.Deleted) || !slices.Equal(change.Urgent, other.Urgent) {
			return "the two worlds report different changes to " + change.Name
		}
	}

	for i, change := range x.Singletons {
		if change.Name != y.Singletons[i].Name {
			return "the two worlds changed different singletons"
		}
	}

	for i, change := range x.Queues {
		other := y.Queues[i]
		if change.Name != other.Name || change.Popped != other.Popped || change.Pushed != other.Pushed {
			return "the two worlds report different changes to queue " + change.Name
		}
	}

	return diffOutbox(x, y)
}

// diffOutbox compares what two ChangeSets list as posted to other shards and as acknowledged. A
// posted message leaves the world, so it is compared in full: ID, destination, type and body.
func diffOutbox(x, y world.ChangeSet) string {
	if len(x.Outbox) != len(y.Outbox) {
		return "the two worlds posted a different number of messages"
	}

	for i, msg := range x.Outbox {
		other := y.Outbox[i]
		if msg.ID != other.ID || msg.To != other.To || msg.Entry.Type != other.Entry.Type ||
			!msg.Entry.Same(msg.Body, other.Body) {
			return fmt.Sprintf("posted message %s differs between the two worlds", msg.ID)
		}
	}

	if !slices.Equal(x.OutboxAcked, y.OutboxAcked) {
		return "the two worlds acknowledged different messages"
	}

	return ""
}

func rowEntities(rows []world.Row) []world.Entity {
	out := make([]world.Entity, len(rows))
	for i, row := range rows {
		out[i] = row.Entity
	}

	return out
}

func run(s *world.World, system string, in []world.Input) (world.TickResult, error) {
	if system == "" {
		return s.Tick(in...)
	}

	return s.TickSystem(system, in...)
}

// settle hands each queued input its reply and remembers the tick's result.
func (w *Harness) settle(res world.TickResult, err error) {
	w.t.Helper()

	for i, out := range w.results {
		out.settled = true

		switch {
		case err != nil:
			out.err = err
		case out.signal && !res.Replies[i].OK():
			w.t.Fatalf("worldtest.SendSignal(%T): %v", w.pending[i].Body, res.Replies[i].Err)
		default:
			out.err = res.Replies[i].Err
		}
	}

	clear(w.pending)
	clear(w.results)
	w.pending = w.pending[:0]
	w.results = w.results[:0]
	w.last = res
}

// TickNum returns the last committed tick number.
func (w *Harness) TickNum() world.TickNum {
	return w.primary.TickNum()
}

// Digest returns the world's state digest.
func (w *Harness) Digest() uint64 {
	return w.primary.Digest()
}

// Changes returns the ChangeSet of the last tick, or an empty one if that tick aborted. Its
// contents are valid until the next tick.
func (w *Harness) Changes() world.ChangeSet {
	return w.last.Changes
}

// Checkpoint is a copy of a world's state taken by [Harness.Checkpoint].
type Checkpoint struct {
	main   *world.Checkpoint
	shadow *world.Checkpoint
}

// Checkpoint copies the world's whole state.
func (w *Harness) Checkpoint() *Checkpoint {
	snap := &Checkpoint{main: w.primary.Checkpoint()}
	if w.shadow != nil {
		snap.shadow = w.shadow.Checkpoint()
	}

	return snap
}

// Restore puts the world back to a snapshot taken from it. Inputs still queued stay queued.
func (w *Harness) Restore(snap *Checkpoint) {
	w.t.Helper()

	if snap == nil {
		w.t.Fatal("worldtest.Restore: nil checkpoint")
	}

	if err := w.primary.Restore(snap.main); err != nil {
		w.t.Fatalf("worldtest.Restore: %v", err)
	}

	if w.shadow != nil {
		if err := w.shadow.Restore(snap.shadow); err != nil {
			w.t.Fatalf("worldtest.Restore: second world: %v", err)
		}
	}

	w.last = world.TickResult{}
}

// Get reads component T on entity e.
func Get[T any](w *Harness, e world.Entity) (T, bool) {
	return world.Get[T](w.primary, e)
}

// Has reports whether entity e has component T.
func Has[T any](w *Harness, e world.Entity) bool {
	return world.Has[T](w.primary, e)
}

// Set writes component T on entity e outside a tick.
func Set[T any](w *Harness, e world.Entity, v T) {
	w.t.Helper()

	if err := w.eachErr(func(s *world.World) error { return world.Set(s, e, v) }); err != nil {
		w.t.Fatalf("worldtest.Set[%T]: %v", v, err)
	}
}

// Delete removes component T from entity e outside a tick.
func Delete[T any](w *Harness, e world.Entity) {
	w.t.Helper()

	if err := w.eachErr(func(s *world.World) error { return world.Delete[T](s, e) }); err != nil {
		w.t.Fatalf("worldtest.Delete: %v", err)
	}
}

// GetSingleton reads singleton T.
func GetSingleton[T any](w *Harness) T {
	w.t.Helper()

	v, ok := world.GetSingleton[T](w.primary)
	if !ok {
		w.t.Fatalf("worldtest.GetSingleton[%T]: not registered", v)
	}

	return v
}

// SetSingleton replaces singleton T outside a tick.
func SetSingleton[T any](w *Harness, v T) {
	w.t.Helper()

	if err := w.eachErr(func(s *world.World) error { return world.SetSingleton(s, v) }); err != nil {
		w.t.Fatalf("worldtest.SetSingleton[%T]: %v", v, err)
	}
}

// PushQueue appends v at the back of queue T outside a tick, as a system holding Push[T] would inside
// one.
func PushQueue[T any](w *Harness, v T) {
	w.t.Helper()

	if err := w.eachErr(func(s *world.World) error { return world.PushQueue(s, v) }); err != nil {
		w.t.Fatalf("worldtest.PushQueue[%T]: %v", v, err)
	}
}

// QueueItems returns what queue T holds, front first.
func QueueItems[T any](w *Harness) []T {
	return world.QueueItems[T](w.primary)
}

// SendSignal queues a value of a signal for the next tick. For a signal declared External that is
// what the host does, and it is how a test drives one module in place of the modules that would
// feed it. A signal that is not External can be queued only for RunSystem, where it stands for
// what an earlier system would have sent; Tick fails the test on one, because in a whole tick the
// sender runs.
func SendSignal[T any](w *Harness, v T) {
	w.t.Helper()

	if entry, ok := w.schema[reflect.TypeFor[T]()]; !ok || entry.Kind != world.KindSignal {
		w.t.Fatalf("worldtest.SendSignal[%T]: not a declared signal", v)
	}

	w.queue(world.HostIdentity, v, true)
}

// Signals returns the signals of type T sent during the last tick, in stream order. With
// RunSystem it shows what one system sent.
func Signals[T any](w *Harness) []T {
	return world.SignalsOf[T](w.primary)
}

// Events returns the events of type T emitted by the last tick, or none if that tick aborted.
func Events[T any](w *Harness) []T {
	events := world.EventsOf[T](w.last.Changes)
	if len(events) == 0 {
		return nil
	}

	return slices.Clone(events)
}

// Ack queues, for the next tick, the host's acknowledgement of the posted message with this ID,
// as a host sends it once the message has been published.
func (w *Harness) Ack(id world.OutboxID) {
	w.queue(world.HostIdentity, world.OutboxAck{ID: id}, true)
}

// Posted returns the messages of type T the last tick posted to other shards, in posting order,
// or none if that tick aborted.
func Posted[T any](w *Harness) []world.Posted[T] {
	return world.PostedOf[T](w.last.Changes)
}

// Outbox returns what outbox T holds: the messages posted and not yet acknowledged, oldest first.
func Outbox[T any](w *Harness) []world.Posted[T] {
	return world.OutboxOf[T](w.primary)
}

// RunSystem runs one tick in which only system S runs, against the state the test prepared.
// Queued commands and signals are delivered to it; read what it did with Get, Events and Signals.
// It fails the test if S is not in the world's schedule or if it panics.
func RunSystem[S interface{ Run(world.Tick) }](w *Harness) {
	w.t.Helper()

	want := reflect.TypeFor[S]()

	for _, sys := range w.primary.Schedule() {
		if sys.Type != want {
			continue
		}

		if _, err := w.step(sys.Name); err != nil {
			w.t.Fatalf("worldtest.RunSystem[%s]: %v", want.String(), err)
		}

		return
	}

	w.t.Fatalf("worldtest.RunSystem[%s]: no such system in the schedule", want.String())
}

// RequireDeterministic runs a scenario twice, in two worlds built by build, and fails the test at
// the first tick whose digests differ. step is called before each tick, with the tick's index
// from 0, to queue that tick's inputs; it may be nil.
func RequireDeterministic(t testing.TB, ticks int, build func() *Harness, step func(w *Harness, tick int)) {
	t.Helper()

	a, b := build(), build()
	if a.Digest() != b.Digest() {
		t.Fatalf("worldtest.RequireDeterministic: digests differ before the first tick")
	}

	for i := range ticks {
		if step != nil {
			step(a, i)
			step(b, i)
		}

		a.Tick()
		b.Tick()

		if a.Digest() != b.Digest() {
			t.Fatalf("worldtest.RequireDeterministic: digests %016x and %016x differ at tick %d",
				a.Digest(), b.Digest(), a.TickNum())
		}
	}
}
