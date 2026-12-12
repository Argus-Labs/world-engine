package physics2d

import (
	"cmp"
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
)

// defaultSubSteps is the number of solver sub-steps per tick when Config.SubSteps is not set.
const defaultSubSteps = 4

// engine is the module's derived resource: a Box2D world built from the tables, and what the
// module knows about each body in it. None of it is state. Invalidate drops all of it, and the
// next system to need it builds a new world from the tables alone.
type engine struct {
	// Configuration, fixed when the shard is built.
	gravity  box2d.Vec2
	subSteps int
	workers  int

	// world is nil from an Invalidate until the next rebuild.
	world *box2d.World
	// builds counts the worlds ensure has built since the shard was built. Invalidate keeps it.
	// Only the tests read it.
	builds int
	// bodies finds a record by entity. It is never ranged over.
	bodies map[cardinal.Entity]*body
	// order holds every record. A rebuild fills it in entity order; the sync appends to it in the
	// row order of the body table and removes by swapping in the last.
	order []*body
	// epoch stamps the records the sync saw in the body table this tick.
	epoch uint32
	// fresh is set by a rebuild and cleared by the step that follows it.
	fresh bool
	// sleepRequested is set when the sync put a body to sleep, which takes its island with it.
	sleepRequested bool

	// carried holds, in pair order, the touching pairs of solid shapes Box2D is not looking at:
	// see carry.go. It is empty except between a rebuild and the waking of what the rebuild found
	// asleep.
	carried []ContactPair
	// contactsDirty is set when the sync did something that can change which shapes touch
	// without Box2D reporting it: a body or a shape made or destroyed, a filter or a parameter
	// changed. While it is clear and Box2D reports no begin or end, the touching pairs are the
	// ones already in the tables, and the step does not list them again.
	contactsDirty bool
	// touched is set when something happened that can wake a body of a carried pair.
	touched bool
	// disturbed lists the records whose disturbed flag is set, so that it can be cleared.
	disturbed []*body

	// Scratch, reused between ticks.
	entries    []entry
	live       []liveContact
	next       []ContactPair
	contactBuf []box2d.ContactData
	visitorBuf []box2d.ShapeID
	cast       castHit
	overlap    overlapCollector
	proxy      box2d.ShapeProxy
}

// body is what the module remembers about one entity it simulates, or refused to.
type body struct {
	entity cardinal.Entity
	// live is set when the entity has a body in Box2D. A record that is not live is an entity
	// whose components failed Validate: it stays out of the simulation until they change.
	live bool
	id   box2d.BodyID
	// shapes is indexed by collider slot. A chain slot holds the null id: its segments belong to
	// the entry of chains.
	shapes  []box2d.ShapeID
	chains  []box2d.ChainID
	sensors int

	// The component values Box2D was last given or last gave. A table value that differs from
	// them is an edit the sync has to apply.
	transform Transform2D
	velocity  Velocity2D
	def       PhysicsBody2D

	// rejected is the Validate error of a record that is not live, so that it is logged once.
	rejected string
	slot     int
	seen     uint32

	// carried is set while the body is in a carried pair, and disturbed when the sync did
	// something to it this tick that makes Box2D wake what touches it: see carry.go.
	carried   bool
	disturbed bool
}

// entry is one entity's physics components as read from the tables.
type entry struct {
	entity    cardinal.Entity
	transform Transform2D
	velocity  Velocity2D
	def       PhysicsBody2D
}

// tables is the read access a rebuild needs.
type tables struct {
	transforms cardinal.Read[Transform2D]
	velocities cardinal.Read[Velocity2D]
	bodies     cardinal.Read[PhysicsBody2D]
	log        cardinal.Log
}

