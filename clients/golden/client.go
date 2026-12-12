package golden

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// ErrNotSent reports a command the reference client did not send, because the shard has not
// accepted its hello.
var ErrNotSent = errors.New("golden: the client is not connected")

// ErrBacklog reports a command the reference client did not send, because its number would be
// Window or more above that of its oldest command without a reply.
var ErrBacklog = errors.New("golden: too many commands wait for a reply")

// Window is how far a client's sequence numbers may run ahead of its oldest unanswered command:
// it never sends a number Window or more above that command's. A shard remembers that many
// numbers back, so a client that keeps the rule can send any unanswered command again after a
// reconnect and be told its outcome.
const Window = 128

// The states of a client's session, as the corpus spells them.
const (
	statusIdle         = "idle"
	statusConnecting   = "connecting"
	statusSyncing      = "syncing"
	statusLive         = "live"
	statusDisconnected = "disconnected"
	statusRefused      = "refused"
	statusFaulted      = "faulted"
	statusSuperseded   = "superseded"
)

// How a client reports a command that got no reply. The codes are the client's own and never
// travel: a reply code from the shard is never negative.
const (
	// The stream was closed for a fault, or the application gave the command up.
	codeDisconnected = -2
	// The shard started again, under another stream epoch, and did not go on in the client's
	// sequence space: it no longer remembers the command's number.
	codeStreamEpochChanged = -3
	// The shard refused the handshake.
	codeRefused = -4
	// -5 is a client's code for a session its application closed, which no scenario does.
	//
	// The shard started another sequence space for the client: it no longer remembers the
	// command's number.
	codeSequenceLost = -6
	// The command was not sent: the client's numbers had run Window ahead of its oldest unanswered
	// command.
	codeBacklog = -7
	// The shard ended the stream because a newer session of the same identity replaced it.
	codeSuperseded = -8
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
//	unsent <code>                the client did not send a command it was asked for
//	resend <seq>                 the client sent a command again, on a new stream
//	reset                        a tick frame carried a reset of the run
//	epoch                        the shard came back with a new stream epoch: the state is dropped
//	space                        the shard started another sequence space for the client
//	baseline                     a baseline is complete
//	frame <tick> skipped <n>     a tick frame is applied; n ticks passed without one
//	goodbye <reason> <end>       the shard ended the session and said why: the reason as a number,
//	                             and what it means, superseded, unavailable or failed (see below)
//
// Rows removed because a baseline or a new stream epoch clears the state are reported table by
// table in type-ID order and, inside a table, in ascending entity order.
//
// # Commands across streams
//
// A command waits for its reply across the end of its stream. The next stream's hello decides
// what becomes of it, by the four rows of the table under "Reconnecting" in FRAME.md:
//
//   - The stream epoch and the reconnect token the client held: the shard still remembers the
//     client's numbers. The client sends every waiting command again, oldest first, under the
//     number it had, and the shard runs the ones it never took and answers the others from memory.
//   - The same stream epoch and another token: the waiting commands fail (code -6) and the numbers
//     start at 1 again. The state is kept.
//   - Another stream epoch and the token the client held, which has bytes in it: the shard started
//     again and its journal kept the client's sequence space. The state is dropped, and the
//     waiting commands go again as in the first row.
//   - Another stream epoch and anything else: the state is dropped, the waiting commands fail
//     (code -3) and the numbers start at 1 again.
//
// A refusal, a fault, and the application giving up fail the waiting commands as well.
//
// One end of a stream is not like the others: the shard ends a session that a newer session of
// the same identity replaced, and says so. The client then fails its waiting commands (code -8),
// because it must not open a stream again by itself: two instances that both did would replace
// each other for ever. The application may connect it again when its user asks.
//
// # Durable commands
//
// A game may declare a command durable. The shard then holds the command's reply until the tick
// that answered it is in its journal, and sends it in a ReplyBatch, outside the frames: the frame
// of that tick carries what the command did and not its reply, so a client can hold the effects
// of a command that still waits. A client is not told which commands are durable and need not
// know: it completes a command by its number, wherever the reply arrives. A batch changes no
// state and is of no tick. The trace has no entry for the batch itself, only one for each command
// it completes. A reply in a batch names the tick that answered its command, which a client does
// not act on.
//
// A shard does not wait for its journal before it sends a frame. One that is killed starts again
// at the last tick its journal has: the baseline after a new stream epoch can be of a lower tick
// than the state the client dropped, and the reply a client holds to a command that is not
// durable can be of a tick that is gone. The client keeps that outcome and does not send the
// command again. A durable command is never in that case: without its reply it goes again.
//
// # Goodbyes
//
// A shard that ends a session it accepted says why in a last message, a Goodbye. The goodbye is
// the verdict: the client ends the stream when it reads one, by the reason, and nothing that
// follows on the stream changes that, not a message, not the stream's end. The table under "How a stream ends" in
// FRAME.md says what each reason means: replaced is the end above (superseded, the waiting
// commands fail); lagged, stalled and stopping are ends after which a new stream may be opened at
// once (unavailable); flooded, no reason and a reason the client does not know are ends after
// which it must not open one by itself (failed). After the last two the waiting commands wait,
// as after any end but the first.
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
	// token is the reconnect token of the last accepted hello.
	token []byte

	ready      bool
	tick       uint64
	tables     map[uint32]map[cardinal.Entity]string
	singletons map[uint32]string

	nextSeq uint64
	// pending holds the ClientMessage of every command that waits for a reply, by its number.
	pending map[uint64][]byte
	// sent holds the messages the client sent by itself since Sent was last called.
	sent  [][]byte
	trace []string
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
		pending:    make(map[uint64][]byte),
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
// the stream epoch and the reconnect token it last saw. A client that has seen none sends the
// token field with no bytes in it, which asks the shard for a sequence space of its own. The
// commands that wait for a reply go on waiting.
func (c *Client) Connect() []byte {
	c.helloSeen, c.baselineOpen = false, false

	hash := c.cat.SchemaHash()
	hello := &cardinalv2.ClientHello{
		ProtocolEpoch:  c.cat.Epoch(),
		SchemaHash:     hash[:],
		ReconnectToken: []byte{},
	}

	if c.haveEpoch {
		hello.StreamEpoch = c.streamEpoch
		hello.ReconnectToken = append(hello.ReconnectToken, c.token...)
	}

	c.setStatus(statusConnecting)

	return marshal(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: hello}})
}

