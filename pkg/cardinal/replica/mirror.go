package replica

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

var (
	// ErrMalformed reports a server message that is not a valid frame: bytes that do not parse, key
	// and row columns of different lengths, a row its type cannot decode. The mirror is unchanged;
	// the stream must be closed.
	ErrMalformed = errors.New("replica: malformed server message")
	// ErrRefused reports a ServerHello whose status is not OK.
	ErrRefused = errors.New("replica: the shard refused the session")
	// ErrNoBaseline reports a tick frame, or a batch of replies, that arrived before a complete
	// baseline.
	ErrNoBaseline = errors.New("replica: a tick frame arrived before a complete baseline")
	// ErrStaleFrame reports a tick frame whose tick is not after the state the mirror holds: a
	// frame sent twice, or one the baseline already covers. The mirror is unchanged.
	ErrStaleFrame = errors.New("replica: a tick frame is not newer than the state the mirror holds")
)

// Event is one event a frame delivered.
type Event struct {
	// Type is the event's entry in the catalog.
	Type *wire.Entry

	ptr unsafe.Pointer
}

// Value returns the event as a value of its Go type.
func (e Event) Value() any {
	return reflect.NewAt(e.Type.Type, e.ptr).Elem().Interface()
}

// Reply is the outcome of one command, as a frame or a reply batch delivered it.
type Reply struct {
	Seq     uint64
	Code    cardinalv2.ReplyCode
	Message string
	// Tick is the tick that answered the command, for a reply that came in a reply batch: the
	// reply to a durable command, which the shard sends once that tick is in its journal. It is
	// zero for a reply of a frame, which is of the frame's tick or was given without one.
	Tick cardinal.TickNum
}

// OK reports whether the command was accepted. A code the client does not know is a failure.
func (r Reply) OK() bool {
	return r.Code == cardinalv2.ReplyCode_REPLY_CODE_OK
}

// mirrorTable holds the rows of one table in the order they arrived, with the hole a delete
// leaves filled by the last row.
type mirrorTable struct {
	entry *wire.Entry
	index map[cardinal.Entity]int
	ents  []cardinal.Entity
	rows  []unsafe.Pointer
}

func (t *mirrorTable) put(e cardinal.Entity, row unsafe.Pointer) {
	if i, ok := t.index[e]; ok {
		t.rows[i] = row
		return
	}

	t.index[e] = len(t.ents)
	t.ents = append(t.ents, e)
	t.rows = append(t.rows, row)
}

func (t *mirrorTable) remove(e cardinal.Entity) {
	i, ok := t.index[e]
	if !ok {
		return
	}

	last := len(t.ents) - 1
	t.ents[i], t.rows[i] = t.ents[last], t.rows[last]
	t.index[t.ents[i]] = i
	t.ents, t.rows[last] = t.ents[:last], nil
	t.rows = t.rows[:last]

	delete(t.index, e)
}

func (t *mirrorTable) clear() {
	clear(t.index)
	clear(t.rows)
	t.ents, t.rows = t.ents[:0], t.rows[:0]
}

// stagedRow is a decoded row or singleton value that has not been applied yet.
type stagedRow struct {
	table  *mirrorTable
	single *mirrorSingle
	entity cardinal.Entity
	value  unsafe.Pointer
}

type mirrorSingle struct {
	entry *wire.Entry
	value unsafe.Pointer
}

// Mirror is a client's copy of the state a session may see. It applies the server messages of
// one session stream, in order, and answers reads between them.
//
// A Mirror is not safe for concurrent use.
type Mirror struct {
	catalog *wire.Catalog
	tables  map[uint32]*mirrorTable
	singles map[uint32]*mirrorSingle
	byType  map[reflect.Type]*mirrorTable
	oneOf   map[reflect.Type]*mirrorSingle

	tick cardinal.TickNum
	// ready is set once a whole baseline has been applied.
	ready bool
	// partial is set while the last message was a baseline part with more to come.
	partial bool

	epoch    uint64
	hasEpoch bool
	tickRate uint32
	token    []byte
	// kept says whether the last hello applied left the client in the space it was in.
	kept bool

	// goodbye is the goodbye the shard ended the session with, when it said one.
	goodbye *cardinalv2.Goodbye

	events  []Event
	replies []Reply
	reset   bool
	skipped uint64
	gaps    uint64
	onEvent func(Event)

	msg cardinalv2.ServerMessage
}

