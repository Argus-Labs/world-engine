package wire

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// The fields of an encoded acknowledgement.
const (
	ackTickField = 1
	ackSeqField  = 2
)

// AppendOutboxAck appends the encoding of an acknowledgement to dst.
//
// [cardinal.OutboxAck] is the one input a shard takes that is not a registered type: it has no
// type ID, no entry in a [Catalog] and no message in the game's .proto file. Whatever records a
// shard's inputs writes an acknowledgement with this function and reads it back with
// [DecodeOutboxAck], under a marker of its own that tells it from a command or a signal.
//
// The encoding is a proto3 message with two varint fields, the tick of the acknowledged message's
// ID as field 1 and its sequence number as field 2, and follows the rules every other value does:
// a zero is not written.
func AppendOutboxAck(dst []byte, ack cardinal.OutboxAck) []byte {
	dst = AppendUint(dst, ackTickField, ack.ID.Tick)

	return AppendUint(dst, ackSeqField, ack.ID.Seq)
}

// DecodeOutboxAck reads an acknowledgement written by [AppendOutboxAck]. It accepts any valid
// proto3 encoding of the message and returns an error wrapping [ErrMalformed] for anything else.
func DecodeOutboxAck(data []byte) (cardinal.OutboxAck, error) {
	var ack cardinal.OutboxAck

	r := NewReader(data)

	for r.Next() {
		switch r.Num() {
		case ackTickField:
			ack.ID.Tick = ReadUint[cardinal.TickNum](&r)
		case ackSeqField:
			ack.ID.Seq = ReadUint[uint32](&r)
		default:
			r.Skip()
		}
	}

	if err := r.Err(); err != nil {
		return cardinal.OutboxAck{}, err
	}

	return ack, nil
}
