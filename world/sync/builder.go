package sync

import (
	"errors"
	"fmt"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

var (
	// ErrNoIdentity is returned by Connect for the empty identity. An entity with no owner has the
	// empty identity as its owner, so a session that held it would be sent every unowned Owner row.
	ErrNoIdentity = errors.New("sync: a session needs an identity")
	// ErrUnknownSession reports a SessionID that is not connected.
	ErrUnknownSession = errors.New("sync: unknown session")
	// ErrBuildPending reports a call that must happen between ticks, made after the shard ticked
	// and before that tick was given to Build. A baseline taken then would already hold the tick
	// whose frame comes next.
	ErrBuildPending = errors.New("sync: the shard has ticked since the last Build")
	// ErrTickOrder is returned by Build when the result is not the tick after the last one the
	// builder saw, or not the shard's latest. The builder's picture of what clients hold is then
	// wrong: call Resync and send every session a new baseline.
	ErrTickOrder = errors.New("sync: Build needs each committed tick once, in order, before the next one runs")
	// ErrNotBound reports a shard type the catalog has no codec for.
	ErrNotBound = errors.New("sync: the catalog was not bound to this shard")
)

// DefaultBaselineBytes is the size a baseline part is cut at unless WithBaselineBytes says
// otherwise.
const DefaultBaselineBytes = 64 << 10

// Option configures a Builder.
type Option func(*Builder)

// WithBaselineBytes sets the size, in bytes, after which a baseline is continued in another
// Baseline message. A part ends with the first row that takes it past n.
func WithBaselineBytes(n int) Option {
	return func(b *Builder) {
		if n > 0 {
			b.chunk = n
		}
	}
}

// table is a table that leaves the server. Private tables have none.
type table struct {
	view   world.TableView
	codec  *wire.RowCodec
	typeID uint32
	// owner is set for an Owner table; the others are Public.
	owner bool
}

// single is a Public var.
type single struct {
	// index is the var's place in the shard's view.
	index  int
	codec  *wire.RowCodec
	typeID uint32
}

// Builder turns each tick's ChangeSet into one frame per session.
//
// It keeps a picture of what clients hold, which is why it has to see every committed tick, in
// order, while any session is connected. It reads the shard between ticks only. It is not safe for
// concurrent use: the goroutine that drives the shard drives the builder.
type Builder struct {
	view    world.StateView
	catalog *wire.Catalog
	chunk   int

	// tables is in schema order and holds the tables that are not Private.
	tables  []*table
	byEntry map[*world.SchemaEntry]*table
	singles []*single
	// singleOf finds a Public var by the entry a ChangeSet names it with.
	singleOf map[*world.SchemaEntry]*single
	events   map[*world.SchemaEntry]uint32

	// synced is set while tick and ents describe the shard as of tick.
	synced      bool
	tick        world.TickNum
	resyncEpoch uint64
	ents        []entityInfo

	sessions []*session
	byID     map[SessionID]*session
	idents   map[world.Identity]*identity
	lastID   SessionID
	// sets counts the sessions whose interest is not Everything.
	sets int

	// What follows is rebuilt every tick and reused.

	// shared is headRoom spare bytes followed by the TickFrame body every Everything session gets.
	shared []byte
	// sharedHead is where the head of the shared message starts in shared.
	sharedHead int
	stage      batch
	// baseline is scratch for assembling one part. Baseline returns owned bytes.
	baseline []byte
	// open lists the identities that have a batch open for the table in hand.
	open []*identity
	// touched lists the identities whose own bytes or ownEvents are not empty.
	touched  []*identity
	frames   []Frame
	partPool []Part
	tape     tape
}

// NewBuilder encodes rows from sim using its bound wire catalog.
// It fails if the catalog lacks a codec for any replicated type, or if any event type has no
// codec bound on sim.
func NewBuilder(sim *world.World, catalog *wire.Catalog, opts ...Option) (*Builder, error) {
	b := &Builder{
		view:     sim.View(),
		catalog:  catalog,
		chunk:    DefaultBaselineBytes,
		byEntry:  map[*world.SchemaEntry]*table{},
		singleOf: map[*world.SchemaEntry]*single{},
		events:   map[*world.SchemaEntry]uint32{},
		byID:     map[SessionID]*session{},
		idents:   make(map[world.Identity]*identity),
		shared:   make([]byte, headRoom, 1<<12),
	}

	for _, opt := range opts {
		opt(b)
	}

	for i := range b.view.Tables() {
		if err := b.addTable(b.view.Table(i)); err != nil {
			return nil, err
		}
	}

	for i := range b.view.Vars() {
		if err := b.addVar(i); err != nil {
			return nil, err
		}
	}

	for _, entry := range sim.Schema() {
		if entry.Kind != world.KindEvent {
			continue
		}

		if bound, ok := catalog.ByType(entry.Type); !ok || bound.Kind != wire.KindEvent {
			return nil, fmt.Errorf("%w: event %s", ErrNotBound, entry.Name)
		}

		if entry.Codec() == nil {
			return nil, fmt.Errorf("%w: event %s has no bound codec", ErrNotBound, entry.Name)
		}
	}

	return b, nil
}

func (b *Builder) addTable(view world.TableView) error {
	entry := view.Entry()

	bound, ok := b.catalog.ByType(entry.Type)
	if !ok || bound.Kind != wire.KindTable {
		return fmt.Errorf("%w: table %s", ErrNotBound, entry.Name)
	}

	if entry.Visibility == world.Private {
		return nil
	}

	t := &table{view: view, codec: bound.Codec, typeID: bound.ID, owner: entry.Visibility == world.Owner}
	b.tables = append(b.tables, t)
	b.byEntry[entry] = t

	return nil
}

func (b *Builder) addVar(index int) error {
	v := b.view.Var(index)
	entry := v.Entry()

	bound, ok := b.catalog.ByType(entry.Type)
	if !ok || bound.Kind != wire.KindVar {
		return fmt.Errorf("%w: var %s", ErrNotBound, entry.Name)
	}

	// A var has no entity and so no owner: an Owner var has no one to go to.
	if entry.Visibility != world.Public {
		return nil
	}

	s := &single{index: index, codec: bound.Codec, typeID: bound.ID}
	b.singles = append(b.singles, s)
	b.singleOf[entry] = s

	return nil
}

// Tick returns the last tick the builder has put in frames, which is the tick a baseline taken
// now describes.
func (b *Builder) Tick() world.TickNum {
	return b.tick
}

// Sessions returns the number of connected sessions.
func (b *Builder) Sessions() int {
	return len(b.sessions)
}

// Build returns the frame of every connected session for the tick that produced result, in the
// order the sessions connected. Every session gets a frame for every tick, so the ticks of a
// session's frames have no holes.
//
// Call it once for every committed tick, before the shard runs the next one: it reads the tick's
// rows out of the shard. The frames, and the slice that holds them, are the builder's and are
// overwritten by the next Build: write them out or copy them first. With no session connected
// Build does nothing, and it does not need to be called.
func (b *Builder) Build(result world.TickResult) ([]Frame, error) {
	if len(b.sessions) == 0 {
		b.synced = false
		return nil, nil
	}

	if result.Tick != b.tick+1 || b.view.Tick() != result.Tick {
		return nil, fmt.Errorf("%w: the builder is at tick %d, the result is of tick %d, the shard is at tick %d",
			ErrTickOrder, b.tick, result.Tick, b.view.Tick())
	}

	cs := &result.Changes

	b.begin(cs)
	b.spawned(cs.Spawned)
	b.upserts(cs)
	b.vars(cs)
	b.emitted(cs)
	b.deletes(cs)
	b.replies(result.Replies)

	if b.sets > 0 {
		b.buildSets(cs)
	}

	b.destroyed(cs.Destroyed)
	b.tick = result.Tick

	return b.assemble(cs.Reset), nil
}

// begin empties what the last tick left and starts the shared frame body.
func (b *Builder) begin(cs *world.ChangeSet) {
	for _, id := range b.touched {
		id.own = id.own[:0]
		id.ownEvents = id.ownEvents[:0]
		id.eventCuts = id.eventCuts[:0]
		id.dirty = false
	}

	clear(b.touched)
	b.touched = b.touched[:0]
	b.tape.reset()

	b.shared = appendVarint(b.shared[:headRoom], tagFrameTick, uint64(cs.Tick))
	if cs.Reset {
		b.shared = appendVarint(b.shared, tagFrameReset, 1)
	}
}

// upserts stages, table by table, the rows that travel this tick and hands them to their
// receivers.
func (b *Builder) upserts(cs *world.ChangeSet) {
	for i := range cs.Tables {
		ch := &cs.Tables[i]

		t := b.byEntry[ch.Entry]
		if t == nil {
			continue
		}

		b.startBatch()
		b.stageRows(t, ch.Inserted)
		b.stageRows(t, ch.Updated)
		b.finishTable(t, tagFrameUpserts)
	}
}

func (b *Builder) stageRows(t *table, rows []world.Row) {
	for _, row := range rows {
		if dst := b.destination(t, row.Entity); dst != nil {
			dst.key(row.Entity)
			dst.encode(t.codec, row.Ptr)
		}
	}
}

// deletes hands the keys of the rows that are gone to the sessions that held them.
func (b *Builder) deletes(cs *world.ChangeSet) {
	for i := range cs.Tables {
		ch := &cs.Tables[i]

		t := b.byEntry[ch.Entry]
		if t == nil || len(ch.Deleted) == 0 {
			continue
		}

		b.startBatch()

		for _, e := range ch.Deleted {
			if dst := b.destination(t, e); dst != nil {
				dst.key(e)
			}
		}

		b.finishTable(t, tagFrameDeletes)
	}
}

// destination chooses a row's batch before encoding it. An Owner row with
// no connected owner needs no frame, even when other sessions are open.
func (b *Builder) destination(t *table, e world.Entity) *batch {
	if !t.owner {
		return &b.stage
	}

	if id := b.ownerOf(e); id != nil {
		return b.openFor(id)
	}

	return nil
}

func (b *Builder) finishTable(t *table, tag byte) {
	if !t.owner {
		if b.stage.empty() {
			return
		}

		b.shared = appendTable(b.shared, tag, t.typeID, &b.stage)
		if b.sets > 0 {
			b.recordTable(t, tag)
		}

		return
	}

	for _, id := range b.open {
		id.opened = false
		if !id.batch.empty() {
			id.own = appendTable(id.own, tag, t.typeID, &id.batch)
			b.touch(id)
		}
	}

	clear(b.open)
	b.open = b.open[:0]
}

// vars puts the Public vars that changed in the shared body.
func (b *Builder) vars(cs *world.ChangeSet) {
	start := len(b.shared)

	for i := range cs.Vars {
		ch := &cs.Vars[i]
		if s := b.singleOf[ch.Entry]; s != nil {
			b.shared = appendSingleton(b.shared, tagFrameSingletons, s.typeID, s.codec, ch.Ptr)
		}
	}

	b.tape.singles = span{start, len(b.shared)}
}

// emitted routes the tick's events in exact emission order. Broadcast and entity-scoped events are
// encoded once into the shared body; identity-addressed events are encoded into the target's own
// buffer with a cut point recording where they interleave with the shared stream.
func (b *Builder) emitted(cs *world.ChangeSet) {
	for i := range cs.Events {
		ev := &cs.Events[i]

		typeID, ok := b.eventTypeID(ev.Entry)
		if !ok {
			continue
		}

		switch ev.Audience {
		case world.AudienceBroadcast:
			start := len(b.shared)
			b.shared = appendEvent(b.shared, typeID, ev.Payload)

			if b.sets > 0 {
				b.tape.events = append(b.tape.events, tapedEvent{
					seq: i,
					at:  span{from: start, to: len(b.shared)},
				})
			}

		case world.AudienceEntity:
			start := len(b.shared)
			b.shared = appendEvent(b.shared, typeID, ev.Payload)

			if b.sets > 0 {
				if info := b.info(ev.Entity); info != nil {
					b.tape.events = append(b.tape.events, tapedEvent{
						seq:   i,
						root:  info.root,
						about: true,
						at:    span{from: start, to: len(b.shared)},
					})
				}
			}

		case world.AudienceIdentity:
			b.emitIdentity(i, typeID, ev)
		}
	}
}

func (b *Builder) emitIdentity(seq int, typeID uint32, ev *world.EmittedEvent) {
	id := b.idents[ev.Target]
	if id == nil {
		return
	}

	start := len(id.ownEvents)
	id.ownEvents = appendEvent(id.ownEvents, typeID, ev.Payload)
	end := len(id.ownEvents)
	pos := len(b.shared)

	if n := len(id.eventCuts); n > 0 && id.eventCuts[n-1].sharedPos == pos {
		id.eventCuts[n-1].own.to = end
	} else {
		id.eventCuts = append(id.eventCuts, eventCut{
			sharedPos: pos,
			seq:       seq,
			own:       span{from: start, to: end},
		})
	}

	b.touch(id)
}

func (b *Builder) eventTypeID(entry *world.SchemaEntry) (uint32, bool) {
	if id, ok := b.events[entry]; ok {
		return id, id != 0
	}

	var id uint32
	if bound, ok := b.catalog.ByType(entry.Type); ok && bound.Kind == wire.KindEvent {
		id = bound.ID
	}

	b.events[entry] = id

	return id, id != 0
}

// replies gives each reply to its sender's identity.
func (b *Builder) replies(replies []world.Reply) {
	var (
		last world.Identity
		id   *identity
	)

	for i := range replies {
		r := &replies[i]
		if r.Sender == "" {
			continue
		}

		if r.Sender != last || i == 0 {
			last, id = r.Sender, b.idents[r.Sender]
		}

		if id == nil {
			continue
		}

		id.own = appendReply(id.own, r.Seq, uint64(ReplyCode(r.Code)), r.Message) //nolint:gosec // G115: an enum value
		b.touch(id)
	}
}

// ReplyCode maps the core's reply code to the wire protocol's. A code this build does not know
// travels as INTERNAL: a client treats it as a failure either way.
func ReplyCode(code world.ReplyCode) worldv3.ReplyCode {
	switch code {
	case world.CodeOK:
		return worldv3.ReplyCode_REPLY_CODE_OK
	case world.CodeRejected:
		return worldv3.ReplyCode_REPLY_CODE_REJECTED
	case world.CodeInternal:
		return worldv3.ReplyCode_REPLY_CODE_INTERNAL
	case world.CodeUnhandled:
		return worldv3.ReplyCode_REPLY_CODE_UNHANDLED
	case world.CodeForbidden:
		return worldv3.ReplyCode_REPLY_CODE_FORBIDDEN
	case world.CodeUnknown:
		return worldv3.ReplyCode_REPLY_CODE_UNKNOWN
	default:
		return worldv3.ReplyCode_REPLY_CODE_INTERNAL
	}
}

func (b *Builder) openFor(id *identity) *batch {
	if !id.opened {
		id.opened = true
		id.batch.reset()
		b.open = append(b.open, id)
	}

	return &id.batch
}

func (b *Builder) touch(id *identity) {
	if !id.dirty {
		id.dirty = true
		b.touched = append(b.touched, id)
	}
}

// assemble closes the shared message and gives every session its frame.
func (b *Builder) assemble(reset bool) []Frame {
	body := b.shared[headRoom:]

	var head [headRoom]byte

	h := appendHead(head[:0], tagMessageTick, len(body))
	b.sharedHead = headRoom - len(h)
	copy(b.shared[b.sharedHead:], h)

	clear(b.partPool)
	b.partPool = b.partPool[:0]

	// A smaller batch must not pin private buffers from departed sessions.
	if len(b.frames) > len(b.sessions) {
		clear(b.frames[len(b.sessions):])
	}

	b.frames = b.frames[:0]

	for _, s := range b.sessions {
		start := len(b.partPool)
		own := s.ident.own
		// The replies the transport queued go out with this frame; what it queues from now on waits.
		s.queued, s.sending = s.sending[:0], s.queued

		if s.all {
			b.assembleAll(s, body, own)
		} else {
			b.assembleFiltered(s, own, reset)
		}

		b.frames = append(b.frames, Frame{
			Session: s.id,
			parts:   b.partPool[start:len(b.partPool):len(b.partPool)],
		})
	}

	return b.frames
}

func (b *Builder) assembleAll(s *session, body, own []byte) {
	cuts := s.ident.eventCuts

	switch {
	case len(cuts) == 0 && len(own) == 0 && len(s.sending) == 0:
		b.partPool = append(b.partPool, Part{Bytes: b.shared[b.sharedHead:], Shared: true})
		return
	case len(cuts) == 0:
		s.head = appendHead(s.head[:0], tagMessageTick, len(body)+len(own)+len(s.sending))
		b.partPool = append(b.partPool,
			Part{Bytes: s.head},
			Part{Bytes: body, Shared: true},
		)
	default:
		ownEvents := s.ident.ownEvents
		total := len(body) + len(ownEvents) + len(own) + len(s.sending)
		s.head = appendHead(s.head[:0], tagMessageTick, total)
		b.partPool = append(b.partPool, Part{Bytes: s.head})

		cursor := headRoom
		for _, cut := range cuts {
			if cut.sharedPos > cursor {
				b.partPool = append(b.partPool, Part{Bytes: b.shared[cursor:cut.sharedPos], Shared: true})
			}

			b.partPool = append(b.partPool, Part{Bytes: ownEvents[cut.own.from:cut.own.to]})
			cursor = cut.sharedPos
		}

		if cursor < len(b.shared) {
			b.partPool = append(b.partPool, Part{Bytes: b.shared[cursor:], Shared: true})
		}
	}

	if len(own) > 0 {
		b.partPool = append(b.partPool, Part{Bytes: own})
	}

	if len(s.sending) > 0 {
		b.partPool = append(b.partPool, Part{Bytes: s.sending})
	}
}

func (b *Builder) assembleFiltered(s *session, own []byte, reset bool) {
	public := s.public
	s.set, s.next = s.next, s.set
	// IDs start again after a reset. The old set names different entities now.
	if reset {
		s.set.Clear()
	}

	s.head = appendHead(s.head[:0], tagMessageTick, len(public)+len(own)+len(s.sending))
	b.partPool = append(b.partPool,
		Part{Bytes: s.head},
		Part{Bytes: public, Shared: s.sharedPublic},
	)

	if len(own) > 0 {
		b.partPool = append(b.partPool, Part{Bytes: own})
	}

	if len(s.sending) > 0 {
		b.partPool = append(b.partPool, Part{Bytes: s.sending})
	}
}
