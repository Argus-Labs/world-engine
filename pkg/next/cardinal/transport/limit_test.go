package transport_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// TestOversizedMessagesAreRefused: a message larger than Options.MaxMessageBytes is refused with
// CodeResourceExhausted by every session RPC, in the Connect protocol and in gRPC, whether it is
// that large as sent or only once inflated. A caller needs no session to be refused, and the shard
// never holds the message: a gzip bomb, a body within the limit that inflates to many times it,
// costs the shard a few times the limit in allocations, not what it inflates to.
func TestOversizedMessagesAreRefused(t *testing.T) {
	// Not parallel: the allocations are counted for the whole process.
	h := newHarness(t, nil)

	const (
		limit = transport.DefaultMaxMessageBytes
		// inflated is what a bomb inflates to. A handler that inflated it would allocate at least
		// as much.
		inflated = 256 * limit
		// perBomb bounds what one bomb may cost in allocations, the test's client included: the
		// message buffers grow to the limit, and the race detector's pools keep fewer of them.
		perBomb = 32 * limit
	)

	epoch, hash := h.catalog.Epoch(), h.catalog.SchemaHash()

	// The hello of an opened session is one the shard accepts. An oversized hello is refused
	// before it is read, whatever hash it would have held.
	hello, err := proto.Marshal(&cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{
		Hello: &cardinalv2.ClientHello{ProtocolEpoch: epoch, SchemaHash: hash[:]},
	}})
	require.NoError(t, err)

	// Each RPC with the head of a message whose last field, of bytes, holds n more bytes. The
	// field numbers are the ones of session.proto and frame.proto.
	rpcs := []struct {
		name      string
		procedure string
		head      func(n int) []byte
		// opened says the oversized message follows a hello, on a session that is open.
		opened bool
	}{
		{"open-hello", cardinalv2connect.SessionServiceOpenProcedure, func(n int) []byte {
			return nest(1, helloHead(epoch, n), n) // ClientMessage.hello
		}, false},
		{"open-command", cardinalv2connect.SessionServiceOpenProcedure, func(n int) []byte {
			return nest(2, commandHead(h.putID, n), n) // ClientMessage.command
		}, true},
		{"subscribe", cardinalv2connect.SessionServiceSubscribeProcedure, func(n int) []byte {
			return nest(1, helloHead(epoch, n), n) // SubscribeRequest.hello
		}, false},
		{"send", cardinalv2connect.SessionServiceSendProcedure, func(n int) []byte {
			return nest(1, commandHead(h.putID, n), n) // SendRequest.commands
		}, false},
	}

	type attempt struct {
		name      string
		procedure string
		grpc      bool
		gzipped   bool
		messages  [][]byte
	}

	// Every body is built before anything is counted: a bomb is gzipped as it is written, and
	// never held inflated.
	var oversized, bombs []attempt

	for _, grpc := range []bool{false, true} {
		protocol := "connect"
		if grpc {
			protocol = "grpc"
		}

		for _, rpc := range rpcs {
			var before, gzippedBefore [][]byte
			if rpc.opened {
				before, gzippedBefore = [][]byte{hello}, [][]byte{gzipZeros(t, hello, 0)}
			}

			oversized = append(oversized, attempt{
				name: protocol + "-" + rpc.name + "-oversized", procedure: rpc.procedure, grpc: grpc,
				messages: append(slices.Clone(before), append(rpc.head(limit), make([]byte, limit)...)),
			})

			bomb := gzipZeros(t, rpc.head(inflated), inflated)
			require.Less(t, len(bomb), limit, "a bomb that is oversized as sent tests nothing more")

			bombs = append(bombs, attempt{
				name: protocol + "-" + rpc.name + "-bomb", procedure: rpc.procedure, grpc: grpc, gzipped: true,
				messages: append(gzippedBefore, bomb),
			})
		}
	}

	refused := func(t *testing.T, a attempt) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		err := rawCall(ctx, h, a.procedure, a.name, a.grpc, a.gzipped, a.messages)
		requireCode(t, connect.CodeResourceExhausted, err)
	}

	for _, a := range oversized {
		t.Run(a.name, func(t *testing.T) { refused(t, a) })
	}

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	for _, a := range bombs {
		t.Run(a.name, func(t *testing.T) { refused(t, a) })
	}

	runtime.ReadMemStats(&after)

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d bombs of %d MiB each allocated %.1f MiB", len(bombs), inflated>>20, float64(allocated)/(1<<20))
	assert.Less(t, allocated, uint64(len(bombs)*perBomb),
		"the shard allocated what the bombs inflate to, or a good part of it")
}

// nest returns the head of field num, a nested message whose body is head followed by n bytes.
func nest(num protowire.Number, head []byte, n int) []byte {
	b := protowire.AppendTag(nil, num, protowire.BytesType)
	b = protowire.AppendVarint(b, uint64(len(head)+n))

	return append(b, head...)
}

