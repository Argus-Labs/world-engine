package golden

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// ErrNotSent reports a command the reference client did not send, because the shard has not
// accepted its hello.
var ErrNotSent = errors.New("golden: the client is not connected")

// The states of a client's session, as the corpus spells them.
const (
	statusIdle         = "idle"
	statusConnecting   = "connecting"
	statusSyncing      = "syncing"
	statusLive         = "live"
	statusDisconnected = "disconnected"
	statusRefused      = "refused"
	statusFaulted      = "faulted"
)

// How a client reports a command that got no reply. The codes are the client's own and never
// travel: a reply code from the shard is never negative.
const (
	codeDisconnected       = -2
	codeStreamEpochChanged = -3
	codeRefused            = -4
)

// Client is the reference client. It applies the messages of a session the way FRAME.md says and
// reports what a conforming client holds after each one. It is written for clarity, not speed:
// rows are held as their canonical JSON.
//
// Besides the state, a client reports a trace: what a message made happen, in order. The entries
// are
//
//	status <status>              the session changed state
//	add <type> <entity>          a table gained a row
//	update <type> <entity>       a row was replaced
//	remove <type> <entity>       a row was removed
//	set <type>                   a singleton got a value
//	event <type> <json>          an event arrived
//	done <seq> <code> [<json>]   a command got its outcome; the shard's message follows a reply code
//	reset                        a tick frame carried a reset of the run
//	epoch                        the shard came back with a new stream epoch
//	baseline                     a baseline is complete
//	frame <tick> skipped <n>     a tick frame is applied; n ticks passed without one
//
// Rows removed because a baseline or a new stream epoch clears the state are reported table by
// table in type-ID order and, inside a table, in ascending entity order.
type Client struct {
	cat  *wire.Catalog
	lock *wire.Lock
	// sees holds the names of the types a client receives: the lock without its private
	// components and singletons, as the client code generated from it.
	sees map[string]struct{}

	status       string
	helloSeen    bool
	baselineOpen bool
	haveEpoch    bool
	streamEpoch  uint64
	tickRate     uint32
	helloStatus  int32

	ready      bool
	tick       uint64
	tables     map[uint32]map[cardinal.Entity]string
	singletons map[uint32]string

	nextSeq uint64
	pending map[uint64]struct{}
	trace   []string
}

// NewClient returns a client generated, so to speak, from the lock the catalog was bound to: it
// knows the components, singletons, events and commands of that lock that clients receive, and
// nothing else. A private component or singleton is unknown to it, unless a type it knows holds
// one.
func NewClient(cat *wire.Catalog, lock *wire.Lock) *Client {
	sees := make(map[string]struct{})
	for _, t := range lock.WithoutPrivate().Types {
		sees[t.Name] = struct{}{}
	}

	c := &Client{
		cat:        cat,
		lock:       lock,
		sees:       sees,
		status:     statusIdle,
		tables:     make(map[uint32]map[cardinal.Entity]string),
		singletons: make(map[uint32]string),
		nextSeq:    1,
		pending:    make(map[uint64]struct{}),
	}

	for _, entry := range cat.Entries() {
		if _, ok := sees[entry.Name]; !ok {
			continue
		}

		switch entry.Kind { //nolint:exhaustive // a client holds no other kind of state
		case wire.KindComponent:
			c.tables[entry.ID] = make(map[cardinal.Entity]string)
		case wire.KindSingleton:
			c.singletons[entry.ID] = c.zero(&entry)
		}
	}

	return c
}

// known returns the registered type with the given ID, when it is of the given kind. A client
// has no other types: anything else in a frame is skipped.
func (c *Client) known(id uint32, kind wire.Kind) (*wire.Entry, bool) {
	entry, ok := c.cat.ByID(id)
	if !ok || entry.Kind != kind {
		return nil, false
	}

	if _, sees := c.sees[entry.Name]; !sees {
		return nil, false
	}

	return entry, true
}

// zero returns the canonical JSON of the zero value of a type.
func (c *Client) zero(entry *wire.Entry) string {
	return c.json(entry, reflect.Zero(entry.Type))
}