func newEngine(cfg Config) *engine {
	subSteps := cfg.SubSteps
	if subSteps <= 0 {
		subSteps = defaultSubSteps
	}

	return &engine{
		gravity:  box2d.Vec2{X: cfg.Gravity.X, Y: cfg.Gravity.Y},
		subSteps: subSteps,
		workers:  min(max(cfg.Workers, 0), box2d.MaxWorkers),
	}
}

// Invalidate implements cardinal.Derived: it drops the Box2D world and everything known about it.
func (e *engine) Invalidate() {
	if e.world != nil {
		e.world.Destroy()
	}

	*e = engine{gravity: e.gravity, subSteps: e.subSteps, workers: e.workers, builds: e.builds}
}

// Built implements cardinal.Derived: it reports whether there is a Box2D world.
func (e *engine) Built() bool {
	return e.world != nil
}

// ensure builds the world if there is none, and reports whether it did.
//
// The rebuild is a function of the tables and nothing else. It creates the bodies in entity
// order, each with its shapes in slot order, in a world that has never held anything: Box2D hands
// out ids and array slots in the order it is asked, and what it computes afterwards depends on
// them.
func (e *engine) ensure(t tables) bool {
	if e.world != nil {
		return false
	}

	def := box2d.DefaultWorldDef()
	def.Gravity = e.gravity
	def.WorkerCount = e.workers
	e.world = box2d.NewWorld(&def)
	e.builds++
	e.bodies = make(map[cardinal.Entity]*body, t.bodies.Len())
	e.fresh = true
	e.contactsDirty = true

	entries := e.entries[:0]

	for entity, pb := range t.bodies.All() {
		if en, ok := readEntry(t, entity, pb); ok {
			entries = append(entries, en)
		}
	}

	slices.SortFunc(entries, func(a, b entry) int { return cmp.Compare(a.entity, b.entity) })

	for i := range entries {
		e.admit(e.track(entries[i].entity), &entries[i], t.log)
	}

	clear(entries)
	e.entries = entries[:0]

	return true
}

// readEntry reads the three components of an entity that has a body row. An entity missing
// either of the other two is not simulated.
func readEntry(t tables, entity cardinal.Entity, pb PhysicsBody2D) (entry, bool) {
	tr, ok := t.transforms.Get(entity)
	if !ok {
		return entry{}, false
	}

	vel, ok := t.velocities.Get(entity)
	if !ok {
		return entry{}, false
	}

	return entry{entity: entity, transform: tr, velocity: vel, def: pb}, true
}

func (e *engine) track(entity cardinal.Entity) *body {
	b := &body{entity: entity, slot: len(e.order), seen: e.epoch}
	e.bodies[entity] = b
	e.order = append(e.order, b)

	return b
}

func (e *engine) untrack(b *body) {
	last := len(e.order) - 1
	moved := e.order[last]
	e.order[b.slot] = moved
	moved.slot = b.slot
	e.order[last] = nil
	e.order = e.order[:last]

	delete(e.bodies, b.entity)
}

// admit gives a record that is not live a body in Box2D, if the entity's components allow one.
// Either way the record remembers the values, so that the entity is looked at again only when
// they change.
func (e *engine) admit(b *body, en *entry, log cardinal.Log) {
	b.transform, b.velocity, b.def = en.transform, en.velocity, en.def

	if err := validateEntry(en); err != nil {
		e.reject(b, err, log)
		return
	}

	b.rejected = ""
	e.createBody(b, en)
}

// reject records why a record has no body, and logs it unless it is the reason already recorded.
func (e *engine) reject(b *body, err error, log cardinal.Log) {
	msg := err.Error()
	if msg == b.rejected {
		return
	}

	b.rejected = msg
	log.Error("physics2d: entity is not simulated: its components are not valid",
		slog.Uint64("entity", uint64(b.entity)), slog.String("error", msg))
}

func validateEntry(en *entry) error {
	if err := en.transform.Validate(); err != nil {
		return err
	}

	if err := en.velocity.Validate(); err != nil {
		return err
	}

	return en.def.Validate()
}

