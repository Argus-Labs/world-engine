package cardinaltest

import (
	"context"
	"flag"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/testutils"
	"google.golang.org/protobuf/proto"
)

func tbRequireNoError(t testing.TB, err error, msgAndArgs ...any) {
	t.Helper()

	if err != nil {
		if len(msgAndArgs) > 0 {
			if format, ok := msgAndArgs[0].(string); ok {
				t.Fatalf(format+": %v", append(msgAndArgs[1:], err)...)
			}
		}

		t.Fatalf("unexpected error: %v", err)
	}
}

func tbRequireTruef(t testing.TB, ok bool, format string, args ...any) {
	t.Helper()

	if !ok {
		t.Fatalf(format, args...)
	}
}

func tbRequireNotNil(t testing.TB, v any, msg string) {
	t.Helper()

	if v == nil || (reflect.ValueOf(v).Kind() == reflect.Pointer && reflect.ValueOf(v).IsNil()) {
		t.Fatal(msg)
	}
}

func tbAssertEqual[T comparable](t testing.TB, want, got T, msg string) {
	t.Helper()

	if want != got {
		t.Errorf("%s: got %v, want %v", msg, got, want)
	}
}

var numTicks = flag.Int("dst.ticks", 1000, "number of ticks to run in DST") //nolint:gochecknoglobals // test flag

// DSTSetupFunc registers systems, components, and commands on a World. It is called once during
// fixture creation, before the first tick.
type DSTSetupFunc func(w *cardinal.World)

// RunDST executes a deterministic simulation test (DST): a game-logic-agnostic fuzzer and structural
// state checker. The setup function registers game-specific systems; the harness handles everything
// else: randomized engine config, command generation from the registered command types, ticking,
// restart/restore and snapshot operations with randomized weights, and structural ECS invariant
// checking after every tick. Game logic correctness is irrelevant; only engine correctness matters.
//
// Usage from a game shard's test directory:
//
//	func TestDST(t *testing.T) {
//	    cardinaltest.RunDST(t, func(w *cardinal.World) {
//	        w.RegisterComponent[component.MyComponent]()
//	        w.RegisterSystem(&system.MySystem{})
//	        // ... register all components and systems
//	    }, []any{system.BootstrapCommand{Seed: 42}})
//	}
//
// preTestCommands are enqueued before randomized fuzz operations begin. This supports worlds that
// require deterministic bootstrap commands before entering an active state.
//
// The number of ticks defaults to 1000 and can be overridden with -dst.ticks:
//
//	go test ./... -dst.ticks=5000
func RunDST(t *testing.T, setup DSTSetupFunc, preTestCommands []any) {
	t.Helper()

	prng := testutils.NewRand(t)
	cfg := newDSTConfig(prng)

	fix := newDSTFixture(t, cfg, setup)
	for _, cmd := range preTestCommands {
		tbRequireNoError(t, fix.enqueueCommand(cmd))
	}

	// Add the world's commands as operations in the dst config.
	cmdOps := make([]string, 0, len(fix.cmdNames))
	for _, name := range fix.cmdNames {
		cmdOps = append(cmdOps, opCommandPrefix+name)
	}

	cfg.addCommandOps(prng, cmdOps)
	cfg.log(t)

	tick := 0
	for tick < cfg.Ticks {
		op := testutils.RandWeightedOp(prng, cfg.OpWeights)

		switch {
		case op == opTick:
			hooks.TickAt(fix.world, time.Unix(int64(tick), 0))

			// Assert structural ECS invariants and no shared mutable references after every tick.
			tbRequireNoError(t, hooks.Check(fix.world))

			tick++

		case strings.HasPrefix(op, opCommandPrefix):
			cmdName := strings.TrimPrefix(op, opCommandPrefix)
			payload := fix.randCommand(t, prng, cmdName)
			tbRequireNoError(t, hooks.SendEncodedCommand(fix.world, cmdName, payload, testutils.RandString(prng, 8)))

		case op == opRestart:
			hooks.Restart(fix.world)

		case op == opSnapshotRestore:
			hooks.Restart(fix.world)
			tbRequireNoError(t, hooks.RestoreLatest(fix.world))

			fix.verifySnapshotRoundtrip(t)
		}
	}

	// Final validation after all randomized operations complete.
	tbRequireNoError(t, hooks.Check(fix.world))

	// Verify live vs. snapshot-restored worlds stay identical across subsequent ticks & commands
	// (catches hidden aliasing or non-ECS state that round-trip encoding alone misses).
	fix.verifyLiveVsRestored(t, prng, cfg, setup, tick)

	// Ensure final world state remains serializable (a marshal failure panics).
	hooks.StateBytes(fix.world)
}

