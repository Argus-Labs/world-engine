package physics

import (
	"cmp"
	"slices"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
)

// Query asks the physics world what is where. A system embeds it, or holds it as a field:
//
//	type Aim struct {
//		Physics physics2d.Query
//		...
//	}
//
// A query sees the world as the last step left it. What the game has written to the tables
// since then is not in it until the next step. The exception is the tick after the shard dropped
// the world (see the package documentation): the first query builds a new one from the tables as
// they are at that moment, with what the tick has written so far. A refused query (degenerate
// geometry, non-finite inputs, or overflowing extents/displacements) returns an empty result
// immediately without building the Box2D world. The shard also drops the world
// in the middle of a tick, when a command is rejected after its query built it, whatever the
// command wrote: the next query that tick builds it again (see the package documentation for the
// cost).
type Query struct {
	Engine     world.Res[*engine]
	Transforms world.Read[Transform2D]
	Velocities world.Read[Velocity2D]
	Bodies     world.Read[PhysicsBody2D]
	Log        world.Log
}

// QueryFilter restricts which shapes a query considers. A shape passes when its CategoryBits meet
// MaskBits, its MaskBits meet CategoryBits and, unless IncludeSensors is set, it is not a sensor.
// Group indexes play no part.
type QueryFilter struct {
	CategoryBits   uint64
	MaskBits       uint64
	IncludeSensors bool
}

// RaycastRequest is a ray from Origin to End in world space. A nil Filter means every solid
// shape.
type RaycastRequest struct {
	Origin Vec2
	End    Vec2
	Filter *QueryFilter
}

// RaycastResult is the closest hit along a ray. When Hit is false the rest is zero.
type RaycastResult struct {
	Hit    bool
	Entity world.Entity
	Shape  int
	Point  Vec2
	Normal Vec2
	// Fraction is how far along the ray the hit is, from 0 at Origin to 1 at End.
	Fraction float64
}

// AABBOverlapRequest is the axis-aligned box between Min and Max in world space. The two corners
// may be given in either order. A nil Filter means every solid shape.
type AABBOverlapRequest struct {
	Min    Vec2
	Max    Vec2
	Filter *QueryFilter
}

// OverlapHit names one shape that overlaps a query box.
type OverlapHit struct {
	Entity world.Entity
	Shape  int
}

// CircleSweepRequest moves a circle of the given radius from Start to End in world space.
// MaxFraction stops the sweep that far along; values outside (0, 1] (including zero and NaN)
// mean 1 (the whole way). A nil Filter means every solid shape.
type CircleSweepRequest struct {
	Start       Vec2
	End         Vec2
	Radius      float64
	MaxFraction float64
	Filter      *QueryFilter
}

// CircleSweepResult is the first shape a swept circle touches. When Hit is false the rest is
// zero.
type CircleSweepResult struct {
	Hit    bool
	Entity world.Entity
	Shape  int
	Point  Vec2
	Normal Vec2
	// Fraction is how far along the sweep the circle touches, as a fraction of Start to End
	// cut at MaxFraction.
	Fraction float64
}

// world returns the engine with a Box2D world in it, building one from the tables if the shard
// dropped it and no step has run since.
func (q Query) world() *engine {
	e := q.Engine.Get()
	e.ensure(tables{transforms: q.Transforms, velocities: q.Velocities, bodies: q.Bodies, log: q.Log})

	return e
}

func filterOf(f *QueryFilter) (box2d.QueryFilter, bool) {
	if f == nil {
		return box2d.QueryFilter{CategoryBits: ^uint64(0), MaskBits: ^uint64(0)}, false
	}

	return box2d.QueryFilter{CategoryBits: f.CategoryBits, MaskBits: f.MaskBits}, f.IncludeSensors
}

// castHit collects the closest hit of a ray or shape cast. It lives in the engine because Box2D
// takes its callback context as an interface value, which would put a local on the heap for
// every query.
type castHit struct {
	engine         *engine
	includeSensors bool
	result         RaycastResult
}

// castCallback keeps the closest hit. Box2D visits shapes in the order of its tree, which
// depends on how the world was built; of two shapes hit at the same fraction this keeps the one
// with the lower entity and then the lower slot, whichever it is shown first.
func castCallback(id box2d.ShapeID, point, normal box2d.Vec2, fraction float64, ctx any) float64 {
	c, ok := ctx.(*castHit)
	if !ok {
		return 0
	}

	if !c.includeSensors && c.engine.world.IsShapeSensor(id) {
		return -1
	}

	entity, shape := c.engine.shapeIdentity(id)

	best := &c.result
	if best.Hit && fraction == best.Fraction &&
		cmp.Or(cmp.Compare(entity, best.Entity), cmp.Compare(shape, best.Shape)) >= 0 {
		return best.Fraction
	}

	*best = RaycastResult{
		Hit:      true,
		Entity:   entity,
		Shape:    shape,
		Point:    Vec2{X: point.X, Y: point.Y},
		Normal:   Vec2{X: normal.X, Y: normal.Y},
		Fraction: fraction,
	}

	// Clip the cast to this hit: only something as close or closer is reported from here on.
	return fraction
}