// NewMirror returns an empty mirror for the types of catalog.
func NewMirror(catalog *wire.Catalog) *Mirror {
	m := &Mirror{
		catalog: catalog,
		tables:  map[uint32]*mirrorTable{},
		singles: map[uint32]*mirrorSingle{},
		byType:  map[reflect.Type]*mirrorTable{},
		oneOf:   map[reflect.Type]*mirrorSingle{},
	}

	for i := range catalog.Entries() {
		entry := &catalog.Entries()[i]

		switch entry.Kind {
		case wire.KindComponent:
			t := &mirrorTable{entry: entry, index: map[cardinal.Entity]int{}}
			m.tables[entry.ID], m.byType[entry.Type] = t, t
		case wire.KindSingleton:
			s := &mirrorSingle{entry: entry, value: reflect.New(entry.Type).UnsafePointer()}
			m.singles[entry.ID], m.oneOf[entry.Type] = s, s
		case wire.KindQueue, wire.KindOutbox, wire.KindCommand, wire.KindEvent, wire.KindSignal, wire.KindStruct:
		}
	}

	return m
}

// OnEvent sets a function the mirror calls for each event of a frame, in the frame's order,
// after the frame's upserts are applied and before its deletes: an event about an entity
// destroyed in that tick is handled while the mirror still holds the entity's rows.
func (m *Mirror) OnEvent(fn func(Event)) {
	m.onEvent = fn
}

// Tick returns the tick the mirror's state is of: the tick of the last frame applied, or of the
// baseline.
func (m *Mirror) Tick() cardinal.TickNum {
	return m.tick
}

// Ready reports whether the mirror holds a whole baseline. Until it does, what it holds is part
// of a state and must not be shown.
func (m *Mirror) Ready() bool {
	return m.ready
}

// Skipped returns how many ticks lay between the last frame applied and the state before it.
// It is zero when the frame was of the next tick.
func (m *Mirror) Skipped() uint64 {
	return m.skipped
}

// Gaps returns how many ticks the frames applied since the last baseline have skipped. The frame
// format lets a server leave out a tick in which a session has nothing to receive, so a gap is
// not an error. A server built on Builder sends every session a frame for every tick: against one,
// a count above zero means a frame was lost.
func (m *Mirror) Gaps() uint64 {
	return m.gaps
}

// Events returns the events of the last frame applied, in the frame's order. The slice is
// replaced by the next Apply, and is empty after a hello, a baseline or a reply batch: a mirror
// that is kept across sessions, and read after every Apply, sees each event once.
func (m *Mirror) Events() []Event {
	return m.events
}

// Replies returns the command replies of the last message applied: the replies of a frame, or
// the ones of a reply batch, which carries the replies to durable commands outside the frames.
// It is empty after a hello or a baseline. A client reads it after every Apply, and not only
// when the mirror's tick has moved: a reply batch leaves the tick where it is.
func (m *Mirror) Replies() []Reply {
	return m.replies
}

// WasReset reports whether the last frame applied was of a tick that reset the run. Entity IDs
// start again after it: an Entity kept from before names a new entity now.
func (m *Mirror) WasReset() bool {
	return m.reset
}

// StreamEpoch returns the stream epoch of the last ServerHello applied, and whether there was one.
func (m *Mirror) StreamEpoch() (uint64, bool) {
	return m.epoch, m.hasEpoch
}

// TickRate returns the shard's tick rate from the last ServerHello applied, or zero.
func (m *Mirror) TickRate() uint32 {
	return m.tickRate
}

// ReconnectToken returns the reconnect token of the last ServerHello applied, which names the
// sequence space the shard counts the client's command numbers in, or nil when there was none.
// A client that compares the token of each hello with the one before it learns whether the
// commands it has no reply to can be sent again under their numbers (equal), or are lost and its
// numbers start again from 1 (different). The slice is the mirror's: do not change it.
func (m *Mirror) ReconnectToken() []byte {
	return m.token
}