// Operations.
const (
	opTick            = "tick"
	opCommandPrefix   = "command:"
	opRestart         = "restart"
	opSnapshotRestore = "restore"
)

// engineOps are the non-command operations that may be randomly enabled.
var engineOps = []string{ //nolint:gochecknoglobals // DST operation table
	opTick,
	opRestart,
	opSnapshotRestore,
}

// -------------------------------------------------------------------------------------------------
// Config
// -------------------------------------------------------------------------------------------------

// dstConfig holds all configurable parameters for a DST run.
type dstConfig struct {
	Ticks        int
	OpWeights    testutils.OpWeights
	SnapshotRate uint32
}

func newDSTConfig(rng *rand.Rand) dstConfig {
	opWeights := testutils.RandOpWeights(rng, engineOps)
	// Tick must always be enabled so the simulation makes progress.
	opWeights[opTick] = uint64(1 + rng.IntN(100)) //nolint:gosec // not gonna happen
	// Cap restart/restore weights so the world state can grow complex before being disrupted.
	for _, op := range engineOps {
		if w, ok := opWeights[op]; ok && w > 5 {
			opWeights[op] = uint64(1 + rng.IntN(5)) //nolint:gosec // not gonna happen
		}
	}

	return dstConfig{
		Ticks:        *numTicks,
		OpWeights:    opWeights,
		SnapshotRate: uint32(1 + rng.IntN(25)), //nolint:gosec // bounded to [1,25]
	}
}

// addCommandOps adds per-command-type ops to the weights.
func (c *dstConfig) addCommandOps(rng *rand.Rand, cmdOps []string) {
	if len(cmdOps) == 0 {
		return
	}

	cmdWeights := testutils.RandOpWeights(rng, cmdOps)
	maps.Copy(c.OpWeights, cmdWeights)
}

func (c *dstConfig) log(t *testing.T) {
	t.Helper()
	t.Logf("DST config:")
	t.Logf("  ticks:         %d", c.Ticks)
	t.Logf("  op_weights:    %v", c.OpWeights)
	t.Logf("  snapshot_rate: %d", c.SnapshotRate)
}

// -------------------------------------------------------------------------------------------------
// Fixture
// -------------------------------------------------------------------------------------------------

type dstFixture struct {
	world    *cardinal.World
	storage  *memSnapshotStorage
	cmdNames []string
	cmdTypes map[string]reflect.Type // command name -> concrete payload type
}

func newDSTFixture(t *testing.T, cfg dstConfig, setup DSTSetupFunc) *dstFixture {
	t.Helper()

	// Suppress world logs during DST to reduce noise.
	t.Setenv("LOG_LEVEL", "disabled")

	// Snapshots are written inline to memSnapshotStorage, which asserts on t, so only this
	// goroutine may store them.
	storage := &memSnapshotStorage{t: t}

	w, err := hooks.NewDSTWorld(testhookDSTOptions(t, cfg.SnapshotRate, storage), setup)
	tbRequireNoError(t, err)

	names, types := hooks.CommandTypes(w)

	return &dstFixture{
		world:    w,
		storage:  storage,
		cmdNames: names,
		cmdTypes: types,
	}
}

