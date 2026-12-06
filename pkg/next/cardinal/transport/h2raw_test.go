package transport_test

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The frame types, flags, error codes and settings of HTTP/2 (RFC 9113, sections 6 and 7) that a
// session stream is made of.
const (
	h2Data      = 0x0
	h2Headers   = 0x1
	h2RSTStream = 0x3
	h2Settings  = 0x4
	h2Ping      = 0x6

	h2EndStream  = 0x1
	h2Ack        = 0x1
	h2EndHeaders = 0x4

	h2NoError       = 0x0
	h2InternalError = 0x2
	h2StreamClosed  = 0x5

	// h2InitialWindowSize is the setting that says how much DATA the peer may send on a stream
	// before it is given more window.
	h2InitialWindowSize = 0x4

	h2FrameHeader = 9
	h2Preface     = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	// h2Stream is the one stream an h2Conn opens: a client's first.
	h2Stream = 1
)

// h2Quiet is how long a server is given to send what it would send. A frame a test requires to be
// absent is absent for this long: on a machine so busy that the server needs longer, such a test
// passes for a server that would fail it, and never the other way round.
const h2Quiet = 150 * time.Millisecond

// h2Answer is how long a test waits for a server to end a stream it must end.
const h2Answer = 10 * time.Second

// h2Frame is one frame the server sent on the stream.
type h2Frame struct {
	kind    byte
	flags   byte
	payload []byte
}

// ends reports whether the frame ends the server's half of the stream.
func (f h2Frame) ends() bool {
	return (f.kind == h2Headers || f.kind == h2Data) && f.flags&h2EndStream != 0
}

// String names the frame as the protocol does: "HEADERS+END_STREAM", "RST_STREAM(NO_ERROR)".
func (f h2Frame) String() string {
	end := ""
	if f.ends() {
		end = "+END_STREAM"
	}

	switch f.kind {
	case h2Data:
		return fmt.Sprintf("DATA(%d)%s", len(f.payload), end)
	case h2Headers:
		return "HEADERS" + end
	case h2RSTStream:
		switch code := binary.BigEndian.Uint32(f.payload); code {
		case h2NoError:
			return "RST_STREAM(NO_ERROR)"
		case h2InternalError:
			return "RST_STREAM(INTERNAL_ERROR)"
		case h2StreamClosed:
			return "RST_STREAM(STREAM_CLOSED)"
		default:
			return fmt.Sprintf("RST_STREAM(0x%x)", code)
		}
	default:
		return fmt.Sprintf("frame(0x%x)", f.kind)
	}
}

// h2Conn is an HTTP/2 connection with one stream on it, whose frames the test writes and reads
// itself: a client that sends what it is told when it is told, where a client library decides the
// timing. It keeps every frame the server sends on the stream, in the order the server wrote them.
type h2Conn struct {
	conn      net.Conn
	authority string

	writing sync.Mutex

	mu     sync.Mutex
	frames []h2Frame
	closed bool
}

// dialH2 opens a connection to the server at baseURL, which must speak HTTP/2 without TLS. With
// window, the stream starts with that flow-control window for what the server sends on it, in
// place of HTTP/2's 65,535 bytes: the test never opens the window further, so the server can send
// that many bytes of DATA and no more.
func dialH2(t *testing.T, baseURL string, window ...uint32) *h2Conn {
	t.Helper()

	at, err := url.Parse(baseURL)
	require.NoError(t, err)

	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp", at.Host)
	require.NoError(t, err)

	c := &h2Conn{conn: conn, authority: at.Host}

	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.Write([]byte(h2Preface))
	require.NoError(t, err)

	var settings []byte
	for _, size := range window {
		settings = binary.BigEndian.AppendUint16(settings, h2InitialWindowSize)
		settings = binary.BigEndian.AppendUint32(settings, size)
	}

	c.write(h2Settings, 0, 0, settings)

	go c.read()

	return c
}

// write sends one frame.
func (c *h2Conn) write(kind, flags byte, stream uint32, payload []byte) {
	// A frame's length is three bytes: every frame a test writes is far shorter than that allows.
	length := uint32(len(payload))

	frame := binary.BigEndian.AppendUint32(make([]byte, 0, h2FrameHeader+len(payload)), length<<8)
	frame[3] = kind
	frame = append(frame, flags)
	frame = binary.BigEndian.AppendUint32(frame, stream)
	frame = append(frame, payload...)

	c.writing.Lock()
	defer c.writing.Unlock()

	// A write to a connection the server has closed is what the frames the test then finds, or
	// does not find, tell about.
	_, _ = c.conn.Write(frame)
}

