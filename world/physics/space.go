package physics

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/box2d"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/bag"
	"github.com/argus-labs/world-engine/world/msgpack"
)

// ErrCorruptSnapshot reports malformed bytes passed to [Space.Decode].
var ErrCorruptSnapshot = errors.New("physics: corrupt snapshot")

// The table names a Space registers on its [bag.Bag].
const (
	TransformName = "physics.Transform2D"
	VelocityName  = "physics.Velocity2D"
	BodyName      = "physics.Body2D"
)

// defaultSubSteps is the number of solver sub-steps per step when WithSubSteps is not given.
const defaultSubSteps = 4

// Space is a 2D physics simulation driven from three [bag.Table] stores. A game makes one in its
// factory, keeps it in a field, and calls Step once a tick from its Update:
//
//	func NewMatch(reg *world.Registry) *Match {
//		b := bag.New(reg)
//		return &Match{
//			Bag:     b,
//			Physics: physics.NewSpace(reg, b, physics.WithGravity(physics.Vec2{Y: -10})),
//		}
//	}
//
//	func (m *Match) Update(ctx *world.Context) {
//		m.Steer(ctx)
//		contacts := m.Physics.Step(ctx)
//		m.Damage(ctx, contacts)
//	}
//
// An entity is simulated while it has a row in all three tables and they pass Validate. The
// tables are the whole truth: the Box2D world behind them is rebuilt from them when a snapshot is
// restored, and dropped when the run is reset.
type Space struct {
	// Transforms holds the pose of every body.
	Transforms bag.Table[Transform2D]
	// Velocities holds the velocity of every body.
	Velocities bag.Table[Velocity2D]
	// Bodies holds the parameters and shapes of every body.
	Bodies bag.Table[Body2D]

	bag     *bag.Bag
	ownsBag bool

	publicTransforms    world.SyncMap[world.ID, Transform2D]
	hasPublicTransforms bool

	contacts      []ContactPair
	contactsCoder *msgpack.Coder
	eng           engine
	out           Contacts
	moved         []movedBody
	movedSorted   bool
	cleanup       runtime.Cleanup
}

// Option configures a [Space].
type Option func(*spaceConfig)

type spaceConfig struct {
	gravity             Vec2
	subSteps            int
	workers             int
	publicTransforms    world.SyncMap[world.ID, Transform2D]
	hasPublicTransforms bool
}

// WithGravity sets the gravity, in metres per second squared. The default, zero, suits a top-down
// game. Both components must be finite.
func WithGravity(g Vec2) Option {
	return func(c *spaceConfig) { c.gravity = g }
}

// WithSubSteps sets the number of solver sub-steps per step. Zero or less means 4.
func WithSubSteps(n int) Option {
	return func(c *spaceConfig) { c.subSteps = n }
}

// WithWorkers sets the number of goroutines Box2D may use for a step. Zero or one steps on the
// calling goroutine; values above 64 mean 64. It pays off from several hundred awake bodies up.
// A space with more than one worker parks its goroutines until Close.
func WithWorkers(n int) Option {
	return func(c *spaceConfig) { c.workers = n }
}

// WithPublicTransforms configures a registered [world.SyncMap] that receives created and moved
// body transforms during [Space.Step] and has destroyed IDs deleted during [bag.Bag.Destroy].
// When unset, the space maintains no duplicate transform copy. Panics if poses is zero.
func WithPublicTransforms(poses world.SyncMap[world.ID, Transform2D]) Option {
	var zero world.SyncMap[world.ID, Transform2D]
	if poses == zero {
		panic("physics: WithPublicTransforms requires a registered SyncMap")
	}

	return func(c *spaceConfig) {
		c.publicTransforms = poses
		c.hasPublicTransforms = true
	}
}

// NewSpace registers the physics tables on b and attaches the lifecycle hooks that keep the
// Box2D world in step with b and reg:
//
//   - b.OnDestroy removes the destroyed entity's Box2D body at once (and deletes it from the
//     public transform map when configured);
//   - reg.OnRestore builds a new Box2D world from the tables, with every body awake;
//   - reg.OnReset drops the Box2D world and clears active contacts.
//
// NewSpace panics if b is nil or if the gravity is not finite.
func NewSpace(reg *world.Registry, b *bag.Bag, opts ...Option) *Space {
	if b == nil {
		panic("physics: nil bag")
	}

	return newSpace(reg, b, false, opts...)
}

