package physics_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/physics"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/stretchr/testify/require"
)

// The module's types on the wire. The plugin's components went to clients as JSON and into
// snapshots as MessagePack, and its tests pinned the names, the field names and a lossless round
// trip of both. Here one codec does both jobs: every registered type is a proto3 message whose
// type ID and field numbers a game's world.lock pins. These tests pin the module's side of
// that: what it registers and under which names, and that every field of every component comes
// back from the bytes as it went in.

// wireLock is the world.lock of a shard that runs the physics module alone. A game's lock holds
// these types under the same names with the same fields, so a difference here is a difference in
// every game's lock: renaming or retyping anything below makes the snapshots of a running game
// unreadable and its clients stale. Change it only together with the types, and say so.
const wireLock = `version 1
epoch 1

singleton physics2d.ActiveContacts = 1 {
  Pairs list<physics2d.ContactPair> = 1
}

struct physics2d.ColliderShape {
  ShapeType uint8 = 1
  LocalOffset physics2d.Vec2 = 2
  LocalRotation double = 3
  IsSensor bool = 4
  Radius double = 5
  HalfExtents physics2d.Vec2 = 6
  Vertices array<8,physics2d.Vec2> = 7
  VertexCount sint64 = 8
  ChainPoints list<physics2d.Vec2> = 9
  EdgeVertices array<2,physics2d.Vec2> = 10
  CapsuleCenter1 physics2d.Vec2 = 11
  CapsuleCenter2 physics2d.Vec2 = 12
  Friction double = 13
  Restitution double = 14
  Density double = 15
  CategoryBits uint64 = 16
  MaskBits uint64 = 17
  GroupIndex sint32 = 18
}

struct physics2d.ContactPair {
  EntityA entity = 1
  ShapeA sint64 = 2
  EntityB entity = 3
  ShapeB sint64 = 4
  SensorA bool = 5
  SensorB bool = 6
  FilterA physics2d.ShapeFilter = 7
  FilterB physics2d.ShapeFilter = 8
}

component physics2d.PhysicsBody2D = 2 {
  BodyType uint8 = 1
  LinearDamping double = 2
  AngularDamping double = 3
  GravityScale double = 4
  Active bool = 5
  Awake bool = 6
  SleepingAllowed bool = 7
  Bullet bool = 8
  FixedRotation bool = 9
  SleepStamp uint64 = 10
  Shapes list<physics2d.ColliderShape> = 11
}

struct physics2d.ShapeFilter {
  CategoryBits uint64 = 1
  MaskBits uint64 = 2
  GroupIndex sint32 = 3
}

public component physics2d.Transform2D = 3 {
  Position physics2d.Vec2 = 1
  Rotation double = 2
}

struct physics2d.Vec2 {
  X double = 1
  Y double = 2
}

public component physics2d.Velocity2D = 4 {
  Linear physics2d.Vec2 = 1
  Angular double = 2
}
`

// newWireShard returns a bare shard that runs the physics module with cfg, and nothing else.
func newWireShard(t testing.TB, cfg physics.Config) *world.World {
	t.Helper()

	s, err := world.NewWithOptions(world.Options{TickRate: tickRate}, physics.Module(cfg))
	require.NoError(t, err)

	return s
}

// wireCatalog binds the shard's schema to wireLock, as a host does at boot. Bind refuses a schema
// that differs from the lock in any way, so every test that asks for the catalog is also held to
// the pinned names.
func wireCatalog(t testing.TB, s *world.World) *wire.Catalog {
	t.Helper()

	catalog, err := wire.BindText(s.Schema(), wireLock)
	require.NoError(t, err, "the module's types are not the ones wireLock pins: see TestWireSchema")

	return catalog
}