// Raycast returns the closest shape the ray from req.Origin to req.End hits. A ray of no length,
// with non-finite endpoints, or whose End-Origin displacement overflows float64 returns an empty
// result immediately without triggering lazy Box2D world initialization.
func (q Query) Raycast(req RaycastRequest) RaycastResult {
	if !isFiniteVec(req.Origin) || !isFiniteVec(req.End) || req.Origin == req.End {
		return RaycastResult{}
	}

	translation := box2d.Vec2{X: req.End.X - req.Origin.X, Y: req.End.Y - req.Origin.Y}
	if !isFinite(translation.X) || !isFinite(translation.Y) {
		return RaycastResult{}
	}

	e := q.world()
	filter, includeSensors := filterOf(req.Filter)

	e.cast = castHit{engine: e, includeSensors: includeSensors}

	origin := box2d.Vec2{X: req.Origin.X, Y: req.Origin.Y}
	e.world.CastRay(origin, translation, filter, castCallback, &e.cast)

	result := e.cast.result
	e.cast = castHit{}

	return result
}

// CircleSweep returns the first shape a circle of req.Radius touches on its way from req.Start to
// req.End. A non-positive or non-finite radius, non-finite endpoints, a sweep of no length, or a
// scaled displacement that overflows float64 returns an empty result immediately without
// triggering lazy Box2D world initialization. MaxFraction values outside (0, 1], including NaN,
// are treated as 1.
func (q Query) CircleSweep(req CircleSweepRequest) CircleSweepResult {
	if !isFinite(req.Radius) || req.Radius <= 0 || !isFiniteVec(req.Start) || !isFiniteVec(req.End) ||
		req.Start == req.End {
		return CircleSweepResult{}
	}

	maxFraction := req.MaxFraction
	if !(maxFraction > 0 && maxFraction <= 1) {
		maxFraction = 1
	}

	translation := box2d.Vec2{
		X: (req.End.X - req.Start.X) * maxFraction,
		Y: (req.End.Y - req.Start.Y) * maxFraction,
	}
	if !isFinite(translation.X) || !isFinite(translation.Y) {
		return CircleSweepResult{}
	}

	e := q.world()
	filter, includeSensors := filterOf(req.Filter)

	e.cast = castHit{engine: e, includeSensors: includeSensors}

	// A circle is a one-point proxy with a radius.
	e.proxy.Points[0] = box2d.Vec2{X: req.Start.X, Y: req.Start.Y}
	e.proxy.Count = 1
	e.proxy.Radius = req.Radius
	e.world.CastShape(&e.proxy, translation, filter, castCallback, &e.cast)

	result := e.cast.result
	e.cast = castHit{}

	return CircleSweepResult(result)
}

// overlapCollector gathers the shapes an overlap query reports.
type overlapCollector struct {
	engine         *engine
	includeSensors bool
	hits           []OverlapHit
}

func overlapCallback(id box2d.ShapeID, ctx any) bool {
	c, ok := ctx.(*overlapCollector)
	if !ok {
		return false
	}

	if c.includeSensors || !c.engine.world.IsShapeSensor(id) {
		entity, shape := c.engine.shapeIdentity(id)
		c.hits = append(c.hits, OverlapHit{Entity: entity, Shape: shape})
	}

	return true
}

// OverlapAABB returns the shapes that overlap the box between req.Min and req.Max, each once,
// in order of entity and then shape index. The shapes themselves are tested, not their bounding
// boxes. A box of no area, with non-finite corners, or whose extent (max-min) overflows float64
// (including ±math.MaxFloat64 and ±Inf) returns an empty slice immediately without triggering
// lazy Box2D world initialization. The result is a new slice, never nil.
func (q Query) OverlapAABB(req AABBOverlapRequest) []OverlapHit {
	if !isFiniteVec(req.Min) || !isFiniteVec(req.Max) || req.Min.X == req.Max.X || req.Min.Y == req.Max.Y {
		return []OverlapHit{}
	}

	lower := box2d.Vec2{X: min(req.Min.X, req.Max.X), Y: min(req.Min.Y, req.Max.Y)}
	upper := box2d.Vec2{X: max(req.Min.X, req.Max.X), Y: max(req.Min.Y, req.Max.Y)}

	if !isFinite(upper.X-lower.X) || !isFinite(upper.Y-lower.Y) {
		return []OverlapHit{}
	}

	e := q.world()
	filter, includeSensors := filterOf(req.Filter)

	e.proxy.Points[0] = lower
	e.proxy.Points[1] = box2d.Vec2{X: upper.X, Y: lower.Y}
	e.proxy.Points[2] = upper
	e.proxy.Points[3] = box2d.Vec2{X: lower.X, Y: upper.Y}
	e.proxy.Count = 4
	e.proxy.Radius = 0

	e.overlap = overlapCollector{engine: e, includeSensors: includeSensors, hits: e.overlap.hits[:0]}

	e.world.OverlapShape(&e.proxy, filter, overlapCallback, &e.overlap)

	hits := e.overlap.hits
	e.overlap = overlapCollector{hits: hits[:0]}

	// Box2D reports shapes in the order of its tree, and a chain slot once per segment.
	slices.SortFunc(hits, func(a, b OverlapHit) int {
		return cmp.Or(cmp.Compare(a.Entity, b.Entity), cmp.Compare(a.Shape, b.Shape))
	})
	hits = slices.Compact(hits)

	out := make([]OverlapHit, len(hits))
	copy(out, hits)

	return out
}