// validateMotion is validateEntry for a pose and velocity the step is about to write back: the
// same checks in the same order, so that the step and a rebuild reach the same verdict in the
// same words.
func validateMotion(tr Transform2D, vel Velocity2D) error {
	if err := tr.Validate(); err != nil {
		return err
	}

	return vel.Validate()
}

// effectiveVelocity is the velocity Box2D holds for a body. A static or manual body has none,
// whatever its Velocity2D says, and a body with FixedRotation does not turn.
func effectiveVelocity(pb *PhysicsBody2D, vel Velocity2D) (box2d.Vec2, float64) {
	if pb.BodyType == BodyTypeStatic || pb.BodyType == BodyTypeManual {
		return box2d.Vec2{}, 0
	}

	angular := vel.Angular
	if pb.FixedRotation {
		angular = 0
	}

	return box2d.Vec2{X: vel.Linear.X, Y: vel.Linear.Y}, angular
}

func boxBodyType(t BodyType) box2d.BodyType {
	switch t {
	case BodyTypeDynamic:
		return box2d.DynamicBody
	case BodyTypeKinematic, BodyTypeManual:
		return box2d.KinematicBody
	case BodyTypeStatic:
		return box2d.StaticBody
	default:
		return box2d.StaticBody
	}
}

// makeRot converts an angle to a Box2D rotation, and angleOf converts back. Both go through
// detmath, which is accurate to the last bit or two, so that an angle read out of Box2D and put
// back gives the rotation it came from to within rounding. Box2D's own conversions are fast
// approximations good to three digits: through them, every rebuild would turn every body a little.
func makeRot(angle float64) box2d.Rot {
	sin, cos := detmath.Sincos(angle)

	return box2d.Rot{C: cos, S: sin}
}

func angleOf(q box2d.Rot) float64 {
	return detmath.Atan2(q.S, q.C)
}

// builtAsleep decides whether a body is built asleep, from the tables alone, and reports whether
// the body was edited since the step recorded it as asleep.
//
// A body with no stamp is built as its Awake flag says: asleep is a request to sleep, whatever
// its velocity. A body with a stamp was asleep after the last step. It is built asleep if it is
// still what was stamped and has been given no velocity; otherwise it was edited, and an edit
// wakes a sleeping body.
func builtAsleep(en *entry, linear box2d.Vec2, angular float64) (bool, bool) {
	pb := &en.def
	if pb.SleepStamp == 0 {
		return !pb.Awake, false
	}

	asleep := !pb.Awake && linear == (box2d.Vec2{}) && angular == 0 &&
		pb.SleepStamp == sleepStamp(en.transform, pb)

	return asleep, !asleep
}

// createBody builds the Box2D body and shapes of a validated entry.
func (e *engine) createBody(b *body, en *entry) {
	pb := &en.def
	linear, angular := effectiveVelocity(pb, en.velocity)

	asleep, edited := builtAsleep(en, linear, angular)
	if asleep {
		// A body asked to sleep while it was moving sleeps where it is: a sleeping body has no
		// velocity, and setting one would wake it.
		linear, angular = box2d.Vec2{}, 0
	}

	def := box2d.DefaultBodyDef()
	def.Type = boxBodyType(pb.BodyType)
	def.Position = box2d.Vec2{X: en.transform.Position.X, Y: en.transform.Position.Y}
	def.Rotation = makeRot(en.transform.Rotation)
	def.LinearVelocity = linear
	def.AngularVelocity = angular
	def.LinearDamping = pb.LinearDamping
	def.AngularDamping = pb.AngularDamping
	def.GravityScale = pb.GravityScale
	def.UserData = uint64(en.entity)
	def.EnableSleep = pb.SleepingAllowed
	def.MotionLocks.AngularZ = pb.FixedRotation
	def.IsAwake = !asleep

	switch {
	case asleep && pb.SleepStamp == 0:
		// Asked to sleep and not yet recorded as asleep: the step has a stamp to write, and a
		// velocity to take out of the table.
		e.sleepRequested = true
	case edited && pb.BodyType == BodyTypeStatic:
		// A static body does not wake to have its old stamp cleared.
		e.sleepRequested = true
	}

	def.IsBullet = pb.Bullet
	def.IsEnabled = pb.Active

	b.id = e.world.CreateBody(&def)
	e.contactsDirty = true
	b.live = true

	if edited {
		e.disturb(b)
	}

	e.attachShapes(b, pb.Shapes)

	// Velocity2D is the velocity of the centre of mass: that is what Box2D reports and what the
	// step writes back. Box2D reads the velocity in a body definition as that of the body's
	// origin and carries it over to the centre of mass as the shapes are attached, which changes
	// it for a body that is turning. Set it again, so that a rebuilt body moves as the table says.
	if angular != 0 {
		e.world.SetBodyLinearVelocity(b.id, linear)
	}
}