// NewDirectSpace creates a [Space] backed by its own internal [bag.Bag] so plain-Go games do not
// need to import world/bag or manage a separate bag. It automatically wires commit compaction,
// reset, and restore hooks on reg (when non-nil), and [Space.Encode] / [Space.Decode] snapshot
// both the internal physics tables and [ActiveContacts] in a single payload.
//
// NewDirectSpace panics if the gravity is not finite.
func NewDirectSpace(reg *world.Registry, opts ...Option) *Space {
	return newSpace(reg, bag.New(reg), true, opts...)
}

func newSpace(reg *world.Registry, b *bag.Bag, ownsBag bool, opts ...Option) *Space {
	cfg := spaceConfig{}

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if !isFiniteVec(cfg.gravity) {
		panic(fmt.Sprintf("physics: gravity must be finite, got (%v, %v)", cfg.gravity.X, cfg.gravity.Y))
	}

	if cfg.subSteps <= 0 {
		cfg.subSteps = defaultSubSteps
	}

	s := &Space{
		Transforms:          bag.NewTable[Transform2D](b, TransformName),
		Velocities:          bag.NewTable[Velocity2D](b, VelocityName),
		Bodies:              bag.NewTable[Body2D](b, BodyName),
		bag:                 b,
		ownsBag:             ownsBag,
		publicTransforms:    cfg.publicTransforms,
		hasPublicTransforms: cfg.hasPublicTransforms,
		eng: engine{
			gravity:  box2d.Vec2{X: cfg.gravity.X, Y: cfg.gravity.Y},
			subSteps: cfg.subSteps,
			workers:  min(max(cfg.workers, 0), box2d.MaxWorkers),
		},
	}

	b.OnDestroy(s.onDestroy)

	if reg != nil {
		reg.OnRestore(s.onRestore)
		reg.OnReset(s.onReset)
	}

	return s
}

// Attach gives id all three components. On a direct space created with [NewDirectSpace], id is
// tracked automatically if not already present (a zero id is a no-op).
func (s *Space) Attach(id world.ID, tr Transform2D, vel Velocity2D, pb Body2D) {
	if s.ownsBag {
		if id.IsZero() {
			return
		}

		s.bag.Track(id)
	}

	s.Transforms.Set(id, tr)
	s.Velocities.Set(id, vel)
	s.Bodies.Set(id, pb)
}

// Detach removes all three components of id. Its body leaves the simulation at the next Step.
func (s *Space) Detach(id world.ID) {
	s.Transforms.Delete(id)
	s.Velocities.Delete(id)
	s.Bodies.Delete(id)
}

// Touching returns the pairs of shapes touching after the last step, in pair order. The slice
// belongs to the space: do not modify it.
func (s *Space) Touching() []ContactPair {
	return s.contacts
}

// Encode writes the space's snapshot state as MessagePack to w.
//
// For a space created with [NewSpace], Encode writes only [ActiveContacts]; a [world.Snapshotter]
// that also calls [bag.Bag.Encode] should frame each payload separately (for example as a
// two-element MessagePack array of byte slices) because both Decode methods read their [io.Reader]
// to EOF.
//
// For a space created with [NewDirectSpace], Encode writes both the internal physics tables and
// [ActiveContacts] in a single payload.
func (s *Space) Encode(w io.Writer) error {
	c, err := s.ensureContactsCoder()
	if err != nil {
		return err
	}

	ac := ActiveContacts{Pairs: s.contacts}
	contactsBuf := c.Append(nil, unsafe.Pointer(&ac))

	if !s.ownsBag {
		_, err = w.Write(contactsBuf)
		return err
	}

	var bagBuf bytes.Buffer
	if err := s.bag.Encode(&bagBuf); err != nil {
		return fmt.Errorf("physics: encode bag: %w", err)
	}

	var buf []byte

	buf = msgpack.AppendArrayHeader(buf, 2)
	buf = msgpack.AppendBytes(buf, bagBuf.Bytes())
	buf = msgpack.AppendBytes(buf, contactsBuf)

	_, err = w.Write(buf)

	return err
}