// SequenceSpaceKept reports whether the last ServerHello applied left the client in the sequence
// space it was in. When it did, the client sends its unanswered commands again, oldest first and
// each under the number it had, and goes on counting. When it did not, their outcome cannot be
// learnt: the client fails them and counts from 1 again. It is false after the first hello a
// mirror applies, which has no space before it.
//
// The space is kept when the hello names the token the mirror held, under the stream epoch the
// mirror held, or under another one when the token has bytes in it: the shard started again and
// its journal brought the space back. A shard from before the token sends none, and remembers
// nothing across a restart.
func (m *Mirror) SequenceSpaceKept() bool {
	return m.kept
}

// Hello returns the ClientHello a client that holds this mirror opens its next session with: the
// catalog's protocol epoch and schema hash, and the stream epoch and reconnect token of the last
// ServerHello applied. A mirror that has applied none says so with a zero epoch and a token with
// no bytes in it, which is how a client that has just started asks for a sequence space of its
// own.
func (m *Mirror) Hello() *cardinalv2.ClientHello {
	hash := m.catalog.SchemaHash()

	token := []byte{}
	if m.hasEpoch {
		token = append(token, m.token...)
	}

	return &cardinalv2.ClientHello{
		ProtocolEpoch:  m.catalog.Epoch(),
		SchemaHash:     hash[:],
		StreamEpoch:    m.epoch,
		ReconnectToken: token,
	}
}

// Apply applies one ServerMessage. On an error the mirror is as it was before the call.
//
// A hello with a status other than OK is ErrRefused. A hello whose stream epoch differs from the
// one the mirror held drops the mirror's state. A baseline replaces the state; a tick frame
// changes it, and must be newer than it. A reply batch changes nothing but Replies. A goodbye
// changes nothing the mirror holds and is kept for Goodbye to return. A type ID the catalog does
// not have, and a message kind this build does not know, are skipped.
//
// A mirror holds the shard's whole catalog, which a generated client does not, and uses it as a
// check on the shard: a type ID the catalog has as another kind than its section holds (an event's
// among the upserts, a table's among the events) is ErrMalformed here, where FRAME.md has a client
// skip it as a type it has no table, singleton or event for.
func (m *Mirror) Apply(msg []byte) error {
	m.msg.Reset()

	if err := proto.Unmarshal(msg, &m.msg); err != nil {
		return fmt.Errorf("%w: %w", ErrMalformed, err)
	}

	switch kind := m.msg.GetKind().(type) {
	case *cardinalv2.ServerMessage_Hello:
		return m.applyHello(kind.Hello)
	case *cardinalv2.ServerMessage_Baseline:
		return m.applyBaseline(kind.Baseline)
	case *cardinalv2.ServerMessage_Tick:
		return m.applyFrame(kind.Tick)
	case *cardinalv2.ServerMessage_Replies:
		return m.applyReplies(kind.Replies)
	case *cardinalv2.ServerMessage_Goodbye:
		// It brings nothing to read either: what the message before it brought is not read twice.
		m.goodbye = proto.CloneOf(kind.Goodbye)
		m.events, m.replies, m.reset, m.skipped = nil, nil, false, 0

		return nil
	default:
		// A kind this build does not know brought nothing: what the message before it brought is
		// not read a second time.
		m.events, m.replies, m.reset, m.skipped = nil, nil, false, 0

		return nil
	}
}

// Goodbye returns the goodbye the shard ended the session with, and whether it said one: the last
// message of a session the shard ended, to a client whose hello said that it answers one. It is
// the reason the session ended, whatever the stream then ended with: the table under "How a
// stream ends" in FRAME.md says what a client does about each. The next hello the mirror applies
// begins another session, which has none.
func (m *Mirror) Goodbye() (*cardinalv2.Goodbye, bool) {
	return m.goodbye, m.goodbye != nil
}

// serverMessageGoodbye is the field number of ServerMessage.goodbye, and serverMessageMembers the
// highest field number of a member of the message's oneof.
const (
	serverMessageGoodbye = 5
	serverMessageMembers = 5
)