// Send sends a command and returns the ClientMessage that carries it. It returns ErrNotSent
// before the shard has accepted the client's hello, and ErrBacklog when the command's number
// would be Window or more above that of the oldest command without a reply: the client sends
// nothing then, the number is not spent, and the trace says so.
func (c *Client) Send(body any) ([]byte, error) {
	if c.status != statusSyncing && c.status != statusLive {
		return nil, ErrNotSent
	}

	id, payload, err := Encode(c.cat, body)
	if err != nil {
		return nil, err
	}

	if c.backlogged() {
		c.notef("unsent %d", codeBacklog)

		return nil, ErrBacklog
	}

	seq := c.nextSeq
	c.nextSeq++

	command := &cardinalv2.Command{Seq: seq, TypeId: id, Payload: payload}
	message := marshal(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{Command: command}})
	c.pending[seq] = message

	return message, nil
}

// backlogged reports whether the next number is Window or more above the oldest unanswered one.
func (c *Client) backlogged() bool {
	if len(c.pending) == 0 {
		return false
	}

	return c.nextSeq-slices.Min(slices.Collect(maps.Keys(c.pending))) >= Window
}

// Would returns the ClientMessage Send would send for body now, without sending it: what a
// scenario writes down for a command the client must refuse.
func (c *Client) Would(body any) ([]byte, error) {
	id, payload, err := Encode(c.cat, body)
	if err != nil {
		return nil, err
	}

	command := &cardinalv2.Command{Seq: c.nextSeq, TypeId: id, Payload: payload}

	return marshal(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{Command: command}}), nil
}

// Close ends the stream, as the shard or the network does. The commands that wait for a reply go
// on waiting: the next stream says whether the shard still knows them.
func (c *Client) Close() {
	if !c.open() {
		return
	}

	c.setStatus(statusDisconnected)
}

// Superseded ends the stream the way the shard does for a session that a newer session of the
// same identity replaced. The commands that wait for a reply fail: this client will not open
// another stream by itself, so nothing would ever answer them.
func (c *Client) Superseded() {
	if !c.open() {
		return
	}

	c.setStatus(statusSuperseded)
	c.failPending(codeSuperseded)
}

