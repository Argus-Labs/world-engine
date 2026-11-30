package cardinal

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

	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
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

func tbAssertTruef(t testing.TB, ok bool, format string, args ...any) {
	t.Helper()

	if !ok {
		t.Errorf(format, args...)
	}
}

func tbAssertNotNil(t testing.TB, v any, msg string) {
	t.Helper()

	if v == nil || (reflect.ValueOf(v).Kind() == reflect.Pointer && reflect.ValueOf(v).IsNil()) {
		t.Error(msg)
	}
}

func tbAssertNotEmpty(t testing.TB, s string, msg string) {
	t.Helper()

	if s == "" {
		t.Error(msg)
	}
}

var numTicks = flag.Int("dst.ticks", 1000, "number of ticks to run in DST") //nolint:gochecknoglobals // test flag

// DSTSetupFunc registers systems, components, and commands on a World. It is called once during
// fixture creation, before the first tick.
type DSTSetupFunc func(w *World)

// RunDST executes a deterministic simulation test (DST): a game-logic-agnostic fuzzer and structural
// state checker. The setup function registers game-specific systems; the harness handles everything
// else: randomized engine config, command generation from the registered command types, ticking,
// restart/restore and snapshot operations with randomized weights, and structural ECS invariant
// checking after every tick. Game logic correctness is irrelevant; only engine correctness matters.
//
// Usage from a game shard's test directory:
//
//	func TestDST(t *testing.T) {
//	    cardinal.RunDST(t, func(w *cardinal.World) {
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
//	go test ./pkg/cardinal/... -dst.ticks=5000
func RunDST(t *testing.T, setup DSTSetupFunc, preTestCommands []any) {
	t.Helper()

	prng := testutils.NewRand(t)
	cfg := newDSTConfig(prng)

	fix := newDSTFixture(t, cfg, setup)
	for _, cmd := range preTestCommands {
		tbRequireNoError(t, fix.enqueueCommand(cmd))
	}

	// Add the world's commmands as operations in the dst config.
	cmdNames := fix.world.commands.names()

	cmdOps := make([]string, 0, len(cmdNames))
	for _, name := range cmdNames {
		cmdOps = append(cmdOps, opCommandPrefix+name)
	}

	cfg.addCommandOps(prng, cmdOps)
	cfg.log(t)

	// fix.logWorldState(t, "before")

	tick := 0
	for tick < cfg.Ticks {
		op := testutils.RandWeightedOp(prng, cfg.OpWeights)

		switch {
		case op == opTick:
			timestamp := time.Unix(int64(tick), 0)
			fix.world.Tick(timestamp)

			// Assert structural ECS invariants and no shared mutable references after every tick.
			tbRequireNoError(t, fix.world.state.checkWorld())
			tbRequireNoError(t, fix.world.state.checkNoAliases())

			tick++

		case strings.HasPrefix(op, opCommandPrefix):
			cmdName := strings.TrimPrefix(op, opCommandPrefix)
			cmd := fix.randCommand(t, prng, cmdName)
			tbRequireNoError(t, fix.world.commands.enqueue(
				context.Background(), cmd, playerSender(testutils.RandString(prng, 8))))

		case op == opRestart:
			fix.world.reset()

		case op == opSnapshotRestore:
			fix.world.reset()
			tbRequireNoError(t, fix.world.restore(context.Background()))

			fix.verifySnapshotRoundtrip(t)
		}
	}

	// Final validation after all randomized operations complete.
	tbRequireNoError(t, fix.world.state.checkWorld())
	tbRequireNoError(t, fix.world.state.checkNoAliases())

	// Verify live vs. snapshot-restored worlds stay identical across subsequent ticks & commands
	// (catches hidden aliasing or non-ECS state that round-trip encoding alone misses).
	fix.verifyLiveVsRestored(t, prng, cfg, setup, cmdNames, tick)

	// Ensure final world state remains serializable (a marshal failure panics).
	fix.world.state.encodeState()

	// fix.logWorldState(t, "after")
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
	world    *World
	storage  *memSnapshotStorage
	cmdTypes map[string]reflect.Type // command name -> concrete payload type
}