// GoodbyeIn returns the goodbye an encoded ServerMessage carries, and whether it carries one. It
// is for what holds a stream and must act on a goodbye the moment it arrives, before anything
// applies the message: it reads the message's field numbers and decodes nothing but a goodbye,
// so it costs a frame nothing. As for any oneof, the last member on the wire is the one that is
// set. Bytes that are no message carry no goodbye: the mirror that applies them says what is
// wrong with them.
func GoodbyeIn(msg []byte) (*cardinalv2.Goodbye, bool) {
	var member []byte

	found := false

	for len(msg) > 0 {
		number, kind, n := protowire.ConsumeTag(msg)
		if n < 0 {
			return nil, false
		}

		msg = msg[n:]

		if number > serverMessageMembers || kind != protowire.BytesType {
			if n = protowire.ConsumeFieldValue(number, kind, msg); n < 0 {
				return nil, false
			}

			msg = msg[n:]

			continue
		}

		value, n := protowire.ConsumeBytes(msg)
		if n < 0 {
			return nil, false
		}

		msg = msg[n:]
		member, found = value, number == serverMessageGoodbye
	}

	if !found {
		return nil, false
	}

	goodbye := &cardinalv2.Goodbye{}
	if err := proto.Unmarshal(member, goodbye); err != nil {
		return nil, false
	}

	return goodbye, true
}

func (m *Mirror) applyHello(hello *cardinalv2.ServerHello) error {
	if status := hello.GetStatus(); status != cardinalv2.HelloStatus_HELLO_STATUS_OK {
		return fmt.Errorf("%w: %s: %s", ErrRefused, status, hello.GetMessage())
	}

	sameEpoch := m.hasEpoch && m.epoch == hello.GetStreamEpoch()
	sameToken := m.hasEpoch && bytes.Equal(m.token, hello.GetReconnectToken())

	if m.hasEpoch && !sameEpoch {
		m.clear()
		m.tick, m.ready, m.partial = 0, false, false
	}

	m.kept = sameToken && (sameEpoch || len(m.token) != 0)
	m.epoch, m.hasEpoch, m.tickRate = hello.GetStreamEpoch(), true, hello.GetTickRate()
	m.token = append(m.token[:0], hello.GetReconnectToken()...)

	// A hello begins a session. The events and replies of the last frame of the session before it
	// are not of this one: a caller that reads them after every Apply would count them twice. Nor
	// is the goodbye that ended it.
	m.events, m.replies, m.reset, m.skipped = nil, nil, false, 0
	m.goodbye = nil

	return nil
}

func (m *Mirror) applyBaseline(baseline *cardinalv2.Baseline) error {
	tick := cardinal.TickNum(baseline.GetTick())
	if m.partial && tick != m.tick {
		return fmt.Errorf("%w: a baseline part of tick %d follows one of tick %d", ErrMalformed, tick, m.tick)
	}

	staged, err := m.decodeUpserts(nil, baseline.GetTables())
	if err != nil {
		return err
	}

	if staged, err = m.decodeSingletons(staged, baseline.GetSingletons()); err != nil {
		return err
	}

	if !m.partial {
		m.clear()
	}

	m.store(staged)

	m.tick, m.partial, m.ready = tick, baseline.GetMore(), !baseline.GetMore()
	m.events, m.replies, m.reset, m.skipped, m.gaps = nil, nil, false, 0, 0

	return nil
}

func (m *Mirror) applyFrame(frame *cardinalv2.TickFrame) error {
	if !m.ready {
		return ErrNoBaseline
	}

	tick := cardinal.TickNum(frame.GetTick())
	if tick <= m.tick {
		return fmt.Errorf("%w: frame of tick %d, state of tick %d", ErrStaleFrame, tick, m.tick)
	}

	staged, err := m.decodeUpserts(nil, frame.GetUpserts())
	if err != nil {
		return err
	}

	if staged, err = m.decodeSingletons(staged, frame.GetSingletons()); err != nil {
		return err
	}

	events, err := m.decodeEvents(frame.GetEvents())
	if err != nil {
		return err
	}

	if err = checkDeletes(frame.GetDeletes()); err != nil {
		return err
	}

	// Nothing below fails. The sections are applied in field-number order, whatever order they
	// came in on the wire: upserts, singletons, events, deletes, replies.
	m.store(staged)
	m.events = events

	if m.onEvent != nil {
		for _, ev := range events {
			m.onEvent(ev)
		}
	}

	for _, del := range frame.GetDeletes() {
		if t := m.tables[del.GetTypeId()]; t != nil {
			for i, idx := range del.GetIndexes() {
				t.remove(entityOf(idx, del.GetGenerations()[i]))
			}
		}
	}

	m.replies = nil
	for _, r := range frame.GetReplies() {
		m.replies = append(m.replies, Reply{Seq: r.GetSeq(), Code: r.GetCode(), Message: r.GetMessage()})
	}

	m.reset = frame.GetReset_()
	m.skipped = uint64(tick - m.tick - 1)
	m.gaps += m.skipped
	m.tick = tick

	return nil
}

