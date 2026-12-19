package session

import (
	"errors"
	"io"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// PreparedFrame wraps an immutable binary message plus a pre-framed gorilla/websocket
// PreparedMessage so a shared tick frame is RFC 6455-framed once and written zero-copy to N sockets.
type PreparedFrame struct {
	Raw      []byte
	prepared *websocket.PreparedMessage
}

// NewPreparedFrame pre-frames raw once for zero-copy broadcast across WebSocket connections.
func NewPreparedFrame(raw []byte) *PreparedFrame {
	pm, _ := websocket.NewPreparedMessage(websocket.BinaryMessage, raw)
	return &PreparedFrame{Raw: raw, prepared: pm}
}

// Transport is the minimal ~20-line byte-message transport seam behind [Server] and [Client],
// enabling in-memory tests and future WebTransport/UDP implementations without changing session logic.
type Transport interface {
	Send(payload []byte, writeTimeout time.Duration) error
	SendPrepared(frame *PreparedFrame, writeTimeout time.Duration) error
	Recv(deadline time.Time) ([]byte, error)
	SetReadLimit(limit int64)
	Ping(writeTimeout time.Duration) error
	Close(code int, reason string) error
}

// WSTransport adapts a *gorilla/websocket.Conn to [Transport].
type WSTransport struct {
	conn *websocket.Conn
}

// NewWSTransport wraps an established gorilla/websocket connection.
func NewWSTransport(conn *websocket.Conn) *WSTransport {
	return &WSTransport{conn: conn}
}

// Send writes payload as a single binary WebSocket message.
func (t *WSTransport) Send(payload []byte, writeTimeout time.Duration) error {
	if writeTimeout > 0 {
		_ = t.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	}

	return t.conn.WriteMessage(websocket.BinaryMessage, payload)
}

// SendPrepared writes a pre-framed [PreparedFrame] without re-framing per connection.
func (t *WSTransport) SendPrepared(frame *PreparedFrame, writeTimeout time.Duration) error {
	if writeTimeout > 0 {
		_ = t.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	}

	if frame.prepared != nil {
		return t.conn.WritePreparedMessage(frame.prepared)
	}

	return t.conn.WriteMessage(websocket.BinaryMessage, frame.Raw)
}

// Recv reads the next binary message before deadline (zero deadline disables timeout).
func (t *WSTransport) Recv(deadline time.Time) ([]byte, error) {
	_ = t.conn.SetReadDeadline(deadline)

	mt, data, err := t.conn.ReadMessage()
	if err != nil {
		return nil, err
	}

	if mt != websocket.BinaryMessage {
		return nil, errors.New("session: expected binary WebSocket frame")
	}

	return data, nil
}

// SetReadLimit sets the maximum incoming message size in bytes.
func (t *WSTransport) SetReadLimit(limit int64) {
	t.conn.SetReadLimit(limit)
}

// Ping sends an RFC 6455 Ping control frame.
func (t *WSTransport) Ping(writeTimeout time.Duration) error {
	deadline := time.Now().Add(writeTimeout)
	if writeTimeout <= 0 {
		deadline = time.Now().Add(5 * time.Second)
	}

	return t.conn.WriteControl(websocket.PingMessage, nil, deadline)
}

// Close sends a WebSocket close control frame with code and reason, then closes the socket.
func (t *WSTransport) Close(code int, reason string) error {
	if code > 0 {
		msg := websocket.FormatCloseMessage(code, reason)
		_ = t.conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
	}

	return t.conn.Close()
}

// CloseCodeOf extracts the RFC 6455 close code from a transport read error, if any.
func CloseCodeOf(err error) (int, string, bool) {
	if ce, ok := errors.AsType[*websocket.CloseError](err); ok {
		return ce.Code, ce.Text, true
	}

	if pe, ok := errors.AsType[*pipeCloseError](err); ok {
		return pe.code, pe.reason, true
	}

	return 0, "", false
}

type pipeCloseError struct {
	code   int
	reason string
}

func (e *pipeCloseError) Error() string { return "pipe closed" }

// PipeTransport is an in-memory bidirectional [Transport] pair for deterministic tests.
type PipeTransport struct {
	in        chan []byte
	out       chan []byte
	peer      *PipeTransport
	mu        sync.Mutex
	readLimit int64
	closed    bool
	closeErr  error
	done      chan struct{}
}

// NewPipePair returns two connected in-memory [PipeTransport] endpoints (client, server).
func NewPipePair() (*PipeTransport, *PipeTransport) {
	a2b := make(chan []byte, 256)
	b2a := make(chan []byte, 256)
	a := &PipeTransport{in: b2a, out: a2b, done: make(chan struct{})}
	b := &PipeTransport{in: a2b, out: b2a, done: make(chan struct{})}
	a.peer = b
	b.peer = a

	return a, b
}

// Send queues a copy of payload for the peer.
func (p *PipeTransport) Send(payload []byte, _ time.Duration) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return io.ErrClosedPipe
	}
	p.mu.Unlock()

	cp := make([]byte, len(payload))
	copy(cp, payload)

	select {
	case p.out <- cp:
		return nil
	case <-p.done:
		return io.ErrClosedPipe
	case <-p.peer.done:
		return io.ErrClosedPipe
	}
}

// SendPrepared sends frame.Raw over the pipe.
func (p *PipeTransport) SendPrepared(frame *PreparedFrame, timeout time.Duration) error {
	return p.Send(frame.Raw, timeout)
}

// Recv waits for the next message from the peer until deadline.
func (p *PipeTransport) Recv(deadline time.Time) ([]byte, error) {
	var timerCh <-chan time.Time

	if !deadline.IsZero() {
		d := time.Until(deadline)
		if d <= 0 {
			return nil, errors.New("session: recv deadline exceeded")
		}

		t := time.NewTimer(d)
		defer t.Stop()

		timerCh = t.C
	}

	select {
	case msg := <-p.in:
		p.mu.Lock()
		limit := p.readLimit
		p.mu.Unlock()

		if limit > 0 && int64(len(msg)) > limit {
			return nil, websocket.ErrReadLimit
		}

		return msg, nil
	case <-p.done:
		p.mu.Lock()
		err := p.closeErr
		p.mu.Unlock()

		if err != nil {
			return nil, err
		}

		return nil, io.EOF
	case <-timerCh:
		return nil, errors.New("session: recv deadline exceeded")
	}
}

// SetReadLimit sets the maximum incoming payload size on the pipe.
func (p *PipeTransport) SetReadLimit(limit int64) {
	p.mu.Lock()
	p.readLimit = limit
	p.mu.Unlock()
}

// Ping is a no-op on an in-memory pipe.
func (p *PipeTransport) Ping(time.Duration) error { return nil }

// Close terminates both ends of the pipe, reporting code and reason to the peer's Recv.
func (p *PipeTransport) Close(code int, reason string) error {
	p.closeWith(nil)
	p.peer.closeWith(&pipeCloseError{code: code, reason: reason})

	return nil
}

func (p *PipeTransport) closeWith(err error) {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		p.closeErr = err
		close(p.done)
	}
	p.mu.Unlock()
}