// helloHead returns the head of a ClientHello whose schema hash is the n bytes that follow it.
func helloHead(epoch uint32, n int) []byte {
	b := protowire.AppendTag(nil, 1, protowire.VarintType) // protocol_epoch
	b = protowire.AppendVarint(b, uint64(epoch))
	b = protowire.AppendTag(b, 2, protowire.BytesType) // schema_hash

	return protowire.AppendVarint(b, uint64(n))
}

// commandHead returns the head of a Command whose payload is the n bytes that follow it.
func commandHead(typeID uint32, n int) []byte {
	b := protowire.AppendTag(nil, 1, protowire.VarintType) // seq
	b = protowire.AppendVarint(b, 1)
	b = protowire.AppendTag(b, 2, protowire.VarintType) // type_id
	b = protowire.AppendVarint(b, uint64(typeID))
	b = protowire.AppendTag(b, 3, protowire.BytesType) // payload

	return protowire.AppendVarint(b, uint64(n))
}

// gzipZeros returns head followed by n zero bytes, gzipped, without ever holding the n bytes. A
// gzip stream may be several members one after another, so the member of a MiB of zeros is
// compressed once and repeated.
func gzipZeros(t *testing.T, head []byte, n int) []byte {
	t.Helper()

	const chunk = 1 << 20

	member := func(data []byte) []byte {
		var out bytes.Buffer

		w, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
		require.NoError(t, err)

		_, err = w.Write(data)
		require.NoError(t, err)
		require.NoError(t, w.Close())

		return out.Bytes()
	}

	out := member(head)

	zeros := member(make([]byte, chunk))
	for ; n >= chunk; n -= chunk {
		out = append(out, zeros...)
	}

	return append(out, member(make([]byte, n))...)
}

// rawCall sends messages, already encoded, to procedure as the given player, and returns how the
// call ended. A gzipped call sends them as compressed messages, which they must already be.
func rawCall(
	ctx context.Context, h *harness, procedure, player string, grpc, gzipped bool, messages [][]byte,
) error {
	opts := []connect.ClientOption{connect.WithCodec(rawCodec{})}
	if grpc {
		opts = append(opts, connect.WithGRPC())
	}

	if gzipped {
		opts = append(opts,
			connect.WithAcceptCompression("gzip",
				func() connect.Decompressor { return &gzip.Reader{} },
				func() connect.Compressor { return &asIs{} },
			),
			connect.WithSendCompression("gzip"),
		)
	}

	httpClient := &http.Client{Transport: h2cTransport(h.t, 0)}
	client := connect.NewClient[rawMessage, rawMessage](httpClient, h.http.URL+procedure, opts...)

	switch procedure {
	case cardinalv2connect.SessionServiceSendProcedure:
		req := connect.NewRequest(&rawMessage{data: messages[0]})
		req.Header().Set(transport.DevPlayerIDHeader, player)

		_, err := client.CallUnary(ctx, req)

		return err
	case cardinalv2connect.SessionServiceSubscribeProcedure:
		req := connect.NewRequest(&rawMessage{data: messages[0]})
		req.Header().Set(transport.DevPlayerIDHeader, player)

		stream, err := client.CallServerStream(ctx, req)
		if err != nil {
			return err
		}

		defer stream.Close()

		for stream.Receive() {
			// The messages are read only to reach the end of the stream.
		}

		return stream.Err()
	default:
		stream := client.CallBidiStream(ctx)
		stream.RequestHeader().Set(transport.DevPlayerIDHeader, player)

		for _, msg := range messages {
			// A send that fails says only that the stream is over: Receive says why.
			if stream.Send(&rawMessage{data: msg}) != nil {
				break
			}
		}

		_ = stream.CloseRequest()

		defer stream.CloseResponse()

		for {
			if _, err := stream.Receive(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}

				return err
			}
		}
	}
}

// rawMessage is a message in its wire encoding, sent as it is.
type rawMessage struct {
	data []byte
}

// rawCodec writes a rawMessage as its bytes and reads one as a copy of them.
type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }

func (rawCodec) Marshal(msg any) ([]byte, error) {
	raw, ok := msg.(*rawMessage)
	if !ok {
		return nil, fmt.Errorf("cannot encode a %T", msg)
	}

	return raw.data, nil
}

func (rawCodec) Unmarshal(data []byte, msg any) error {
	raw, ok := msg.(*rawMessage)
	if !ok {
		return fmt.Errorf("cannot decode a %T", msg)
	}

	raw.data = slices.Clone(data)

	return nil
}

// asIs is a compressor that writes what it is given as it is: the messages a gzipped rawCall
// sends are gzipped already, so that a bomb never has to be held inflated to be sent.
type asIs struct {
	w io.Writer
}

func (a *asIs) Write(p []byte) (int, error) { return a.w.Write(p) }
func (a *asIs) Close() error                { return nil }
func (a *asIs) Reset(w io.Writer)           { a.w = w }