func (c *Client) json(entry *wire.Entry, v reflect.Value) string {
	t, _ := c.lock.Type(entry.Name)
	w := &jsonWriter{lock: c.lock}

	w.message(t, v)

	return w.String()
}

// decode returns the canonical JSON of a payload of a type.
func (c *Client) decode(entry *wire.Entry, payload []byte) (string, error) {
	p := reflect.New(entry.Type)
	if err := entry.Codec.Decode(payload, p.UnsafePointer()); err != nil {
		return "", err
	}

	return c.json(entry, p.Elem()), nil
}

func (c *Client) notef(format string, args ...any) {
	c.trace = append(c.trace, fmt.Sprintf(format, args...))
}

func (c *Client) setStatus(status string) {
	if c.status != status {
		c.status = status
		c.notef("status %s", status)
	}
}

func (c *Client) open() bool {
	return c.status == statusConnecting || c.status == statusSyncing || c.status == statusLive
}

// Connect opens a stream and returns the ClientMessage the client sends first: its hello, with
// the stream epoch it last saw.
func (c *Client) Connect() []byte {
	c.helloSeen, c.baselineOpen = false, false

	hash := c.cat.SchemaHash()
	hello := &cardinalv2.ClientHello{ProtocolEpoch: c.cat.Epoch(), SchemaHash: hash[:]}

	if c.haveEpoch {
		hello.StreamEpoch = c.streamEpoch
	}

	c.setStatus(statusConnecting)

	return marshal(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: hello}})
}

// Send sends a command and returns the ClientMessage that carries it.
func (c *Client) Send(body any) ([]byte, error) {
	if c.status != statusSyncing && c.status != statusLive {
		return nil, ErrNotSent
	}

	id, payload, err := Encode(c.cat, body)
	if err != nil {
		return nil, err
	}

	seq := c.nextSeq
	c.nextSeq++
	c.pending[seq] = struct{}{}

	command := &cardinalv2.Command{Seq: seq, TypeId: id, Payload: payload}

	return marshal(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{Command: command}}), nil
}

// Close ends the stream, as the shard or the network does.
func (c *Client) Close() {
	if !c.open() {
		return
	}

	c.setStatus(statusDisconnected)
	c.failPending(codeDisconnected)
}

// Receive applies one ServerMessage.
func (c *Client) Receive(message []byte) {
	if !c.open() {
		return
	}

	var msg cardinalv2.ServerMessage
	if err := proto.Unmarshal(message, &msg); err != nil {
		c.fault()
		return
	}

	ok := true

	switch kind := msg.GetKind().(type) {
	case *cardinalv2.ServerMessage_Hello:
		ok = c.hello(kind.Hello)
	case *cardinalv2.ServerMessage_Baseline:
		ok = c.baseline(kind.Baseline)
	case *cardinalv2.ServerMessage_Tick:
		ok = c.frame(kind.Tick)
	}

	if !ok {
		c.fault()
	}
}

// fault closes the stream after a message that is malformed or breaks the protocol.
func (c *Client) fault() {
	c.setStatus(statusFaulted)
	c.failPending(codeDisconnected)
}

func (c *Client) failPending(code int) {
	for _, seq := range slices.Sorted(maps.Keys(c.pending)) {
		delete(c.pending, seq)
		c.notef("done %d %d", seq, code)
	}
}

func (c *Client) hello(hello *cardinalv2.ServerHello) bool {
	if c.helloSeen {
		return false
	}

	c.helloSeen = true
	c.helloStatus = int32(hello.GetStatus())

	if hello.GetStatus() != cardinalv2.HelloStatus_HELLO_STATUS_OK {
		// Any status but OK is a refusal, whether the client knows it or not.
		c.setStatus(statusRefused)
		c.failPending(codeRefused)

		return true
	}

	if hello.GetProtocolEpoch() != c.cat.Epoch() {
		return false
	}

	changed := c.haveEpoch && hello.GetStreamEpoch() != c.streamEpoch
	c.streamEpoch, c.haveEpoch, c.tickRate = hello.GetStreamEpoch(), true, hello.GetTickRate()

	if changed {
		// Another history of the shard: nothing the client holds belongs to it.
		c.clear()
		c.ready, c.tick, c.nextSeq = false, 0, 1
		c.failPending(codeStreamEpochChanged)
		c.notef("epoch")
	}

	c.setStatus(statusSyncing)

	return true
}