// Abandon gives up every command that waits for a reply, as an application does that will not
// wait for the next stream: each fails with the client's own code, and none is sent again.
func (c *Client) Abandon() {
	c.failPending(codeDisconnected)
}

// Sent returns the messages the client has sent by itself since the last call: the commands it
// sent again after a hello.
func (c *Client) Sent() [][]byte {
	sent := c.sent
	c.sent = nil

	return sent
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
	case *cardinalv2.ServerMessage_Replies:
		// A ReplyBatch completes commands as the replies of a frame do, and does nothing else.
		// Like a frame, it breaks the protocol anywhere but after a complete baseline: before the
		// hello, before the baseline, and between the parts of one.
		if ok = c.status == statusLive; ok {
			c.replies(kind.Replies.GetReplies())
		}
	case *cardinalv2.ServerMessage_Goodbye:
		c.goodbye(kind.Goodbye)
	}

	if !ok {
		c.fault()
	}
}

// The ends a goodbye's reason means, as the trace spells them: see "Goodbyes" under [Client].
const (
	endSuperseded  = "superseded"
	endUnavailable = "unavailable"
	endFailed      = "failed"
)

// goodbye ends the stream by the shard's reason: see "Goodbyes" under [Client].
func (c *Client) goodbye(goodbye *cardinalv2.Goodbye) {
	end := endFailed

	//nolint:exhaustive // no reason, flooded, and every reason this client does not know, are failed
	switch goodbye.GetReason() {
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED:
		end = endSuperseded
	case cardinalv2.GoodbyeReason_GOODBYE_REASON_LAGGED, cardinalv2.GoodbyeReason_GOODBYE_REASON_STALLED,
		cardinalv2.GoodbyeReason_GOODBYE_REASON_STOPPING:
		end = endUnavailable
	}

	c.notef("goodbye %d %s", int32(goodbye.GetReason()), end)

	if end == endSuperseded {
		c.setStatus(statusSuperseded)
		c.failPending(codeSuperseded)

		return
	}

	c.setStatus(statusDisconnected)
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

	// The rows of the table under "Reconnecting" in FRAME.md. A client that held nothing is in
	// none of them: it has no state to drop and no command that waits.
	held := c.haveEpoch
	sameEpoch := held && hello.GetStreamEpoch() == c.streamEpoch
	sameToken := held && bytes.Equal(hello.GetReconnectToken(), c.token)
	// The shard goes on in the sequence space the client was in: under the stream epoch the client
	// held, or under another one when the token has bytes in it. A token with no bytes names no
	// space that outlives a process.
	kept := sameToken && (sameEpoch || len(c.token) != 0)

	c.streamEpoch, c.haveEpoch, c.tickRate = hello.GetStreamEpoch(), true, hello.GetTickRate()
	c.token = bytes.Clone(hello.GetReconnectToken())

	switch {
	case held && !sameEpoch:
		// Another process of the shard: it stopped or was killed, and started from its journal.
		// The state goes whatever the token, and the baseline that follows is what the journal kept.
		c.clear()
		c.ready, c.tick = false, 0

		if !kept {
			// The shard does not remember this client's numbers: its journal does not hold the
			// client's sequence space.
			c.nextSeq = 1
			c.failPending(codeStreamEpochChanged)
		}

		c.notef("epoch")
	case held && !kept:
		// Another sequence space: the shard does not remember this client's numbers. The state is
		// still of this stream epoch, and the baseline that follows replaces it as ever.
		c.nextSeq = 1
		c.failPending(codeSequenceLost)
		c.notef("space")
	}

	// The shard remembers the numbers of the commands that still wait, or the client has none:
	// each goes again, oldest first, under the number it had. They go before the client reports
	// that it can send, so that no new command can get ahead of them.
	for _, seq := range slices.Sorted(maps.Keys(c.pending)) {
		c.sent = append(c.sent, c.pending[seq])
		c.notef("resend %d", seq)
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

	// The parts of one baseline are of one tick.
	if c.baselineOpen && b.GetTick() != c.tick {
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
			// Generations start at 1: a key with generation 0 names no entity.
			if t.GetGenerations()[i] == 0 {
				return false
			}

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