// randCommand returns a random encoded payload for the command registered as name.
func (f *dstFixture) randCommand(t *testing.T, rng *rand.Rand, name string) []byte {
	t.Helper()

	return randCommandPayload(t, rng, f.world, f.cmdTypes[name])
}

func randCommandPayload(t *testing.T, rng *rand.Rand, w *cardinal.World, typ reflect.Type) []byte {
	t.Helper()

	return encodeRandomCommand(t, rng, typ, liveEntityIDs(w))
}

// encodeRandomCommand fills a fresh typ with random values, drawing entity IDs from live, and
// encodes it.
func encodeRandomCommand(t *testing.T, rng *rand.Rand, typ reflect.Type, live []cardinal.EntityID) []byte {
	t.Helper()

	val := reflect.New(typ).Elem()
	fillRandom(rng, val, live) // Recursive so not inlined

	payload, err := hooks.Encode(val.Interface())
	tbRequireNoError(t, err)

	return payload
}

func liveEntityIDs(w *cardinal.World) []cardinal.EntityID {
	return slices.Collect(w.Entities().All())
}

func (f *dstFixture) enqueueCommand(cmd any) error {
	return hooks.SendCommand(f.world, sender{Player: "dst-pretest"}, cmd)
}

// verifySnapshotRoundtrip checks that the world restore just loaded encodes back to exactly the world
// state in the snapshot it was loaded from. A codec that drops, reorders or invents anything, or an
// encoding that depends on more than the values, fails here for whatever components the game holds.
func (f *dstFixture) verifySnapshotRoundtrip(t *testing.T) {
	t.Helper()

	if f.storage.data == nil {
		return // Nothing stored yet, so restore loaded nothing.
	}

	snap, err := snapshot.Decode(f.storage.data)
	tbRequireNoError(t, err)
	restored, err := hooks.State(f.world)
	tbRequireNoError(t, err)
	tbRequireTruef(t, proto.Equal(snap.GetWorldState(), restored),
		"snapshot round trip: the restored world encodes differently from the snapshot at tick %d",
		snap.GetTickHeight())
}

// verifyLiveVsRestored snapshots the live world, restores it into a fresh clone world, runs the
// same commands and ticks on both, and asserts that both worlds still encode identically.
// This catches shared-slice/map/pointer aliasing or unpersisted side state that diverges after a
// crash restore even when a single round-trip encode matches.
func (f *dstFixture) verifyLiveVsRestored(
	t *testing.T, prng *rand.Rand, cfg dstConfig, setup DSTSetupFunc, nextTick int,
) {
	t.Helper()

	const steps = 3

	clone := newDSTFixture(t, cfg, setup)
	tbRequireNoError(t, hooks.CopyState(clone.world, f.world))

	for step := range steps {
		if len(f.cmdNames) > 0 {
			cmdName := f.cmdNames[prng.IntN(len(f.cmdNames))]
			payload := f.randCommand(t, prng, cmdName)
			player := testutils.RandString(prng, 8)

			tbRequireNoError(t, hooks.SendEncodedCommand(f.world, cmdName, slices.Clone(payload), player))
			tbRequireNoError(t, hooks.SendEncodedCommand(clone.world, cmdName, slices.Clone(payload), player))
		}

		ts := time.Unix(int64(nextTick+step), 0)
		hooks.TickAt(f.world, ts)
		hooks.TickAt(clone.world, ts)

		a, err := hooks.State(f.world)
		tbRequireNoError(t, err)

		b, err := hooks.State(clone.world)
		tbRequireNoError(t, err)

		tbRequireTruef(
			t,
			proto.Equal(a, b),
			"live vs restored divergence after step %d (check for aliased slices/maps/pointers or non-deterministic logic)",
			step,
		)
	}
}

// maxFillRepeats is how many times a type may appear inside itself while filling. A recursive type,
// such as a node holding a Slice of nodes, would otherwise grow without end: each collection draws
// about two entries, so the tree keeps branching. Past the limit the value is left zero, so a tree is
// filled a few levels deep and then stops.
const maxFillRepeats = 2