// Decode restores the space's snapshot state from r, reading r to EOF. Call it from
// [world.Snapshotter.Restore] so that [world.Registry.OnRestore] rebuilds the Box2D world and
// seeds contact diffing from the restored pairs, suppressing spurious Begin signals on the first
// step after restore.
//
// For a space created with [NewSpace], Decode restores [ActiveContacts]. For a space created with
// [NewDirectSpace], Decode restores both the internal physics tables and [ActiveContacts].
func (s *Space) Decode(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("physics: read snapshot: %w", err)
	}

	c, err := s.ensureContactsCoder()
	if err != nil {
		return err
	}

	if !s.ownsBag {
		return s.decodeContacts(c, raw)
	}

	return s.decodeDirect(c, raw)
}

func (s *Space) decodeContacts(c *msgpack.Coder, raw []byte) error {
	var ac ActiveContacts
	if err := c.Decode(raw, unsafe.Pointer(&ac)); err != nil {
		return fmt.Errorf("%w: %w", ErrCorruptSnapshot, err)
	}

	if len(ac.Pairs) == 0 {
		s.contacts = nil
	} else {
		s.contacts = ac.Pairs
	}

	return nil
}

func (s *Space) decodeDirect(c *msgpack.Coder, raw []byte) error {
	rd := msgpack.NewReader(raw)
	if n, err := rd.ReadArrayLen(); err != nil || n != 2 {
		return fmt.Errorf("%w: bad direct snapshot header", ErrCorruptSnapshot)
	}

	bagBytes, err := rd.ReadBytesView()
	if err != nil {
		return fmt.Errorf("%w: bag payload: %w", ErrCorruptSnapshot, err)
	}

	contactsBytes, err := rd.ReadBytesView()
	if err != nil {
		return fmt.Errorf("%w: contacts payload: %w", ErrCorruptSnapshot, err)
	}

	if rd.Rem() != 0 {
		return fmt.Errorf("%w: trailing bytes", ErrCorruptSnapshot)
	}

	var ac ActiveContacts
	if err := c.Decode(contactsBytes, unsafe.Pointer(&ac)); err != nil {
		return fmt.Errorf("%w: %w", ErrCorruptSnapshot, err)
	}

	if err := s.bag.Decode(bytes.NewReader(bagBytes)); err != nil {
		return fmt.Errorf("%w: %w", ErrCorruptSnapshot, err)
	}

	s.drop()
	s.moved = s.moved[:0]
	s.movedSorted = false

	if len(ac.Pairs) == 0 {
		s.contacts = nil
	} else {
		s.contacts = ac.Pairs
	}

	return nil
}

// Close destroys the Box2D world and stops its worker goroutines. A game that uses WithWorkers
// calls it from its own Close. The space builds a new world if it is stepped again.
func (s *Space) Close() {
	s.drop()
}

func (s *Space) ensureContactsCoder() (*msgpack.Coder, error) {
	if s.contactsCoder != nil {
		return s.contactsCoder, nil
	}

	c, err := msgpack.CompileTyped[ActiveContacts]()
	if err != nil {
		return nil, err
	}

	s.contactsCoder = c

	return c, nil
}

func (s *Space) onDestroy(id world.ID) {
	s.eng.remove(id)

	if s.hasPublicTransforms && s.publicTransforms.Has(id) {
		s.publicTransforms.Delete(id)
	}
}

// onRestore drops the Box2D world and builds a new one from the tables, with every body awake,
// preserving any [ActiveContacts] restored by [Space.Decode].
func (s *Space) onRestore(ctx *world.Context) {
	s.drop()
	s.moved = s.moved[:0]
	s.movedSorted = false
	s.ensureWorld()

	s.eng.wakeAll = true
	s.sync(ctx.Log)
	s.eng.wakeAll = false
	s.eng.sleepRequested = false
}

// onReset drops the Box2D world and clears active contacts.
func (s *Space) onReset(*world.Context) {
	s.drop()
	s.contacts = nil
	s.moved = s.moved[:0]
	s.movedSorted = false
}

func (s *Space) ensureWorld() {
	if s.eng.world != nil {
		return
	}

	s.eng.ensureWorld()

	if s.eng.workers > 1 {
		// A safety net for a space that is dropped without Close: its worker goroutines stop
		// when the space is collected.
		s.cleanup = runtime.AddCleanup(s, destroyBox2DWorld, s.eng.world)
	}
}

func (s *Space) drop() {
	s.cleanup.Stop()
	s.cleanup = runtime.Cleanup{}
	s.eng.drop()
}

func destroyBox2DWorld(w *box2d.World) {
	w.Destroy()
}