// destroyBody removes a record's body from Box2D, which wakes what was touching it.
func (e *engine) destroyBody(b *body) {
	if !b.live {
		return
	}

	e.world.DestroyBody(b.id)
	e.contactsDirty = true
	e.touched = e.touched || b.carried

	b.live = false
	b.id = box2d.BodyID{}
	b.shapes = b.shapes[:0]
	b.chains = b.chains[:0]
	b.sensors = 0
}

func (e *engine) attachShapes(b *body, shapes cardinal.List[ColliderShape]) {
	b.shapes = b.shapes[:0]
	b.chains = b.chains[:0]
	b.sensors = 0

	for i, sh := range shapes.All() {
		b.shapes = append(b.shapes, e.attachShape(b, i, &sh))

		if sh.IsSensor && !isChain(sh.ShapeType) {
			b.sensors++
		}
	}
}

func isChain(t ShapeType) bool {
	return t == ShapeTypeStaticChain || t == ShapeTypeStaticChainLoop
}

func shapeDef(slot int, sh *ColliderShape) box2d.ShapeDef {
	def := box2d.DefaultShapeDef()
	def.UserData = uint64(slot) //nolint:gosec // G115: a collider slot index is not negative.
	def.Material.Friction = sh.Friction
	def.Material.Restitution = sh.Restitution
	def.Density = sh.Density
	def.IsSensor = sh.IsSensor
	// A sensor reports a visitor only if both have sensor events on, and a contact only if one of
	// the two has contact events on. Every shape has both.
	def.EnableSensorEvents = true
	def.EnableContactEvents = true
	def.Filter = boxFilter(sh)

	return def
}

func boxFilter(sh *ColliderShape) box2d.Filter {
	return box2d.Filter{CategoryBits: sh.CategoryBits, MaskBits: sh.MaskBits, GroupIndex: int(sh.GroupIndex)}
}

// toBody maps a point of a shape's own frame into the body's frame.
func toBody(p Vec2, sh *ColliderShape) box2d.Vec2 {
	q := makeRot(sh.LocalRotation)
	v := box2d.RotateVector(q, box2d.Vec2{X: p.X, Y: p.Y})

	return box2d.Vec2{X: v.X + sh.LocalOffset.X, Y: v.Y + sh.LocalOffset.Y}
}

// polygonHull is the convex hull of a polygon shape's vertices in the body's frame. Its Count is
// zero when the points do not span a polygon.
func polygonHull(sh ColliderShape) box2d.Hull {
	src := sh.PolygonVertices()

	var points [MaxPolygonVertices]box2d.Vec2
	for i := range src {
		points[i] = toBody(src[i], &sh)
	}

	return box2d.ComputeHull(points[:len(src)])
}

// capsuleOf is the Box2D capsule of a capsule shape, in the body's frame.
func capsuleOf(sh *ColliderShape) box2d.Capsule {
	return box2d.Capsule{
		Center1: toBody(sh.CapsuleCenter1, sh),
		Center2: toBody(sh.CapsuleCenter2, sh),
		Radius:  sh.Radius,
	}
}

