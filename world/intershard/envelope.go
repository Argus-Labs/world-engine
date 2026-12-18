package intershard

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"buf.build/go/protovalidate"

	"github.com/argus-labs/world-engine/internal/micro"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// ErrEnvelope reports bytes that are not an inter-shard envelope.
var ErrEnvelope = errors.New("isc: malformed envelope")

// ErrAddress reports an address that is not "<project>.<shard>" in the characters internal/micro
// allows, and so cannot be part of a subject.
var ErrAddress = errors.New("isc: invalid shard address")

// The subject tokens that follow a shard's address. A durable message travels on
// "<to>.inbox.<from>", a live message on "<to>.live.<from>", and a dead letter on
// "<to>.dead.<from>".
const (
	inboxEndpoint = "inbox"
	liveEndpoint  = "live"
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
	envFrom        = 1
	envTo          = 2
	envHistory     = 3
	envTick        = 4
	envSeq         = 5
	envType        = 6
	envBody        = 7
	envEpoch       = 8
	envSchema      = 9
	envStreamEpoch = 10
	envLive        = 11
)

// Envelope is what one shard sends another: the message, who posted it, whether it is live or
// durable (with its history and epoch-scoped outbox ID), and the wire name of its type. It is a
// proto3 message; a field that is zero is not written.
type Envelope struct {
	// From and To are the addresses of the posting shard and of the shard it posted to.
	From world.Address
	To   world.Address
	// Live is set for an at-most-once message sent with Outbox.SendLive. A live envelope carries
	// no History and no ID, never touches Inbox.Marks or Inbox.Owed, and never sets
	// InputItem.Durable.
	Live bool
	// History names the life of the sender's storage the ID belongs to. Zero for live envelopes.
	History uint64
	// ID is the message's epoch-scoped outbox ID in that history. Zero for live envelopes.
	ID world.OutboxID
	// Type is the wire name of the message's type, "<prefix>.<TypeName>". The receiver looks its
	// own command or input of that name up: type IDs are per shard and mean nothing to another.
	Type string
	// Body is the message, encoded by the sender's codec. It aliases the decoded bytes.
	Body []byte
	// Epoch and Schema are the protocol epoch and schema hash of the sender's lock. They are for
	// diagnostics only: nothing is refused on them.
	Epoch  uint32
	Schema []byte
}

// BrokerID returns a durable message's ID at the broker:
// "<address>/<history>/<epoch>/<tick>/<seq>". It is the same for every publish of the same
// message, in any life of the sender's process. It returns "" for a live envelope, which has no
// durable identity.
func (e *Envelope) BrokerID() string {
	if e.Live {
		return ""
	}

	return brokerID(e.From, e.History, e.ID)
}

func brokerID(from world.Address, history uint64, id world.OutboxID) string {
	return string(from) + "/" + strconv.FormatUint(history, 10) + "/" + id.String()
}

// appendEnvelope appends the envelope of one durable outbox message to b. msg.Payload is already
// encoded with the sender's wire codec.
func appendEnvelope(
	b []byte, from world.Address, history uint64, msg *world.OutboxMessage,
	epoch uint32, schema []byte,
) []byte {
	b = wire.AppendString(b, envFrom, from)
	b = wire.AppendString(b, envTo, msg.To)
	b = wire.AppendFixed64(b, envHistory, history)
	b = wire.AppendUint(b, envStreamEpoch, msg.ID.Epoch)
	b = wire.AppendUint(b, envTick, msg.ID.Tick)
	b = wire.AppendUint(b, envSeq, msg.ID.Seq)
	b = wire.AppendString(b, envType, msg.Entry.Name)
	b = wire.AppendBytes(b, envBody, msg.Payload)
	b = wire.AppendUint(b, envEpoch, epoch)

	return wire.AppendByteArray(b, envSchema, schema)
}

// appendLiveEnvelope appends the envelope of one live (at-most-once) message to b. Live envelopes
// carry no history or outbox ID.
func appendLiveEnvelope(
	b []byte, from world.Address, msg *world.LiveMessage,
	epoch uint32, schema []byte,
) []byte {
	b = wire.AppendString(b, envFrom, from)
	b = wire.AppendString(b, envTo, msg.To)
	b = wire.AppendBool(b, envLive, true)
	b = wire.AppendString(b, envType, msg.Entry.Name)
	b = wire.AppendBytes(b, envBody, msg.Payload)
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
			env.From = wire.ReadString[world.Address](&r)
		case envTo:
			env.To = wire.ReadString[world.Address](&r)
		case envHistory:
			env.History = wire.ReadFixed64[uint64](&r)
		case envStreamEpoch:
			env.ID.Epoch = wire.ReadUint[uint64](&r)
		case envTick:
			env.ID.Tick = wire.ReadUint[world.TickNum](&r)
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
		case envLive:
			env.Live = wire.ReadBool[bool](&r)
		default:
			r.Skip()
		}
	}

	if err := r.Err(); err != nil {
		return Envelope{}, fmt.Errorf("%w: %w", ErrEnvelope, err)
	}

	if env.From == "" || env.Type == "" {
		return Envelope{}, fmt.Errorf("%w: it names no sender or no type", ErrEnvelope)
	}

	if env.Live {
		if env.History != 0 || env.ID != (world.OutboxID{}) {
			return Envelope{}, fmt.Errorf("%w: a live envelope must not carry durable identity", ErrEnvelope)
		}

		return env, nil
	}

	// No tick posts as tick 0, so a durable ID without a tick was never an outbox ID.
	if env.ID.Tick == 0 {
		return Envelope{}, fmt.Errorf("%w: it names no tick", ErrEnvelope)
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
func parseAddress(addr world.Address) (route, error) {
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

// inboxSubject is the subject a durable message from one shard to another travels on.
func inboxSubject(to route, from world.Address) string {
	return micro.Endpoint(to.addr, inboxEndpoint+"."+string(from))
}

// liveSubject is the subject a live (at-most-once) message from one shard to another travels on.
func liveSubject(to route, from world.Address) string {
	return micro.Endpoint(to.addr, liveEndpoint+"."+string(from))
}

// deadSubject is the subject a dead letter of the shard at to, sent by from, is kept on.
func deadSubject(to route, from string) string {
	return micro.Endpoint(to.addr, deadEndpoint+"."+from)
}

// senderOf returns the sender's address from an inbox subject of the shard at to, and whether
// the subject is one.
func senderOf(to route, subject string) (world.Address, bool) {
	rest, ok := strings.CutPrefix(subject, micro.Endpoint(to.addr, inboxEndpoint)+".")
	if !ok || rest == "" {
		return "", false
	}

	return world.Address(rest), true
}

// liveSenderOf returns the sender's address from a live subject of the shard at to, and whether
// the subject is one.
func liveSenderOf(to route, subject string) (world.Address, bool) {
	rest, ok := strings.CutPrefix(subject, micro.Endpoint(to.addr, liveEndpoint)+".")
	if !ok || rest == "" {
		return "", false
	}

	return world.Address(rest), true
}
