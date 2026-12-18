package session

import (
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
)

// Message is one message of a session stream that is already in its wire encoding: a
// ServerMessage a sync.Builder produced, or a ClientMessage a Go client built.
//
// The frames of a tick are bytes when the builder hands them over, most of them shared by every
// session. Sending them as a generated message would mean decoding each one in order to encode it
// again, once per session per tick. The session handlers therefore send a Message, and
// [frameCodec] writes its bytes as they are.
type Message struct {
	// Data is the encoded message. A Message that was received owns its Data; one that is sent
	// only borrows it for the call.
	Data []byte
	// rest holds what follows Data when the message is a frame the builder left in pieces: most
	// of a frame is shared by every session and is never joined per session. extra holds any
	// overflow beyond four pieces (e.g. multiple interleaved broadcast/addressed event runs).
	rest  [3][]byte
	extra [][]byte
}

// size returns the length of the encoded message.
func (m *Message) size() int {
	n := len(m.Data)
	for _, part := range m.rest {
		n += len(part)
	}

	for _, part := range m.extra {
		n += len(part)
	}

	return n
}

// appendTo appends the encoded message to dst.
func (m *Message) appendTo(dst []byte) []byte {
	dst = append(dst, m.Data...)
	for _, part := range m.rest {
		dst = append(dst, part...)
	}

	for _, part := range m.extra {
		dst = append(dst, part...)
	}

	return dst
}

const (
	codecProto = "proto"
	codecJSON  = "json"
)

// frameCodec is the Connect codec of the session service. It writes a [Message] as the bytes it
// holds and treats every other message as the stock codec of the same name does, so a client
// built from the generated code cannot tell the difference: the bytes on the wire are the same.
type frameCodec struct {
	name string
}

var (
	_ connect.Codec = frameCodec{}
)

// Name implements connect.Codec.
func (c frameCodec) Name() string {
	return c.name
}

// Marshal implements connect.Codec.
func (c frameCodec) Marshal(msg any) ([]byte, error) {
	return c.MarshalAppend(nil, msg)
}

// MarshalAppend appends the encoding of msg to dst. Connect calls it with a pooled buffer.
func (c frameCodec) MarshalAppend(dst []byte, msg any) ([]byte, error) {
	raw, isRaw := msg.(*Message)

	if c.name == codecJSON {
		typed, err := c.typed(msg, raw, isRaw)
		if err != nil {
			return nil, err
		}

		out, err := protojson.MarshalOptions{}.MarshalAppend(dst, typed)
		if err != nil {
			return nil, fmt.Errorf("transport: encode a message as JSON: %w", err)
		}

		return out, nil
	}

	if isRaw {
		return raw.appendTo(dst), nil
	}

	typed, ok := msg.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("transport: cannot encode a %T", msg)
	}

	out, err := proto.MarshalOptions{}.MarshalAppend(dst, typed)
	if err != nil {
		return nil, fmt.Errorf("transport: encode a message: %w", err)
	}

	return out, nil
}

// typed returns msg as a generated message. A Message on the JSON codec can only be one the
// server sends, since a handler receives the generated ClientMessage.
func (c frameCodec) typed(msg any, raw *Message, isRaw bool) (proto.Message, error) {
	if !isRaw {
		typed, ok := msg.(proto.Message)
		if !ok {
			return nil, fmt.Errorf("transport: cannot encode a %T", msg)
		}

		return typed, nil
	}

	server := new(worldv3.ServerMessage)
	if err := proto.Unmarshal(raw.appendTo(nil), server); err != nil {
		return nil, fmt.Errorf("transport: a frame is not a ServerMessage: %w", err)
	}

	return server, nil
}

// Unmarshal implements connect.Codec. A Message takes a copy of data, which Connect reuses.
func (c frameCodec) Unmarshal(data []byte, msg any) error {
	if raw, ok := msg.(*Message); ok {
		if c.name == codecJSON {
			return fmt.Errorf("transport: a %T cannot be read from JSON", msg)
		}

		raw.Data = append(raw.Data[:0], data...)
		raw.rest = [3][]byte{}
		raw.extra = nil

		return nil
	}

	typed, ok := msg.(proto.Message)
	if !ok {
		return fmt.Errorf("transport: cannot decode a %T", msg)
	}

	if c.name == codecJSON {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, typed); err != nil {
			return fmt.Errorf("transport: decode a JSON message: %w", err)
		}

		return nil
	}

	if err := proto.Unmarshal(data, typed); err != nil {
		return fmt.Errorf("transport: decode a message: %w", err)
	}

	return nil
}

// handlerCodecs installs the session codecs on a handler: binary for every client that matters,
// and JSON so that the Connect protocol's JSON form, which a browser or curl speaks, still works.
func handlerCodecs() connect.HandlerOption {
	return connect.WithHandlerOptions(
		connect.WithCodec(frameCodec{name: codecProto}),
		connect.WithCodec(frameCodec{name: codecJSON}),
	)
}

// clientCodec installs the binary session codec on a client, which lets it send and receive
// [Message] values.
func clientCodec() connect.ClientOption {
	return connect.WithCodec(frameCodec{name: codecProto})
}