// TestWireSchema pins the names the module's state is known by outside the shard, which the
// plugin pinned with TestComponentNames and TestEventNames and, through its JSON payloads, the
// field names.
//
// Two things the plugin had are gone on purpose, and the exact lists below say so: there is no
// tag component marking a singleton entity, because ActiveContacts is a real singleton, and the
// four contact notifications are signals that never leave the tick, so they have no wire name a
// client could subscribe by: a system that reads one names the Go type.
func TestWireSchema(t *testing.T) {
	t.Parallel()

	s := newWireShard(t, physics.Config{})

	var registered []string

	for _, e := range s.Schema() {
		entry := fmt.Sprintf("%s %s", e.Kind, e.Name)
		if e.Kind == world.KindComponent || e.Kind == world.KindSingleton {
			entry += " " + e.Visibility.String()
		}

		require.False(t, e.External, "%s: nothing the module registers is a host input", e.Name)

		registered = append(registered, entry)
	}

	slices.Sort(registered)
	require.Equal(t, []string{
		"component physics2d.PhysicsBody2D private",
		"component physics2d.Transform2D public",
		"component physics2d.Velocity2D public",
		"signal physics2d.ContactBegin",
		"signal physics2d.ContactEnd",
		"signal physics2d.TriggerBegin",
		"signal physics2d.TriggerEnd",
		"singleton physics2d.ActiveContacts private",
	}, registered)

	schema, err := wire.Reflect(s.Schema())
	require.NoError(t, err)

	var onWire []string
	for _, typ := range schema.Types {
		onWire = append(onWire, string(typ.Kind)+" "+typ.Name)
	}

	require.Equal(t, []string{
		"singleton physics2d.ActiveContacts",
		"struct physics2d.ColliderShape",
		"struct physics2d.ContactPair",
		"component physics2d.PhysicsBody2D",
		"struct physics2d.ShapeFilter",
		"component physics2d.Transform2D",
		"struct physics2d.Vec2",
		"component physics2d.Velocity2D",
	}, onWire, "the signals are not on the wire, and nothing else is")

	lock, err := wire.ParseLock(wireLock)
	require.NoError(t, err)

	var findings []string
	for _, f := range wire.Check(schema, lock) {
		findings = append(findings, f.String())
	}

	require.Empty(t, findings, "the module's wire schema differs from wireLock")

	wireCatalog(t, s)
}

// wireLeaves lists every leaf of v by its path, with its exact value: a float by its bits, so
// that a negative zero is not a zero, and a list by its length and elements. It is how these tests
// compare what the codec gave back with what went in without asking the codec.
func wireLeaves(v any) map[string]any {
	out := map[string]any{}
	collectLeaves(out, reflect.TypeOf(v).Name(), reflect.ValueOf(v))

	return out
}

func collectLeaves(out map[string]any, path string, v reflect.Value) {
	_, isList := immutable.SliceElem(v.Type())

	switch kind := v.Kind(); {
	case isList:
		n := int(v.MethodByName("Len").Call(nil)[0].Int())
		out[path+".len"] = n

		for i := range n {
			elem := v.MethodByName("At").Call([]reflect.Value{reflect.ValueOf(i)})[0]
			collectLeaves(out, fmt.Sprintf("%s[%d]", path, i), elem)
		}
	case kind == reflect.Struct:
		for i := range v.NumField() {
			collectLeaves(out, path+"."+v.Type().Field(i).Name, v.Field(i))
		}
	case kind == reflect.Array:
		for i := range v.Len() {
			collectLeaves(out, fmt.Sprintf("%s[%d]", path, i), v.Index(i))
		}
	case kind == reflect.Float64:
		out[path] = math.Float64bits(v.Float())
	default:
		out[path] = v.Interface()
	}
}

// wireRoundTrip encodes v, decodes the bytes over a value that held something else, and requires
// what comes back to be v in every leaf. It returns the decoded value.
func wireRoundTrip[T any](t testing.TB, catalog *wire.Catalog, v, other T, what string) T {
	t.Helper()

	codec, err := wire.CodecFor[T](catalog)
	require.NoError(t, err)

	raw := codec.Append(nil, &v)
	got := other
	require.NoError(t, codec.Decode(raw, &got), "wire decodes: %s", what)
	require.Equal(t, wireLeaves(v), wireLeaves(got), "wire round trip is lossless: %s", what)
	require.True(t, codec.Equal(&v, &got), "the codec calls the round trip equal: %s", what)
	require.Equal(t, raw, codec.Append(nil, &got), "the decoded value encodes to the same bytes: %s", what)

	return got
}