// maxFillLen bounds how many entries the filler draws for one slice, Slice or Map: 0 to 4.
const maxFillLen = 5

// fillRandom recursively fills a [reflect.Value] with random data based on its type.
func fillRandom(prng *rand.Rand, v reflect.Value, liveEntityIDs []cardinal.EntityID) {
	(&filler{prng: prng, live: liveEntityIDs, onPath: map[reflect.Type]int{}}).fill(v)
}

// filler carries one fillRandom call's state. onPath counts the types being filled on the current
// path, which is how a recursive type is noticed.
type filler struct {
	prng   *rand.Rand
	live   []cardinal.EntityID
	onPath map[reflect.Type]int
}

// enter reports whether a value of type t may be filled here, and if so records it on the path; the
// caller then defers leave. Only structs and slices are counted, since a recursive type has to pass
// through one of them.
func (f *filler) enter(t reflect.Type) bool {
	if f.onPath[t] > maxFillRepeats {
		return false
	}

	f.onPath[t]++

	return true
}

func (f *filler) leave(t reflect.Type) { f.onPath[t]-- }

func (f *filler) fill(v reflect.Value) {
	prng, liveEntityIDs := f.prng, f.live

	t := v.Type()
	if len(liveEntityIDs) > 0 &&
		(t == reflect.TypeFor[uint64]() || t == reflect.TypeFor[cardinal.EntityID]()) &&
		prng.IntN(10) < 9 {
		eid := liveEntityIDs[prng.IntN(len(liveEntityIDs))]
		v.SetUint(uint64(eid))

		return
	}

	switch v.Kind() { //nolint:exhaustive // only handle types used in command payloads
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(prng.Int64())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(prng.Uint64())
	case reflect.Float32, reflect.Float64:
		v.SetFloat(prng.Float64() * 1000)
	case reflect.Bool:
		v.SetBool(testutils.RandBool(prng))
	case reflect.String:
		const chars = "abcdefghijklmnopqrstuvwxyz"

		n := 1 + prng.IntN(12)

		b := make([]byte, n)
		for i := range b {
			b[i] = chars[prng.IntN(len(chars))]
		}

		v.SetString(string(b))
	case reflect.Struct:
		if !f.immutableSlice(v) && !f.immutableMap(v) {
			f.structFields(v)
		}
	case reflect.Slice:
		f.slice(v)
	case reflect.Map:
		f.goMap(v)
	case reflect.Pointer:
		f.pointer(v)
	case reflect.Array:
		for i := range v.Len() {
			f.fill(v.Index(i))
		}
	}
}

func (f *filler) goMap(v reflect.Value) {
	if !f.enter(v.Type()) {
		return
	}
	defer f.leave(v.Type())

	n := f.prng.IntN(maxFillLen)
	m := reflect.MakeMapWithSize(v.Type(), n)

	for range n {
		key := reflect.New(v.Type().Key()).Elem()
		val := reflect.New(v.Type().Elem()).Elem()

		f.fill(key)
		f.fill(val)
		m.SetMapIndex(key, val)
	}

	v.Set(m)
}

func (f *filler) pointer(v reflect.Value) {
	if !f.enter(v.Type()) {
		return
	}
	defer f.leave(v.Type())

	if f.prng.IntN(2) == 0 {
		v.Set(reflect.Zero(v.Type()))
		return
	}

	elem := reflect.New(v.Type().Elem())
	f.fill(elem.Elem())
	v.Set(elem)
}

func (f *filler) structFields(v reflect.Value) {
	if !f.enter(v.Type()) {
		return
	}
	defer f.leave(v.Type())

	for _, field := range v.Fields() {
		if field.CanSet() {
			f.fill(field)
		}
	}
}

