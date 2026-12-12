package isc

import (
	"fmt"
	"reflect"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// DefaultMaxPayload is the largest message a NATS server takes unless its max_payload says
// otherwise. It is the OutboxLimits.MessageBytes of a shard whose broker keeps the default.
const DefaultMaxPayload = 1 << 20

// historyDigits is the room the size of a message leaves for its history number in the broker
// ID: the most decimal digits a uint64 has. The number is the journal's, and the size must not
// depend on which journal the shard runs on.
const historyDigits = 20

// The parts of the header block a publish with a broker ID sends: the version line, the one
// header, and the blank line that ends the block.
const (
	headerVersion = len("NATS/1.0\r\n")
	headerMsgID   = len("Nats-Msg-Id") + len(": ") + len("\r\n")
	headerEnd     = len("\r\n")
)

// Sizer returns the cardinal.OutboxSizer of a shard at addr whose messages travel through a
// [Link]: it measures a message as the link publishes it, the complete envelope and the header
// that carries its broker ID, which is what the broker compares with its max_payload. Set it as
// ShardOptions.Outbox.Size with MessageBytes at the broker's limit, and a message the broker would
// refuse is refused when it is posted instead, in the tick that posts it.
//
// lock is the text of the cardinal.lock the shard's catalog is bound to, and codecs the generated
// codecs the host binds it with. The size depends on them, on addr and on the message alone:
// the broker ID's history number is counted at its widest.
func Sizer(addr cardinal.Address, lock string, codecs ...wire.Generated) cardinal.OutboxSizer {
	return func(schema []cardinal.SchemaEntry) (func(cardinal.OutboxMessage) int, error) {
		catalog, err := wire.BindText(schema, lock, codecs...)
		if err != nil {
			return nil, fmt.Errorf("isc: size messages: %w", err)
		}

		hash := catalog.SchemaHash()
		m := &measure{
			addr: addr, epoch: catalog.Epoch(), schema: hash[:],
			codecs: make(map[reflect.Type]*wire.RowCodec),
		}

		for i := range schema {
			if schema[i].Kind != cardinal.KindOutbox {
				continue
			}

			bound, ok := catalog.ByType(schema[i].Type)
			if !ok {
				return nil, fmt.Errorf("isc: size messages: the catalog does not hold %s", schema[i].Name)
			}

			m.codecs[schema[i].Type] = bound.Codec
		}

		return m.size, nil
	}
}

// measure sizes messages for one shard. It is used from the goroutine that ticks the shard.
type measure struct {
	addr   cardinal.Address
	epoch  uint32
	schema []byte
	codecs map[reflect.Type]*wire.RowCodec
	// buf is where an envelope is written to be measured.
	buf []byte
}

func (m *measure) size(msg cardinal.OutboxMessage) int {
	// The history is fixed64 in the envelope: its value does not change the size.
	m.buf = appendEnvelope(m.buf[:0], m.addr, 1, &msg, m.codecs[msg.Entry.Type], m.epoch, m.schema)

	return len(m.buf) + headerBytes(m.addr, msg.ID)
}

// headerBytes is the size of the header block of a message with this ID from the shard at addr,
// with the history at its widest.
func headerBytes(addr cardinal.Address, id cardinal.OutboxID) int {
	// "<address>/<history>/<tick>/<seq>"
	brokerID := len(addr) + 1 + historyDigits + 1 + decimalDigits(uint64(id.Tick)) + 1 + decimalDigits(uint64(id.Seq))

	return headerVersion + headerMsgID + brokerID + headerEnd
}

// decimalDigits is how many digits n has in decimal.
func decimalDigits(n uint64) int {
	const ten = 10

	digits := 1
	for ; n >= ten; n /= ten {
		digits++
	}

	return digits
}