// wireEveryShape returns a shape with every field set to a value of its own. It is not a shape
// Validate would pass: the codec carries fields, whatever they mean.
func wireEveryShape(n float64) physics.ColliderShape {
	shape := physics.ColliderShape{
		ShapeType:      physics.ShapeTypeStaticChainLoop,
		LocalOffset:    vec(n+0.25, -n-0.5),
		LocalRotation:  -n - 0.75,
		IsSensor:       true,
		Radius:         n + 1.5,
		HalfExtents:    vec(n+2.5, n+3.5),
		VertexCount:    8,
		ChainPoints:    world.ListOf(vec(n, -1), vec(-2, n), vec(n+3, 4), vec(5, -n-6), vec(-7, -8)),
		EdgeVertices:   [2]physics.Vec2{vec(n+9, -10), vec(-11, n+12)},
		CapsuleCenter1: vec(-n-13, 14),
		CapsuleCenter2: vec(15, -n-16),
		Friction:       n + 0.3,
		Restitution:    n + 0.7,
		Density:        n + 4.5,
		CategoryBits:   1<<63 | uint64(n+1),
		MaskBits:       math.MaxUint64 - uint64(n),
		GroupIndex:     math.MinInt32 + int32(n),
	}

	for i := range shape.Vertices {
		shape.Vertices[i] = vec(n+float64(i)+17.5, -n-float64(i)-18.5)
	}

	return shape
}

// wireEveryBody returns a body with every field of the component and of two shapes set.
func wireEveryBody() physics.PhysicsBody2D {
	return physics.PhysicsBody2D{
		BodyType:        physics.BodyTypeManual,
		LinearDamping:   0.35,
		AngularDamping:  0.65,
		GravityScale:    -2.5,
		Active:          true,
		Awake:           true,
		SleepingAllowed: true,
		Bullet:          true,
		FixedRotation:   true,
		SleepStamp:      1<<63 | 0x1234_5678_9ABC,
		Shapes:          world.ListOf(wireEveryShape(1), wireEveryShape(2)),
	}
}

// TestWireRoundTrip is the lossless round trip the plugin checked through MessagePack and JSON
// (TestDefaults, TestUnmarshalPhysicsBody2D_ExplicitFalsePreserved and _FullPayload,
// TestPhysicsBody2D_ChainPointsJSONRoundTrips, and every body of TestExhaustiveBodyMatrix and
// TestRandomScenes), through the codec that now writes both snapshots and what clients receive.
func TestWireRoundTrip(t *testing.T) {
	t.Parallel()

	catalog := wireCatalog(t, newWireShard(t, physics.Config{}))

	for _, tc := range []struct {
		name  string
		check func(*testing.T, *wire.Catalog)
	}{
		{"every_field", wireEveryField},
		{"constructor_defaults", wireConstructorDefaults},
		{"false_and_zero_survive", wireFalseAndZeroSurvive},
		{"full_payload", wireFullPayload},
		{"chain_points", wireChainPoints},
		{"pose_and_contacts", wirePoseAndContacts},
		{"body_matrix", wireBodyMatrix},
		{"random_scenes", wireRandomScenes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.check(t, catalog)
		})
	}
}

func wireEveryField(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	busy := wireEveryBody()

	// A field added to PhysicsBody2D or ColliderShape fails here until wireEveryBody sets it, so
	// the round trip below always covers every field there is.
	for path, leaf := range wireLeaves(busy) {
		require.False(t, reflect.ValueOf(leaf).IsZero(), "%s is not set: the round trip would not cover it", path)
	}

	got := wireRoundTrip(t, catalog, busy, physics.PhysicsBody2D{}, "every field")
	require.Equal(t, uint64(1<<63|0x1234_5678_9ABC), got.SleepStamp)
	require.Equal(t, int32(math.MinInt32+2), got.Shapes.At(1).GroupIndex)
	require.Equal(t, uint64(1<<63|2), got.Shapes.At(0).CategoryBits)
	require.Equal(t, vec(5, -7), got.Shapes.At(0).ChainPoints.At(3))
	require.Equal(t, vec(26.5, -27.5), got.Shapes.At(1).Vertices[7])
}