// segmentOf is the Box2D segment of an edge shape, in the body's frame.
func segmentOf(sh *ColliderShape) box2d.Segment {
	return box2d.Segment{Point1: toBody(sh.EdgeVertices[0], sh), Point2: toBody(sh.EdgeVertices[1], sh)}
}

// attachShape builds the Box2D shape of one validated collider slot and returns its id, or the
// null id for a chain.
func (e *engine) attachShape(b *body, slot int, sh *ColliderShape) box2d.ShapeID {
	switch sh.ShapeType {
	case ShapeTypeCircle:
		def := shapeDef(slot, sh)
		circle := box2d.Circle{Center: box2d.Vec2{X: sh.LocalOffset.X, Y: sh.LocalOffset.Y}, Radius: sh.Radius}

		return e.world.CreateCircleShape(b.id, &def, &circle)
	case ShapeTypeBox:
		def := shapeDef(slot, sh)
		center := box2d.Vec2{X: sh.LocalOffset.X, Y: sh.LocalOffset.Y}
		polygon := box2d.MakeOffsetBox(sh.HalfExtents.X, sh.HalfExtents.Y, center, makeRot(sh.LocalRotation))

		return e.world.CreatePolygonShape(b.id, &def, &polygon)
	case ShapeTypeConvexPolygon:
		def := shapeDef(slot, sh)
		hull := polygonHull(*sh)
		polygon := box2d.MakePolygon(&hull, 0)

		return e.world.CreatePolygonShape(b.id, &def, &polygon)
	case ShapeTypeEdge:
		def := shapeDef(slot, sh)
		segment := segmentOf(sh)

		return e.world.CreateSegmentShape(b.id, &def, &segment)
	case ShapeTypeCapsule:
		def := shapeDef(slot, sh)
		capsule := capsuleOf(sh)

		return e.world.CreateCapsuleShape(b.id, &def, &capsule)
	case ShapeTypeStaticChain, ShapeTypeStaticChainLoop:
		points := make([]box2d.Vec2, 0, sh.ChainPoints.Len())
		for p := range sh.ChainPoints.Values() {
			points = append(points, toBody(p, sh))
		}

		material := box2d.DefaultSurfaceMaterial()
		material.Friction = sh.Friction
		material.Restitution = sh.Restitution

		def := box2d.DefaultChainDef()
		def.UserData = uint64(slot) //nolint:gosec // G115: a collider slot index is not negative.
		def.Points = points
		def.IsLoop = sh.ShapeType == ShapeTypeStaticChainLoop
		// Box2D leaves a chain out of sensor queries unless asked. It has no contact events
		// switch, and turns them off on the segments: a contact with one is still reported,
		// because the other shape, never a chain, has them on.
		def.EnableSensorEvents = true
		def.Materials = []box2d.SurfaceMaterial{material}
		def.Filter = boxFilter(sh)

		b.chains = append(b.chains, e.world.CreateChain(b.id, &def))

		return box2d.ShapeID{}
	default:
		panic(fmt.Sprintf("physics2d: shape type %d passed Validate", sh.ShapeType))
	}
}

// sameFloat reports whether a and b are the same value by the shard's rule: the same bits, or
// both not a number.
func sameFloat(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b) || (math.IsNaN(a) && math.IsNaN(b))
}

func sameVec(a, b Vec2) bool { return sameFloat(a.X, b.X) && sameFloat(a.Y, b.Y) }

func sameTransform(a, b Transform2D) bool {
	return sameVec(a.Position, b.Position) && sameFloat(a.Rotation, b.Rotation)
}

func sameVelocity(a, b Velocity2D) bool {
	return sameVec(a.Linear, b.Linear) && sameFloat(a.Angular, b.Angular)
}