func (f *filler) slice(v reflect.Value) {
	if !f.enter(v.Type()) {
		return
	}
	defer f.leave(v.Type())

	n := f.prng.IntN(maxFillLen)

	slice := reflect.MakeSlice(v.Type(), n, n)
	for i := range n {
		f.fill(slice.Index(i))
	}

	v.Set(slice)
}

// immutableSlice fills v with random elements when it is an immutable.Slice, and reports whether it
// was one. The struct walk in fillRandom cannot do it: a Slice's only field is unexported, so
// CanSet is false and the Slice would stay empty, leaving every command that carries one untested.
//
// immutable.SliceElem identifies the Slice and its element type, a random []T is built with the
// ordinary recursion, and Append takes it in one call on the emptied Slice — Append is variadic, so
// CallSlice hands it the whole slice at once. That is the Slice's own API, so immutable needs no
// setter and no codec.
func (f *filler) immutableSlice(v reflect.Value) bool {
	t := v.Type()

	elem, ok := immutable.SliceElem(t)
	if !ok {
		return false
	}
	// A Slice has no settable field, so the struct walk would pass it by in silence — the exact
	// failure this function exists to prevent.
	if !v.CanSet() {
		panic("dst: " + t.String() + " is not settable, so it cannot be filled")
	}

	n := f.prng.IntN(maxFillLen)

	items := reflect.MakeSlice(reflect.SliceOf(elem), n, n)
	for i := range n {
		f.fill(items.Index(i))
	}

	v.Set(reflect.Zero(t))
	v.Addr().MethodByName("Append").CallSlice([]reflect.Value{items})

	return true
}

// immutableMap is immutableSlice for an immutable.Map. It adds random entries one Set at a time; a
// repeated random key just overwrites, so the Map may end up with fewer entries than drawn.
func (f *filler) immutableMap(v reflect.Value) bool {
	t := v.Type()

	keyType, valueType, ok := immutable.MapTypes(t)
	if !ok {
		return false
	}

	if !v.CanSet() {
		panic("dst: " + t.String() + " is not settable, so it cannot be filled")
	}

	v.Set(reflect.Zero(t))
	set := v.Addr().MethodByName("Set")

	for range f.prng.IntN(maxFillLen) {
		key, value := reflect.New(keyType).Elem(), reflect.New(valueType).Elem()
		f.fill(key)
		f.fill(value)
		set.Call([]reflect.Value{key, value})
	}

	return true
}

// -------------------------------------------------------------------------------------------------
// In-memory snapshot storage
// -------------------------------------------------------------------------------------------------

// memSnapshotStorage keeps the last snapshot in memory and checks the envelope on the way in.
//
// It must only be driven by the synchronous snapshot writer (installed by RunDST), never by
// the background one. The reason is the assertions, not the field: require fails a test by calling
// t.FailNow, which is only valid on the goroutine running the test, so a mutex around snap would
// silence the race detector while leaving the actual defect in place. Storage that is worth
// pointing an async writer at is storage that does not assert.
type memSnapshotStorage struct {
	t    *testing.T
	data []byte
}

var _ snapshot.Storage = (*memSnapshotStorage)(nil)

func (m *memSnapshotStorage) Store(_ context.Context, tick uint64, data []byte) error {
	// Invariant: the bytes must be a complete, decodable envelope carrying a world state — what a
	// real backend would persist and a later boot would have to read.
	snap, err := snapshot.Decode(data)
	tbRequireNoError(m.t, err, "snapshot: Store bytes are not a valid Snapshot envelope")
	tbRequireNotNil(m.t, snap.GetWorldState(), "snapshot: Store called without a world state")
	tbAssertEqual(m.t, tick, snap.GetTickHeight(), "snapshot: envelope tick disagrees with Store's tick")

	// Ownership of the bytes transferred at Write, so retaining them is allowed.
	m.data = data

	return nil
}

func (m *memSnapshotStorage) Load(_ context.Context) ([]byte, error) {
	if m.data == nil {
		return nil, snapshot.ErrSnapshotNotFound
	}

	return slices.Clone(m.data), nil
}