// read keeps the frames the server sends on the stream until the connection ends, and answers the
// server's settings and its pings as a client must.
func (c *h2Conn) read() {
	defer func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
	}()

	header := make([]byte, h2FrameHeader)

	for {
		if _, err := io.ReadFull(c.conn, header); err != nil {
			return
		}

		payload := make([]byte, int(header[0])<<16|int(header[1])<<8|int(header[2]))
		if _, err := io.ReadFull(c.conn, payload); err != nil {
			return
		}

		kind, flags := header[3], header[4]
		stream := binary.BigEndian.Uint32(header[5:]) &^ (1 << 31)

		switch {
		case kind == h2Settings && flags&h2Ack == 0:
			c.write(h2Settings, h2Ack, 0, nil)
		case kind == h2Ping && flags&h2Ack == 0:
			c.write(h2Ping, h2Ack, 0, payload)
		case stream == h2Stream && (kind == h2Data || kind == h2Headers || kind == h2RSTStream):
			c.mu.Lock()
			c.frames = append(c.frames, h2Frame{kind: kind, flags: flags, payload: payload})
			c.mu.Unlock()
		}
	}
}

// request opens the stream: the headers of a POST to path with the given content type, the
// header fields in extra and no credentials, and no end of the stream.
func (c *h2Conn) request(path, contentType string, extra ...string) {
	fields := []string{
		":method", "POST",
		":scheme", "http",
		":path", path,
		":authority", c.authority,
		"content-type", contentType,
		"te", "trailers",
	}
	fields = append(fields, extra...)

	// HPACK (RFC 7541, section 6.2.2): each field as a literal that is not indexed, its name and
	// its value as plain strings.
	var block []byte

	for i := 0; i < len(fields); i += 2 {
		block = append(block, 0x00)
		// HTTP/2 takes a field's name in lower case only.
		block = appendHPACKString(block, strings.ToLower(fields[i]))
		block = appendHPACKString(block, fields[i+1])
	}

	c.write(h2Headers, h2EndHeaders, h2Stream, block)
}

// appendHPACKString appends a string literal that is not Huffman-coded: its length as an integer
// with a prefix of seven bits (RFC 7541, section 5.1), and its bytes.
func appendHPACKString(dst []byte, s string) []byte {
	const (
		prefix = 127
		more   = 128
	)

	if n := len(s); n < prefix {
		dst = append(dst, byte(n))
	} else {
		dst = append(dst, prefix)

		for n -= prefix; n >= more; n >>= 7 {
			dst = append(dst, byte(n%more)|more)
		}

		dst = append(dst, byte(n))
	}

	return append(dst, s...)
}

// data sends one DATA frame on the stream, which ends the client's half of it when end is set.
func (c *h2Conn) data(payload []byte, end bool) {
	var flags byte
	if end {
		flags = h2EndStream
	}

	c.write(h2Data, flags, h2Stream, payload)
}

// sent returns the frames the server has sent on the stream so far.
func (c *h2Conn) sent() []h2Frame {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]h2Frame(nil), c.frames...)
}

// awaitEnd waits until the server has ended its half of the stream or reset it, and reports
// whether it did within h2Answer.
func (c *h2Conn) awaitEnd() bool {
	deadline := time.Now().Add(h2Answer)

	for {
		for _, frame := range c.sent() {
			if frame.ends() || frame.kind == h2RSTStream {
				return true
			}
		}

		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()

		if closed || time.Now().After(deadline) {
			return false
		}

		time.Sleep(time.Millisecond)
	}
}

// settled waits for the server to have sent nothing on the stream for h2Quiet, and returns every
// frame it has sent on it. A frame the server is about to send is not waited for longer than that:
// what a test requires to be absent is absent only as far as the quiet period shows.
func (c *h2Conn) settled() []h2Frame {
	frames := c.sent()

	for last := time.Now(); time.Since(last) < h2Quiet; {
		time.Sleep(time.Millisecond)

		if now := c.sent(); len(now) != len(frames) {
			frames, last = now, time.Now()
		}
	}

	return frames
}

// frameNames writes frames as one line.
func frameNames(frames []h2Frame) string {
	names := make([]string, len(frames))
	for i, frame := range frames {
		names[i] = frame.String()
	}

	if len(names) == 0 {
		return "(nothing)"
	}

	return strings.Join(names, ", ")
}

// bodyOf returns the bytes of the DATA frames among frames, joined.
func bodyOf(frames []h2Frame) string {
	var body []byte

	for _, frame := range frames {
		if frame.kind == h2Data {
			body = append(body, frame.payload...)
		}
	}

	return string(body)
}

// resets returns the RST_STREAM frames among frames, each as its error code.
func resets(frames []h2Frame) []uint32 {
	var codes []uint32

	for _, frame := range frames {
		if frame.kind == h2RSTStream {
			codes = append(codes, binary.BigEndian.Uint32(frame.payload))
		}
	}

	return codes
}