func newDSTFixture(t *testing.T, cfg dstConfig, setup DSTSetupFunc) *dstFixture {
	t.Helper()

	// Suppress world logs during DST to reduce noise.
	t.Setenv("LOG_LEVEL", "disabled")

	const dstNamespace = "dst"

	debug := false
	w, err := NewWorld(WorldOptions{
		Project:             dstNamespace,
		ShardID:             "0",
		TickRate:            1,
		SnapshotStorageType: snapshot.StorageTypeNop,
		SnapshotRate:        cfg.SnapshotRate,
		Debug:               &debug,
	})
	tbRequireNoError(t, err)

	// Register the user's components, commands, events, and systems.
	setup(w)

	// Replace NATS event handlers with local handlers that assert structural invariants.
	w.events.registerHandler(eventKindDefault, func(_ context.Context, evt eventRecord) error {
		tbAssertEqual(t, eventKindDefault, evt.kind, "nats: received non-default event kind")
		tbAssertNotNil(t, evt.payload, "nats: received nil payload")

		return nil
	})
	w.events.registerHandler(eventKindInterShardCommand, func(_ context.Context, evt eventRecord) error {
		tbAssertEqual(t, eventKindInterShardCommand, evt.kind, "nats: received wrong event kind")
		isc, ok := evt.payload.(encodedEventPayload)
		tbAssertTruef(t, ok, "nats: ISC payload is %T, want encodedEventPayload", evt.payload)

		if ok {
			tbAssertNotEmpty(t, isc.name, "nats: inter-shard command has empty name")
			tbAssertNotNil(t, isc.address, "nats: inter-shard command has nil address")
		}

		return nil
	})

	// Replace snapshot storage with in-memory storage, written inline rather than through the
	// background writer. DST trades tick latency for reproducibility: a seed must produce one run,
	// and an upload goroutine decides which snapshots survive latest-wins by how it interleaves
	// with the tick loop. memSnapshotStorage also asserts on t, which only this goroutine may do.
	storage := &memSnapshotStorage{t: t}

	w.snapshotWriter.Stop(context.Background())
	w.snapshotStorage = storage
	w.snapshotWriter = snapshot.NewSyncWriter(storage, w.tel.GetLogger("snapshot"))

	// Initialize ECS and run init systems under the init span, as run and reset do.
	w.state.checkAliases = true
	w.init()

	// Cache concrete payload types for random command generation.
	cmdTypes := make(map[string]reflect.Type)
	for _, name := range w.commands.names() {
		cmdTypes[name] = reflect.TypeOf(w.commands.zero(name))
	}

	return &dstFixture{
		world:    w,
		storage:  storage,
		cmdTypes: cmdTypes,
	}
}

func (f *dstFixture) logWorldState(t *testing.T, label string) { //nolint: unused // Used
	t.Helper()

	data := f.world.state.encodeState()

	var ws cardinalv1.WorldState
	if err := proto.Unmarshal(data, &ws); err != nil {
		t.Logf("world state (%s): failed to decode: %v", label, err)
		return
	}

	t.Logf("world state (%s):", label)
	t.Logf("  next_entity_id: %d", ws.GetNextId())
	t.Logf("  components:     %v", ws.GetComponents())
	t.Logf("  entities:       %d", len(ws.GetEntities()))
}

func (f *dstFixture) randCommand(t *testing.T, rng *rand.Rand, name string) *iscv1.Command {
	t.Helper()

	val := reflect.New(f.cmdTypes[name]).Elem()
	fillRandom(rng, val, f.world.state.liveEntityIDs()) // Recursive so not inlined

	payload, err := serializeValue(val.Interface())
	tbRequireNoError(t, err)

	return &iscv1.Command{
		Name:    name,
		Address: f.world.address,
		Payload: payload,
	}
}

func (f *dstFixture) enqueueCommand(cmd any) error {
	name, err := valueName(cmd)
	if err != nil {
		return err
	}

	payload, err := serializeValue(cmd)
	if err != nil {
		return err
	}

	return f.world.commands.enqueue(context.Background(), &iscv1.Command{
		Name:    name,
		Address: f.world.address,
		Payload: payload,
	}, playerSender("dst-pretest"))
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
	restored, err := f.world.state.toProto()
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
	t *testing.T, prng *rand.Rand, cfg dstConfig, setup DSTSetupFunc, cmdNames []string, nextTick int,
) {
	t.Helper()

	const steps = 3

	liveState, err := f.world.state.toProto()
	tbRequireNoError(t, err)

	clone := newDSTFixture(t, cfg, setup)
	tbRequireNoError(t, clone.world.state.fromProto(proto.CloneOf(liveState)))
	clone.world.currentTick = f.world.currentTick

	for step := range steps {
		if len(cmdNames) > 0 {
			cmdName := cmdNames[prng.IntN(len(cmdNames))]
			cmd := f.randCommand(t, prng, cmdName)
			sender := playerSender(testutils.RandString(prng, 8))

			tbRequireNoError(t, f.world.commands.enqueue(context.Background(), proto.CloneOf(cmd), sender))
			tbRequireNoError(t, clone.world.commands.enqueue(context.Background(), proto.CloneOf(cmd), sender))
		}

		ts := time.Unix(int64(nextTick+step), 0)
		f.world.Tick(ts)
		clone.world.Tick(ts)

		a, err := f.world.state.toProto()
		tbRequireNoError(t, err)

		b, err := clone.world.state.toProto()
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
func fillRandom(prng *rand.Rand, v reflect.Value, liveEntityIDs []EntityID) {
	(&filler{prng: prng, live: liveEntityIDs, onPath: map[reflect.Type]int{}}).fill(v)
}

// filler carries one fillRandom call's state. onPath counts the types being filled on the current
// path, which is how a recursive type is noticed.
type filler struct {
	prng   *rand.Rand
	live   []EntityID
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
		(t == reflect.TypeFor[uint64]() || t == reflect.TypeFor[EntityID]()) &&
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
