package isc

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"buf.build/go/protovalidate"

	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// ErrEnvelope reports bytes that are not an inter-shard envelope.
var ErrEnvelope = errors.New("isc: malformed envelope")

// ErrAddress reports an address that is not "<project>.<shard>" in the characters pkg/micro
// allows, and so cannot be part of a subject.
var ErrAddress = errors.New("isc: invalid shard address")

// The subject tokens that follow a shard's address. A message for a shard travels on
// "<to>.inbox.<from>" and a dead letter is kept on "<to>.dead.<from>". The legacy inter-shard
// commands of pkg/micro use "<to>.isc.<name>.<from>", which neither overlaps.
const (
	inboxEndpoint = "inbox"
	deadEndpoint  = "dead"
)

// The headers of a dead letter. The body is the bytes that could not be applied.
const (
	// HeaderDeadReason is the header of a dead letter that holds the [DeadReason].
	HeaderDeadReason = "Isc-Dead-Reason"
	// HeaderDeadDetail is the header that holds the error or the reply behind the reason.
	HeaderDeadDetail = "Isc-Dead-Detail"
	// HeaderDeadSubject is the header that holds the subject the message arrived on, or for a
	// dropped message the subject it was refused on.
	HeaderDeadSubject = "Isc-Dead-Subject"
	// HeaderDeadBytes is the header of a dead letter whose body was left out because the broker
	// would not take it: the size of the body that was.
	HeaderDeadBytes = "Isc-Dead-Bytes"
)

// The fields of an encoded envelope. Numbers are never reused.
const (
	envFrom    = 1
	envTo      = 2
	envHistory = 3
	envTick    = 4
	envSeq     = 5
	envType    = 6
	envBody    = 7
	envEpoch   = 8
	envSchema  = 9
)

// Envelope is what one shard sends another: the message, who posted it and under which ID, and
// the name of its type. It is a proto3 message; a field that is zero is not written.
type Envelope struct {
	// From and To are the addresses of the posting shard and of the shard it posted to.
	From cardinal.Address
	To   cardinal.Address
	// History names the life of the sender's journal the ID belongs to.
	History uint64
	// ID is the message's outbox ID in that history.
	ID cardinal.OutboxID
	// Type is the wire name of the message's type, "<module>.<TypeName>". The receiver looks its
	// own command of that name up: type IDs are per shard and mean nothing to another.
	Type string
	// Body is the message, encoded by the sender's codec. It aliases the decoded bytes.
	Body []byte
	// Epoch and Schema are the protocol epoch and schema hash of the sender's lock. They are for
	// diagnostics only: nothing is refused on them.
	Epoch  uint32
	Schema []byte
}

// BrokerID returns the message's ID at the broker: "<address>/<history>/<tick>/<seq>". It is the
// same for every publish of the same message, in any life of the sender's process.
func (e *Envelope) BrokerID() string {
	return brokerID(e.From, e.History, e.ID)
}

func brokerID(from cardinal.Address, history uint64, id cardinal.OutboxID) string {
	return string(from) + "/" + strconv.FormatUint(history, 10) + "/" + id.String()
}

// appendEnvelope appends the envelope of one posted message to b. The body is written straight
// from the value at msg.Body: nothing is copied twice.
func appendEnvelope(
	b []byte, from cardinal.Address, history uint64, msg *cardinal.OutboxMessage, codec *wire.RowCodec,
	epoch uint32, schema []byte,
) []byte {
	b = wire.AppendString(b, envFrom, from)
	b = wire.AppendString(b, envTo, msg.To)
	b = wire.AppendFixed64(b, envHistory, history)
	b = wire.AppendUint(b, envTick, msg.ID.Tick)
	b = wire.AppendUint(b, envSeq, msg.ID.Seq)
	b = wire.AppendString(b, envType, msg.Entry.Name)

	b, start := wire.BeginMessage(b, envBody)
	b = codec.Append(b, msg.Body)
	b = wire.EndField(b, envBody, start)

	b = wire.AppendUint(b, envEpoch, epoch)

	return wire.AppendByteArray(b, envSchema, schema)
}

// DecodeEnvelope reads an envelope. Body and Schema alias data.
func DecodeEnvelope(data []byte) (Envelope, error) {
	var env Envelope

	r := wire.NewReader(data)

	for r.Next() {
		switch r.Num() {
		case envFrom:
			env.From = wire.ReadString[cardinal.Address](&r)
		case envTo:
			env.To = wire.ReadString[cardinal.Address](&r)
		case envHistory:
			env.History = wire.ReadFixed64[uint64](&r)
		case envTick:
			env.ID.Tick = wire.ReadUint[cardinal.TickNum](&r)
		case envSeq:
			env.ID.Seq = wire.ReadUint[uint32](&r)
		case envType:
			env.Type = wire.ReadString[string](&r)
		case envBody:
			env.Body = r.Bytes()
		case envEpoch:
			env.Epoch = wire.ReadUint[uint32](&r)
		case envSchema:
			env.Schema = r.Bytes()
		default:
			r.Skip()
		}
	}

	if err := r.Err(); err != nil {
		return Envelope{}, fmt.Errorf("%w: %w", ErrEnvelope, err)
	}

	// No tick posts as tick 0, so an ID without a tick was never an outbox ID.
	if env.From == "" || env.Type == "" || env.ID.Tick == 0 {
		return Envelope{}, fmt.Errorf("%w: it names no sender, no type or no tick", ErrEnvelope)
	}

	return env, nil
}

// route is where a shard's messages go at the broker.
type route struct {
	addr *micro.ServiceAddress
	// stream and deadStream are the names of the shard's inbox and dead-letter streams.
	stream     string
	deadStream string
}

// parseAddress checks that addr can be part of a subject and returns its route.
func parseAddress(addr cardinal.Address) (route, error) {
	parsed, err := micro.ParseAddress(string(addr))
	if err != nil {
		return route{}, fmt.Errorf("%w: %q", ErrAddress, addr)
	}

	if err := protovalidate.Validate(parsed); err != nil {
		return route{}, fmt.Errorf("%w: %q: %w", ErrAddress, addr, err)
	}

	// A project name has no underscore, so joining the two parts with one loses nothing.
	name := parsed.GetProject() + "_" + parsed.GetServiceId()

	return route{addr: parsed, stream: "ISC_" + name, deadStream: "ISC_DEAD_" + name}, nil
}

// inboxSubject is the subject a message from one shard to another travels on.
func inboxSubject(to route, from cardinal.Address) string {
	return micro.Endpoint(to.addr, inboxEndpoint+"."+string(from))
}

// deadSubject is the subject a dead letter of the shard at to, sent by from, is kept on.
func deadSubject(to route, from string) string {
	return micro.Endpoint(to.addr, deadEndpoint+"."+from)
}

// senderOf returns the sender's address from an inbox subject of the shard at to, and whether
// the subject is one.
func senderOf(to route, subject string) (cardinal.Address, bool) {
	rest, ok := strings.CutPrefix(subject, micro.Endpoint(to.addr, inboxEndpoint)+".")
	if !ok || rest == "" {
		return "", false
	}

	return cardinal.Address(rest), true
}