// applyReplies takes a batch of replies that travels outside a tick frame. It changes no state
// and is of no tick of its own. A shard sends none before the session's baseline, and a mirror
// holds it to that.
func (m *Mirror) applyReplies(batch *cardinalv2.ReplyBatch) error {
	if !m.ready {
		return fmt.Errorf("%w: a reply batch", ErrNoBaseline)
	}

	m.replies = nil
	for _, r := range batch.GetReplies() {
		m.replies = append(m.replies, Reply{
			Seq: r.GetSeq(), Code: r.GetCode(), Message: r.GetMessage(), Tick: cardinal.TickNum(r.GetTick()),
		})
	}

	// What the last frame brought is not this message's: a caller that reads after every Apply
	// must not see it twice.
	m.events, m.reset, m.skipped = nil, false, 0

	return nil
}

func (m *Mirror) clear() {
	for _, t := range m.tables {
		t.clear()
	}

	for _, s := range m.singles {
		s.value = reflect.New(s.entry.Type).UnsafePointer()
	}
}

func (m *Mirror) store(staged []stagedRow) {
	for _, row := range staged {
		if row.single != nil {
			row.single.value = row.value
		} else {
			row.table.put(row.entity, row.value)
		}
	}
}

// decodeUpserts decodes the rows of every table the catalog knows, and checks the ones it does
// not know only for shape.
func (m *Mirror) decodeUpserts(staged []stagedRow, upserts []*cardinalv2.TableUpserts) ([]stagedRow, error) {
	for _, up := range upserts {
		idx, gen, rows := up.GetIndexes(), up.GetGenerations(), up.GetRows()
		if len(idx) != len(gen) || len(idx) != len(rows) {
			return nil, fmt.Errorf("%w: type %d has %d indexes, %d generations and %d rows",
				ErrMalformed, up.GetTypeId(), len(idx), len(gen), len(rows))
		}

		t := m.tables[up.GetTypeId()]
		if t == nil {
			if err := m.unknown(up.GetTypeId(), "table"); err != nil {
				return nil, err
			}

			continue
		}

		for i, row := range rows {
			if gen[i] == 0 {
				return nil, fmt.Errorf("%w: table %s has a row for entity 0", ErrMalformed, t.entry.Name)
			}

			value := reflect.New(t.entry.Type).UnsafePointer()
			if err := t.entry.Codec.Decode(row, value); err != nil {
				return nil, fmt.Errorf("%w: table %s: %w", ErrMalformed, t.entry.Name, err)
			}

			staged = append(staged, stagedRow{table: t, entity: entityOf(idx[i], gen[i]), value: value})
		}
	}

	return staged, nil
}

func (m *Mirror) decodeSingletons(staged []stagedRow, upserts []*cardinalv2.SingletonUpsert) ([]stagedRow, error) {
	for _, up := range upserts {
		s := m.singles[up.GetTypeId()]
		if s == nil {
			if err := m.unknown(up.GetTypeId(), "singleton"); err != nil {
				return nil, err
			}

			continue
		}

		value := reflect.New(s.entry.Type).UnsafePointer()
		if err := s.entry.Codec.Decode(up.GetValue(), value); err != nil {
			return nil, fmt.Errorf("%w: singleton %s: %w", ErrMalformed, s.entry.Name, err)
		}

		staged = append(staged, stagedRow{single: s, value: value})
	}

	return staged, nil
}

