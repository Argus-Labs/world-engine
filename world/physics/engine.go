package physics

import (
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
)

// engine is the Box2D side of a Space: the Box2D world and what the space knows about each body
// in it. None of it is state: OnRestore builds it again from the tables.
type engine struct {
	// Configuration, fixed when the space is made.
	gravity  box2d.Vec2
	subSteps int
	workers  int

	// world is nil until the first step or restore, and after a reset or Close.
	world *box2d.World
	// bodies finds a record by entity ID. It is never ranged over.
	bodies map[world.ID]*body
	// order holds every record, in the order the sync first saw them. Removal swaps in the last.
	order []*body
	// epoch stamps the records the sync saw in the body table this step.
	epoch uint32
	// wakeAll is set while a restore builds the world: every body is built awake.
	wakeAll bool
	// sleepRequested is set when the sync put a body to sleep, which takes its island with it.
	sleepRequested bool
	// contactsDirty is set when the sync did something that can change which shapes touch
	// without Box2D reporting it: a body or a shape made or destroyed, a filter or a parameter
	// changed. While it is clear and Box2D reports no begin or end, the touching pairs are the
	// ones already in ActiveContacts, and the step does not list them again.
	contactsDirty bool

	// Scratch, reused between steps.
	live       []liveContact
	contactBuf []box2d.ContactData
	visitorBuf []box2d.ShapeID
	cast       castHit
	overlap    overlapCollector
	proxy      box2d.ShapeProxy
}

// body is what the space remembers about one entity it simulates, or refused to.
type body struct {
	entity world.ID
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
	// them is an edit the sync has to apply. def owns its slices: a table row's slices may be
	// written in place by the game.
	transform Transform2D
	velocity  Velocity2D
	def       Body2D

	// rejected is the Validate error of a record that is not live, so that it is logged once.
	rejected string
	slot     int
	seen     uint32
}

// entry is one entity's physics components as read from the tables. def may alias the table.
type entry struct {
	entity    world.ID
	transform Transform2D
	velocity  Velocity2D
	def       Body2D
}

// ensureWorld makes an empty Box2D world if there is none.
func (e *engine) ensureWorld() {
	if e.world != nil {
		return
	}

	def := box2d.DefaultWorldDef()
	def.Gravity = e.gravity
	def.WorkerCount = e.workers

	e.world = box2d.NewWorld(&def)
	e.bodies = make(map[world.ID]*body)
	e.contactsDirty = true
}

// drop destroys the Box2D world and forgets every record.
func (e *engine) drop() {
	if e.world != nil {
		e.world.Destroy()
	}

	*e = engine{gravity: e.gravity, subSteps: e.subSteps, workers: e.workers}
}