// clear removes every row and sets every singleton to its zero value.
func (c *Client) clear() {
	for _, id := range slices.Sorted(maps.Keys(c.tables)) {
		entry, _ := c.cat.ByID(id)

		for _, e := range slices.Sorted(maps.Keys(c.tables[id])) {
			delete(c.tables[id], e)
			c.notef("remove %s %d", entry.Name, uint64(e))
		}
	}

	for id := range c.singletons {
		entry, _ := c.cat.ByID(id)
		c.singletons[id] = c.zero(entry)
	}
}

func (c *Client) baseline(b *cardinalv2.Baseline) bool {
	if c.status != statusSyncing && c.status != statusLive {
		return false
	}

	if !c.baselineOpen {
		c.clear()
	}

	c.baselineOpen, c.ready, c.tick = true, false, b.GetTick()
	c.setStatus(statusSyncing)

	if !c.upserts(b.GetTables()) || !c.singletonUpserts(b.GetSingletons()) {
		return false
	}

	if b.GetMore() {
		return true
	}

	c.baselineOpen, c.ready = false, true
	c.setStatus(statusLive)
	c.notef("baseline")

	return true
}

func (c *Client) frame(f *cardinalv2.TickFrame) bool {
	if c.status != statusLive || f.GetTick() <= c.tick {
		return false
	}

	previous := c.tick
	c.tick = f.GetTick()

	// The sections in field-number order, whatever order they arrived in.
	ok := c.upserts(f.GetUpserts()) && c.singletonUpserts(f.GetSingletons()) && c.events(f.GetEvents()) &&
		c.deletes(f.GetDeletes())
	if !ok {
		return false
	}

	c.replies(f.GetReplies())

	if f.GetReset_() {
		c.notef("reset")
	}

	c.notef("frame %d skipped %d", c.tick, c.tick-previous-1)

	return true
}

func (c *Client) upserts(tables []*cardinalv2.TableUpserts) bool {
	for _, t := range tables {
		if len(t.GetIndexes()) != len(t.GetRows()) || len(t.GetGenerations()) != len(t.GetRows()) {
			return false
		}

		entry, ok := c.known(t.GetTypeId(), wire.KindComponent)
		if !ok {
			continue
		}

		for i, row := range t.GetRows() {
			text, err := c.decode(entry, row)
			if err != nil {
				return false
			}

			e := entity(t.GetIndexes()[i], t.GetGenerations()[i])
			change := "add"

			if _, held := c.tables[entry.ID][e]; held {
				change = "update"
			}

			c.tables[entry.ID][e] = text
			c.notef("%s %s %d", change, entry.Name, uint64(e))
		}
	}

	return true
}

func entity(index, generation uint32) cardinal.Entity {
	return cardinal.Entity(uint64(index)<<32 | uint64(generation))
}

func (c *Client) singletonUpserts(upserts []*cardinalv2.SingletonUpsert) bool {
	for _, u := range upserts {
		entry, ok := c.known(u.GetTypeId(), wire.KindSingleton)
		if !ok {
			continue
		}

		text, err := c.decode(entry, u.GetValue())
		if err != nil {
			return false
		}

		c.singletons[entry.ID] = text
		c.notef("set %s", entry.Name)
	}

	return true
}

func (c *Client) events(batches []*cardinalv2.EventBatch) bool {
	for _, batch := range batches {
		entry, ok := c.known(batch.GetTypeId(), wire.KindEvent)
		if !ok {
			continue
		}

		for _, payload := range batch.GetPayloads() {
			text, err := c.decode(entry, payload)
			if err != nil {
				return false
			}

			c.notef("event %s %s", entry.Name, text)
		}
	}

	return true
}