func wireConstructorDefaults(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	got := wireRoundTrip(t, catalog, body(physics.BodyTypeDynamic, circle(0.5)), wireEveryBody(), "defaults")
	require.Equal(t, physics.BodyTypeDynamic, got.BodyType)
	require.True(t, got.Active)
	require.True(t, got.Awake)
	require.True(t, got.SleepingAllowed)
	require.False(t, got.Bullet)
	require.False(t, got.FixedRotation)
	require.Zero(t, got.LinearDamping)
	require.Zero(t, got.AngularDamping)
	require.Zero(t, got.SleepStamp)
	require.InDelta(t, 1.0, got.GravityScale, 0)
	require.Equal(t, 1, got.Shapes.Len())
	require.Equal(t, wireLeaves(circle(0.5)), wireLeaves(got.Shapes.At(0)))
}

// The plugin's JSON form filled Active, Awake, SleepingAllowed and GravityScale in when a payload
// left them out. This codec has no defaults: a zero field is not written at all, and a field that
// is absent decodes as zero, over whatever the destination held. So an explicit false or zero
// survives, and a body built as a bare literal stays the inactive body it is.
func wireFalseAndZeroSurvive(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	explicit := body(physics.BodyTypeDynamic, circle(0.5))
	explicit.Active = false
	explicit.Awake = false
	explicit.SleepingAllowed = false
	explicit.GravityScale = 0

	got := wireRoundTrip(t, catalog, explicit, wireEveryBody(), "explicit false and zero")
	require.False(t, got.Active)
	require.False(t, got.Awake)
	require.False(t, got.SleepingAllowed)
	require.Zero(t, got.GravityScale)
	require.False(t, got.Bullet, "the destination's flags do not show through")
	require.False(t, got.FixedRotation)
	require.Zero(t, got.SleepStamp)

	literal := physics.PhysicsBody2D{BodyType: physics.BodyTypeDynamic, Shapes: world.ListOf(circle(0.5))}
	require.Equal(t, wireLeaves(explicit), wireLeaves(literal), "a bare literal is that same body")

	codec, err := wire.CodecFor[physics.PhysicsBody2D](catalog)
	require.NoError(t, err)

	empty := wireEveryBody()
	require.NoError(t, codec.Decode(nil, &empty))
	require.Equal(t, wireLeaves(physics.PhysicsBody2D{}), wireLeaves(empty), "no bytes decode as the zero body")
}

func wireFullPayload(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	kinematic := body(physics.BodyTypeKinematic,
		withFilter(withDensity(withFriction(circle(1), 0.5), 2), 1, 65535, 0))
	kinematic.LinearDamping = 0.5
	kinematic.AngularDamping = 0.3
	kinematic.GravityScale = 2
	kinematic.SleepingAllowed = false
	kinematic.Bullet = true
	kinematic.FixedRotation = true

	got := wireRoundTrip(t, catalog, kinematic, physics.PhysicsBody2D{}, "full payload")
	require.Equal(t, physics.BodyTypeKinematic, got.BodyType)
	require.InDelta(t, 0.5, got.LinearDamping, 0)
	require.InDelta(t, 0.3, got.AngularDamping, 0)
	require.InDelta(t, 2.0, got.GravityScale, 0)
	require.True(t, got.Active)
	require.True(t, got.Awake)
	require.False(t, got.SleepingAllowed)
	require.True(t, got.Bullet)
	require.True(t, got.FixedRotation)
	require.Equal(t, 1, got.Shapes.Len())
	require.InDelta(t, 2.0, got.Shapes.At(0).Density, 0)
	require.Equal(t, uint64(65535), got.Shapes.At(0).MaskBits)

	// The body the plugin's TestDefaults sent through MessagePack.
	original := body(physics.BodyTypeKinematic,
		withFilter(withRestitution(withFriction(circle(1.25), 0.7), 0.4), 0x0F, 0xF0, -3))
	original.Bullet = true
	original.FixedRotation = true
	original.Active = false
	original.SleepingAllowed = false
	original.LinearDamping = 0.25
	original.AngularDamping = 0.5
	original.GravityScale = 2.5

	got = wireRoundTrip(t, catalog, original, wireEveryBody(), "the body of TestDefaults")
	require.Equal(t, int32(-3), got.Shapes.At(0).GroupIndex)
	require.False(t, got.Active)
}