func (m *Mirror) decodeEvents(batches []*cardinalv2.EventBatch) ([]Event, error) {
	var events []Event

	for _, batch := range batches {
		entry, ok := m.catalog.ByID(batch.GetTypeId())
		if !ok {
			continue
		}

		if entry.Kind != wire.KindEvent {
			return nil, fmt.Errorf("%w: type %d (%s) is sent as an event and is a %s",
				ErrMalformed, entry.ID, entry.Name, entry.Kind)
		}

		for _, payload := range batch.GetPayloads() {
			value := reflect.New(entry.Type).UnsafePointer()
			if err := entry.Codec.Decode(payload, value); err != nil {
				return nil, fmt.Errorf("%w: event %s: %w", ErrMalformed, entry.Name, err)
			}

			events = append(events, Event{Type: entry, ptr: value})
		}
	}

	return events, nil
}

// unknown decides what a type ID that is not a table, or not a singleton, means where one was
// expected: nothing when the catalog does not have it, an error when it has it as something else.
func (m *Mirror) unknown(typeID uint32, want string) error {
	entry, ok := m.catalog.ByID(typeID)
	if !ok {
		return nil
	}

	return fmt.Errorf("%w: type %d (%s) is sent as a %s and is a %s",
		ErrMalformed, typeID, entry.Name, want, entry.Kind)
}

func checkDeletes(deletes []*cardinalv2.TableDeletes) error {
	for _, del := range deletes {
		if len(del.GetIndexes()) != len(del.GetGenerations()) {
			return fmt.Errorf("%w: type %d has %d deleted indexes and %d generations",
				ErrMalformed, del.GetTypeId(), len(del.GetIndexes()), len(del.GetGenerations()))
		}
	}

	return nil
}

// Rows yields the rows the mirror holds of the table with the given type ID: each entity and a
// pointer to its row, whose type is the catalog entry's. It is the read for code that has no Go
// type, such as a test that compares a mirror with a shard. The pointers are for reading only.
func (m *Mirror) Rows(typeID uint32) iter.Seq2[cardinal.Entity, unsafe.Pointer] {
	return func(yield func(cardinal.Entity, unsafe.Pointer) bool) {
		t := m.tables[typeID]
		if t == nil {
			return
		}

		for i, e := range t.ents {
			if !yield(e, t.rows[i]) {
				return
			}
		}
	}
}

// Singleton returns a pointer to the value the mirror holds of the singleton with the given type
// ID, whose type is the catalog entry's, or nil when the catalog has no such singleton.
func (m *Mirror) Singleton(typeID uint32) unsafe.Pointer {
	if s := m.singles[typeID]; s != nil {
		return s.value
	}

	return nil
}

// Get returns e's row of table T as the mirror holds it.
func Get[T any](m *Mirror, e cardinal.Entity) (T, bool) {
	if t := m.byType[reflect.TypeFor[T]()]; t != nil {
		if i, ok := t.index[e]; ok {
			return *(*T)(t.rows[i]), true
		}
	}

	var zero T

	return zero, false
}

// Has reports whether the mirror holds a row of table T for e.
func Has[T any](m *Mirror, e cardinal.Entity) bool {
	_, ok := Get[T](m, e)
	return ok
}

// Len returns the number of rows the mirror holds of table T.
func Len[T any](m *Mirror) int {
	if t := m.byType[reflect.TypeFor[T]()]; t != nil {
		return len(t.ents)
	}

	return 0
}

// All yields every row the mirror holds of table T. The order is the same for two mirrors that
// applied the same messages.
func All[T any](m *Mirror) iter.Seq2[cardinal.Entity, T] {
	return func(yield func(cardinal.Entity, T) bool) {
		t := m.byType[reflect.TypeFor[T]()]
		if t == nil {
			return
		}

		for i, e := range t.ents {
			if !yield(e, *(*T)(t.rows[i])) {
				return
			}
		}
	}
}

// GetSingleton returns singleton T as the mirror holds it. It reports false when T is not a
// singleton of the catalog. A singleton no message has set holds its zero value.
func GetSingleton[T any](m *Mirror) (T, bool) {
	if s := m.oneOf[reflect.TypeFor[T]()]; s != nil {
		return *(*T)(s.value), true
	}

	var zero T

	return zero, false
}

// EventsOf returns the events of type T in the last frame applied, in order.
func EventsOf[T any](m *Mirror) []T {
	var out []T

	want := reflect.TypeFor[T]()
	for _, ev := range m.events {
		if ev.Type.Type == want {
			out = append(out, *(*T)(ev.ptr))
		}
	}

	return out
}