func (c *Client) deletes(tables []*cardinalv2.TableDeletes) bool {
	for _, t := range tables {
		if len(t.GetIndexes()) != len(t.GetGenerations()) {
			return false
		}

		entry, ok := c.known(t.GetTypeId(), wire.KindComponent)
		if !ok {
			continue
		}

		for i, index := range t.GetIndexes() {
			e := entity(index, t.GetGenerations()[i])

			// A delete for a row the client does not hold is not an error.
			if _, held := c.tables[entry.ID][e]; held {
				delete(c.tables[entry.ID], e)
				c.notef("remove %s %d", entry.Name, uint64(e))
			}
		}
	}

	return true
}

func (c *Client) replies(replies []*cardinalv2.Reply) {
	for _, r := range replies {
		if _, waiting := c.pending[r.GetSeq()]; !waiting {
			continue
		}

		delete(c.pending, r.GetSeq())

		// The negative codes are the client's own.
		code := max(int32(r.GetCode()), 0)
		c.notef("done %d %d %s", r.GetSeq(), code, quoted(r.GetMessage()))
	}
}

// Want returns what the client holds now as canonical JSON, and starts a new trace.
func (c *Client) Want() string {
	var b strings.Builder

	pending := make([]string, 0, len(c.pending))
	for _, seq := range slices.Sorted(maps.Keys(c.pending)) {
		pending = append(pending, `"`+strconv.FormatUint(seq, 10)+`"`)
	}

	trace := c.trace
	c.trace = nil

	if c.status == statusFaulted {
		// What a malformed message left behind is not defined.
		fmt.Fprintf(&b, `{"status":%q,"pending":[%s]}`, c.status, strings.Join(pending, ","))
		return b.String()
	}

	fmt.Fprintf(&b, `{"status":%q,"streamEpoch":"%d","tickRate":%d,"helloStatus":%d,"pending":[%s],"trace":[`,
		c.status, c.streamEpoch, c.tickRate, c.helloStatus, strings.Join(pending, ","))

	for i, entry := range trace {
		if i > 0 {
			b.WriteByte(',')
		}

		b.WriteString(quoted(entry))
	}

	b.WriteString(`],"state":`)
	c.state(&b)
	b.WriteByte('}')

	return b.String()
}

// state writes the tables that have rows, in type-ID order with rows in ascending entity order,
// and every singleton.
func (c *Client) state(b *strings.Builder) {
	fmt.Fprintf(b, `{"ready":%t,"tick":"%d","tables":{`, c.ready, c.tick)

	first := true

	for _, id := range slices.Sorted(maps.Keys(c.tables)) {
		rows := c.tables[id]
		if len(rows) == 0 {
			continue
		}

		if !first {
			b.WriteByte(',')
		}

		first = false
		entry, _ := c.cat.ByID(id)
		b.WriteString(quoted(entry.Name) + ":{")

		for i, e := range slices.SortedFunc(maps.Keys(rows), cmp.Compare[cardinal.Entity]) {
			if i > 0 {
				b.WriteByte(',')
			}

			fmt.Fprintf(b, `"%d":%s`, uint64(e), rows[e])
		}

		b.WriteByte('}')
	}

	b.WriteString(`},"singletons":{`)

	for i, id := range slices.Sorted(maps.Keys(c.singletons)) {
		if i > 0 {
			b.WriteByte(',')
		}

		entry, _ := c.cat.ByID(id)
		b.WriteString(quoted(entry.Name) + ":" + c.singletons[id])
	}

	b.WriteString("}}")
}

// Encode returns the type ID of a registered value and its payload: the bytes a frame or a
// command carries for it.
func Encode(cat *wire.Catalog, value any) (uint32, []byte, error) {
	v := reflect.ValueOf(value)

	entry, ok := cat.ByType(v.Type())
	if !ok {
		return 0, nil, fmt.Errorf("%w: %s is not a registered type", wire.ErrSchema, v.Type())
	}

	p := reflect.New(v.Type())
	p.Elem().Set(v)

	return entry.ID, entry.Codec.Append(nil, p.UnsafePointer()), nil
}

// marshal encodes a session message the one way a stock encoder does.
func marshal(m proto.Message) []byte {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		// Marshalling a message of these types fails only when a string is not UTF-8, which is a
		// mistake in a scenario.
		panic(err)
	}

	return b
}