func wireChainPoints(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	terrain := physics.PhysicsBody2D{
		BodyType: physics.BodyTypeStatic,
		Shapes: world.ListOf(physics.ColliderShape{
			ShapeType:   physics.ShapeTypeStaticChain,
			ChainPoints: world.ListOf(vec(0, 0), vec(1, 0), vec(2, 1)),
		}),
	}

	got := wireRoundTrip(t, catalog, terrain, wireEveryBody(), "chain points")
	require.Equal(t, 1, got.Shapes.Len())

	shape := got.Shapes.At(0)
	require.Equal(t, physics.ShapeTypeStaticChain, shape.ShapeType)
	require.Equal(t, []physics.Vec2{vec(0, 0), vec(1, 0), vec(2, 1)}, slices.Collect(shape.ChainPoints.Values()))
}

func wirePoseAndContacts(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	// A rotation of negative zero is a different state from zero: the digest tells them apart, so
	// a snapshot has to.
	pose := physics.Transform2D{Position: vec(-1234.5, 0.001953125), Rotation: math.Copysign(0, -1)}
	got := wireRoundTrip(t, catalog, pose, physics.Transform2D{Position: vec(1, 1), Rotation: 1}, "transform")
	require.True(t, math.Signbit(got.Rotation))

	wireRoundTrip(t, catalog, physics.Transform2D{Position: vec(1e-300, -5e4), Rotation: -math.Pi},
		physics.Transform2D{}, "transform at the limits")
	wireRoundTrip(t, catalog, physics.Velocity2D{Linear: vec(-399.5, 1e-12), Angular: -7.25},
		physics.Velocity2D{Linear: vec(1, 1), Angular: 1}, "velocity")

	filter := physics.ShapeFilter{CategoryBits: 1 << 63, MaskBits: math.MaxUint64, GroupIndex: -9}
	contacts := physics.ActiveContacts{Pairs: world.ListOf(
		physics.ContactPair{EntityA: 1, ShapeA: 2, EntityB: 1<<32 | 7, ShapeB: 3, SensorB: true, FilterA: filter},
		physics.ContactPair{EntityA: 1<<40 | 5, EntityB: 9, ShapeB: 1, SensorA: true, FilterB: filter},
	)}

	back := wireRoundTrip(t, catalog, contacts, physics.ActiveContacts{}, "active contacts")
	require.Equal(t, contacts.Pairs.At(0), back.Pairs.At(0))
	require.Equal(t, contacts.Pairs.At(1), back.Pairs.At(1))
	require.Zero(t, wireRoundTrip(t, catalog, physics.ActiveContacts{}, contacts, "no contacts").Pairs.Len())
}

// The plugin sent every body of its exhaustive matrix and of its random scenes through MessagePack
// before it spawned it. TestExhaustiveBodyMatrix and TestRandomScenes here simulate the same
// bodies; the next two send them through the codec.
func wireBodyMatrix(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	combos := allMatrixCombos()
	require.Len(t, combos, 4*7*32)

	for _, m := range combos {
		wireRoundTrip(t, catalog, m.body(), wireEveryBody(), m.label())
	}
}

func wireRandomScenes(t *testing.T, catalog *wire.Catalog) {
	t.Helper()

	for _, seed := range randomSceneSeedList(t) {
		specs := genScene(rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), randomSceneBodies)
		require.Len(t, specs, randomSceneBodies)

		for _, s := range specs {
			what := fmt.Sprintf("%s of scene %016x (reproduce with %s)", s.label, seed, sceneSeedEnv)
			wireRoundTrip(t, catalog, s.pb, wireEveryBody(), what)
			wireRoundTrip(t, catalog, physics.Transform2D{Position: vec(s.x, s.y)}, physics.Transform2D{}, what)
			wireRoundTrip(t, catalog, physics.Velocity2D{Linear: vec(s.vx, s.vy)}, physics.Velocity2D{}, what)
		}
	}
}
