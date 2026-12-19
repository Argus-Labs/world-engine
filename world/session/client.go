package session

import (
	"context"
	"fmt"
	"time"
	"unsafe"

	"github.com/gorilla/websocket"

	"github.com/argus-labs/world-engine/world/msgpack"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

// ClientOptions configures [Dial] and [ConnectTransport].
type ClientOptions struct {
	SchemaHash     string
	SchemaRevision uint64
	AcceptedHashes []string
	AuthToken      string
	DevPlayer      string
	HelloTimeout   time.Duration
}

// Client is a Go WebSocket client speaking Slim v4 (used by tests, conformance, and tools).
type Client struct {
	tr      Transport
	mirror  *worldsync.Mirror
	hello   worldsync.DecodedHello
	nextSeq uint64
}

// Dial connects to a Slim v4 WebSocket URL (e.g. "ws://127.0.0.1:8080/ws"), performs ClientHello
// handshake, and reads the initial Baseline before returning.
func Dial(ctx context.Context, wsURL string, opts ClientOptions) (*Client, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}

	conn, resp, err := dialer.DialContext(ctx, wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		return nil, fmt.Errorf("session: dial %s: %w", wsURL, err)
	}

	return ConnectTransport(NewWSTransport(conn), opts)
}

// ConnectTransport runs the Slim v4 handshake and baseline read over an existing [Transport].
func ConnectTransport(tr Transport, opts ClientOptions) (*Client, error) {
	timeout := opts.HelloTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	helloBytes := worldsync.EncodeClientHello(
		opts.SchemaHash, opts.SchemaRevision, opts.AcceptedHashes, opts.AuthToken, opts.DevPlayer,
	)
	if err := tr.Send(helloBytes, timeout); err != nil {
		_ = tr.Close(0, "")
		return nil, fmt.Errorf("session: send hello: %w", err)
	}

	raw, err := tr.Recv(time.Now().Add(timeout))
	if err != nil {
		return nil, wrapCloseErr(err)
	}

	hello, err := worldsync.DecodeServerHello(raw)
	if err != nil {
		_ = tr.Close(0, "")
		return nil, err
	}

	if hello.Status != worldsync.HelloOK {
		end, code := EndOfHelloStatus(hello.Status)
		// Drain close frame if server closed right after hello.
		if _, cerr := tr.Recv(time.Now().Add(time.Second)); cerr != nil {
			if c, _, ok := CloseCodeOf(cerr); ok {
				code = c
				end = EndOfCloseCode(c)
			}
		}

		_ = tr.Close(0, "")

		return nil, &CloseError{End: end, Code: code, Message: hello.Message}
	}

	c := &Client{
		tr:     tr,
		mirror: worldsync.NewMirror(),
		hello:  hello,
	}

	// Read initial Baseline or CompressedBaseline.
	baseRaw, err := tr.Recv(time.Now().Add(timeout))
	if err != nil {
		return nil, wrapCloseErr(err)
	}

	kind, _, err := c.mirror.ApplyFrame(baseRaw)
	if err != nil {
		_ = tr.Close(0, "")
		return nil, err
	}

	if kind != worldsync.ServerFrameBaseline && kind != worldsync.ServerFrameCompressedBaseline {
		_ = tr.Close(0, "")
		return nil, fmt.Errorf("session: expected baseline frame, got kind %d", kind)
	}

	return c, nil
}

// Hello returns the ServerHello received during handshake.
func (c *Client) Hello() worldsync.DecodedHello { return c.hello }

// Mirror returns the client's replicated state [worldsync.Mirror].
func (c *Client) Mirror() *worldsync.Mirror { return c.mirror }

// Send encodes body with MessagePack and sends it as a single-command batch, returning its seq.
func Send[T any](c *Client, wireName string, body T) (uint64, error) {
	coder, err := msgpack.CompileTyped[T]()
	if err != nil {
		return 0, err
	}

	payload := coder.Append(nil, unsafe.Pointer(&body))

	return c.SendRaw(msgpack.TypeID(wireName), payload)
}

// SendRaw sends an already-encoded command payload under typeID and returns its seq.
func (c *Client) SendRaw(typeID uint32, payload []byte) (uint64, error) {
	c.nextSeq++
	seq := c.nextSeq
	batch := worldsync.EncodeCommandBatch([]worldsync.WireCommand{
		{Seq: seq, TypeID: typeID, Payload: payload},
	})

	if err := c.tr.Send(batch, 5*time.Second); err != nil {
		return 0, err
	}

	return seq, nil
}

// NextTick reads and applies the next Tick frame before deadline. If the server ends the session,
// NextTick returns a [*CloseError] with the mapped [StreamEnd].
func (c *Client) NextTick(deadline time.Time) (worldsync.DecodedTick, error) {
	raw, err := c.tr.Recv(deadline)
	if err != nil {
		return worldsync.DecodedTick{}, wrapCloseErr(err)
	}

	if reason, msg, gErr := worldsync.DecodeGoodbye(raw); gErr == nil {
		end := EndOfGoodbye(reason)
		code := 0

		if _, cerr := c.tr.Recv(time.Now().Add(time.Second)); cerr != nil {
			if cc, _, ok := CloseCodeOf(cerr); ok {
				code = cc
				end = EndOfCloseCode(cc)
			}
		}

		return worldsync.DecodedTick{}, &CloseError{End: end, Code: code, Message: msg}
	}

	_, dt, err := c.mirror.ApplyFrame(raw)
	if err != nil {
		return worldsync.DecodedTick{}, err
	}

	return dt, nil
}

// Close closes the client connection cleanly.
func (c *Client) Close() error {
	return c.tr.Close(websocket.CloseNormalClosure, "")
}

func wrapCloseErr(err error) error {
	if code, reason, ok := CloseCodeOf(err); ok {
		return &CloseError{End: EndOfCloseCode(code), Code: code, Message: reason}
	}

	return &CloseError{End: EndClosed, Message: err.Error()}
}
