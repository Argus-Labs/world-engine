package transport

import (
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// The field numbers of frame.proto that a reply batch is written with.
const (
	fieldMessageReplies = 4 // ServerMessage.replies
	fieldBatchReplies   = 1 // ReplyBatch.replies
	fieldReplySeq       = 1
	fieldReplyCode      = 2
	fieldReplyMessage   = 3
	fieldReplyTick      = 4
)

// appendBatchReply appends one reply to the entries of a ReplyBatch: the reply a tick gave to a
// durable command, with the tick that gave it. A reply in a frame is of the frame's tick; one in
// a batch arrives when that tick is durable, which is later, and says its tick itself.
func appendBatchReply(dst []byte, seq uint64, code cardinalv2.ReplyCode, message string, tick cardinal.TickNum) []byte {
	size := protowire.SizeTag(fieldReplySeq) + protowire.SizeVarint(seq) +
		protowire.SizeTag(fieldReplyCode) + protowire.SizeVarint(uint64(code)) + //nolint:gosec // an enum value
		protowire.SizeTag(fieldReplyTick) + protowire.SizeVarint(uint64(tick))
	if message != "" {
		size += protowire.SizeTag(fieldReplyMessage) + protowire.SizeBytes(len(message))
	}

	dst = protowire.AppendTag(dst, fieldBatchReplies, protowire.BytesType)
	dst = protowire.AppendVarint(dst, uint64(size)) //nolint:gosec // a size
	dst = protowire.AppendTag(dst, fieldReplySeq, protowire.VarintType)
	dst = protowire.AppendVarint(dst, seq)
	dst = protowire.AppendTag(dst, fieldReplyCode, protowire.VarintType)
	dst = protowire.AppendVarint(dst, uint64(code)) //nolint:gosec // an enum value

	if message != "" {
		dst = protowire.AppendTag(dst, fieldReplyMessage, protowire.BytesType)
		dst = protowire.AppendString(dst, message)
	}

	dst = protowire.AppendTag(dst, fieldReplyTick, protowire.VarintType)

	return protowire.AppendVarint(dst, uint64(tick))
}

// appendReplyBatch appends the ServerMessage that carries a ReplyBatch with the given entries,
// which appendBatchReply wrote. Given no buffer, it makes one of the message's size: the message
// outlives the call, and is one allocation.
func appendReplyBatch(dst, entries []byte) []byte {
	if dst == nil {
		dst = make([]byte, 0, protowire.SizeTag(fieldMessageReplies)+protowire.SizeBytes(len(entries)))
	}

	dst = protowire.AppendTag(dst, fieldMessageReplies, protowire.BytesType)

	return protowire.AppendBytes(dst, entries)
}