func (e *engine) track(entity world.ID) *body {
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

// remove takes an entity out of the simulation at once, if the space knows it.
func (e *engine) remove(entity world.ID) {
	if e.world == nil {
		return
	}

	if b := e.bodies[entity]; b != nil {
		e.destroyBody(b)
		e.untrack(b)
	}
}

// admit gives a record that is not live a body in Box2D, if the entity's components allow one,
// and reports whether the record became live. Either way the record remembers the values, so
// that the entity is looked at again only when they change.
func (e *engine) admit(b *body, en *entry, log *slog.Logger) bool {
	b.transform, b.velocity, b.def = en.transform, en.velocity, cloneBody(en.def)

	if err := validateEntry(en); err != nil {
		e.reject(b, err, log)
		return false
	}

	b.rejected = ""
	e.createBody(b, &b.def)

	return true
}

// reject records why a record has no body, and logs it unless it is the reason already recorded.
func (e *engine) reject(b *body, err error, log *slog.Logger) {
	msg := err.Error()
	if msg == b.rejected {
		return
	}

	b.rejected = msg
	log.Error("physics: entity is not simulated: its components are not valid",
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
// same checks in the same order, so that the step and the sync reach the same verdict in the
// same words.
func validateMotion(tr Transform2D, vel Velocity2D) error {
	if err := tr.Validate(); err != nil {
		return err
	}

	return vel.Validate()
}

// effectiveVelocity is the velocity Box2D holds for a body. A static or manual body has none,
// whatever its Velocity2D says, and a body with FixedRotation does not turn.
func effectiveVelocity(pb *Body2D, vel Velocity2D) (box2d.Vec2, float64) {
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

// createBody builds the Box2D body and shapes of a record whose values passed Validate.
//
// A body whose Awake is false is built asleep, without velocity: a request to sleep. While a
// restore builds the world every body is built awake instead, so that Box2D looks at every
// contact in the first step and finds the pairs that were touching when the snapshot was taken.
func (e *engine) createBody(b *body, pb *Body2D) {
	linear, angular := effectiveVelocity(pb, b.velocity)

	asleep := !pb.Awake && !e.wakeAll
	if asleep {
		// A body asked to sleep while it was moving sleeps where it is: a sleeping body has no
		// velocity, and setting one would wake it.
		linear, angular = box2d.Vec2{}, 0
		e.sleepRequested = true
	}

	def := box2d.DefaultBodyDef()
	def.Type = boxBodyType(pb.BodyType)
	def.Position = box2d.Vec2{X: b.transform.Position.X, Y: b.transform.Position.Y}
	def.Rotation = box2d.MakeRot(b.transform.Rotation)
	def.LinearVelocity = linear
	def.AngularVelocity = angular
	def.LinearDamping = pb.LinearDamping
	def.AngularDamping = pb.AngularDamping
	def.GravityScale = pb.GravityScale
	def.UserData = uint64(b.entity)
	def.EnableSleep = pb.SleepingAllowed
	def.MotionLocks.AngularZ = pb.FixedRotation
	def.IsAwake = !asleep
	def.IsBullet = pb.Bullet
	def.IsEnabled = pb.Active

	b.id = e.world.CreateBody(&def)
	e.contactsDirty = true
	b.live = true

	e.attachShapes(b, pb.Shapes)

	// Velocity2D is the velocity of the centre of mass: that is what Box2D reports and what the
	// step writes back. Box2D reads the velocity in a body definition as that of the body's
	// origin and carries it over to the centre of mass as the shapes are attached, which changes
	// it for a body that is turning. Set it again, so that the body moves as the table says.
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

	b.live = false
	b.id = box2d.BodyID{}
	b.shapes = b.shapes[:0]
	b.chains = b.chains[:0]
	b.sensors = 0
}

func (e *engine) attachShapes(b *body, shapes []ColliderShape) {
	b.shapes = b.shapes[:0]
	b.chains = b.chains[:0]
	b.sensors = 0

	for i := range shapes {
		sh := &shapes[i]
		b.shapes = append(b.shapes, e.attachShape(b, i, sh))

		if sh.IsSensor && !isChain(sh.ShapeType) {
			b.sensors++
		}
	}
}

// cloneBody returns a copy of pb that shares no slice with it.
func cloneBody(pb Body2D) Body2D {
	pb.Shapes = slices.Clone(pb.Shapes)
	for i := range pb.Shapes {
		pb.Shapes[i].ChainPoints = slices.Clone(pb.Shapes[i].ChainPoints)
	}

	return pb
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
	q := box2d.MakeRot(sh.LocalRotation)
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
		polygon := box2d.MakeOffsetBox(sh.HalfExtents.X, sh.HalfExtents.Y, center, box2d.MakeRot(sh.LocalRotation))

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
		points := make([]box2d.Vec2, 0, len(sh.ChainPoints))
		for _, p := range sh.ChainPoints {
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
		panic(fmt.Sprintf("physics: shape type %d passed Validate", sh.ShapeType))
	}
}

// sameFloat reports whether a and b are the same value by the bits: the same bits, or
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
