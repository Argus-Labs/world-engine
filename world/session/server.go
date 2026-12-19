package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

// Default session server limits.
const (
	DefaultHelloDeadline      = 5 * time.Second
	DefaultMaxPreAuthBytes    = 16 << 10
	DefaultMaxCommandBytes    = 1 << 20
	DefaultMaxBatchSize       = 256
	DefaultMaxPendingCommands = 256
	DefaultSendBufferBytes    = 8 << 20
	DefaultLoadGrace          = 45 * time.Second
	DefaultLagLimit           = 10 * time.Second
	DefaultIdlePingInterval   = 15 * time.Second
	DefaultWriteTimeout       = 5 * time.Second
)

// Options configures a WebSocket session [Server].
type Options struct {
	Auth               Authenticator
	Schema             *msgpack.Schema
	TickRateHz         uint32
	HelloDeadline      time.Duration
	MaxPreAuthBytes    int64
	MaxCommandBytes    int64
	MaxBatchSize       int
	MaxPendingCommands int
	SendBufferBytes    int
	LoadGrace          time.Duration
	LagLimit           time.Duration
	IdlePingInterval   time.Duration
	WriteTimeout       time.Duration
	CheckOrigin        func(*http.Request) bool
	Log                zerolog.Logger
}

func (o *Options) withDefaults() Options {
	out := *o
	if out.Auth == nil {
		out.Auth = DevAuthenticator{}
	}

	if out.HelloDeadline <= 0 {
		out.HelloDeadline = DefaultHelloDeadline
	}

	if out.MaxPreAuthBytes <= 0 {
		out.MaxPreAuthBytes = DefaultMaxPreAuthBytes
	}

	if out.MaxCommandBytes <= 0 {
		out.MaxCommandBytes = DefaultMaxCommandBytes
	}

	if out.MaxBatchSize <= 0 {
		out.MaxBatchSize = DefaultMaxBatchSize
	}

	if out.MaxPendingCommands <= 0 {
		out.MaxPendingCommands = DefaultMaxPendingCommands
	}

	if out.SendBufferBytes <= 0 {
		out.SendBufferBytes = DefaultSendBufferBytes
	}

	if out.LoadGrace <= 0 {
		out.LoadGrace = DefaultLoadGrace
	}

	if out.LagLimit <= 0 {
		out.LagLimit = DefaultLagLimit
	}

	if out.IdlePingInterval <= 0 {
		out.IdlePingInterval = DefaultIdlePingInterval
	}

	if out.WriteTimeout <= 0 {
		out.WriteTimeout = DefaultWriteTimeout
	}

	if out.CheckOrigin == nil {
		out.CheckOrigin = func(*http.Request) bool { return true }
	}

	return out
}

// CheckSchemaCompat evaluates bidirectional compatibility between a connecting client and the server.
// Returns (HelloOK, "") if either side recognizes the other's hash; otherwise returns
// HelloServerOlder (if client revision > server revision) or HelloUpdateRequired.
func CheckSchemaCompat(
	clientHash string, clientRev uint64, clientAccepted []string,
	server *msgpack.Schema,
) (worldsync.HelloStatus, string) {
	if server == nil {
		return worldsync.HelloOK, ""
	}

	if server.Accepts(clientHash) || slices.Contains(clientAccepted, server.SchemaHash) {
		return worldsync.HelloOK, ""
	}

	if clientRev > server.SchemaRevision {
		return worldsync.HelloServerOlder, "server is running an older schema revision; retry"
	}

	return worldsync.HelloUpdateRequired, "client schema is incompatible; update required"
}

// Server serves Slim v4 WebSocket sessions on /ws and bridges them onto the shard's tick loop.
type Server struct {
	w        *world.World
	builder  *worldsync.Builder
	opts     Options
	upgrader websocket.Upgrader

	nextSessID atomic.Uint64

	// mu guards active, preAuth, pendingJoin, pendingDrop, inbox, and stopping.
	mu          sync.Mutex
	active      map[world.Identity]*connSession
	preAuth     map[Transport]struct{}
	pendingJoin []*connSession
	pendingDrop []dropNotice
	inbox       []inboxItem
	stopping    bool

	wg sync.WaitGroup
}

type inboxItem struct {
	item world.InputItem
	sess *connSession
}

type dropNotice struct {
	id   world.Identity
	sess *connSession
}

// NewServer constructs a WebSocket session [Server] driving w and builder.
func NewServer(w *world.World, builder *worldsync.Builder, opts Options) *Server {
	o := opts.withDefaults()
	if o.Schema == nil {
		o.Schema = w.Schema()
	}

	if o.TickRateHz == 0 {
		o.TickRateHz = uint32(w.TickRate()) //nolint:gosec // G115: tick rate fits uint32
	}

	return &Server{
		w:       w,
		builder: builder,
		opts:    o,
		upgrader: websocket.Upgrader{
			CheckOrigin: o.CheckOrigin,
		},
		active:  make(map[world.Identity]*connSession),
		preAuth: make(map[Transport]struct{}),
	}
}

// ServeHTTP upgrades an HTTP/1.1 request to WebSocket and runs the session until close.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	s.ServeTransport(r.Context(), NewWSTransport(conn))
}

// ServeTransport runs the full lifecycle of one client [Transport] (handshake, read loop, write loop).
func (s *Server) ServeTransport(ctx context.Context, tr Transport) {
	s.wg.Add(1)
	defer s.wg.Done()

	untrackPreAuth, ok := s.trackPreAuth(tr)
	if !ok {
		return
	}

	defer untrackPreAuth()

	tr.SetReadLimit(s.opts.MaxPreAuthBytes)

	rawHello, err := tr.Recv(time.Now().Add(s.opts.HelloDeadline))
	if err != nil {
		_ = tr.Close(websocket.CloseGoingAway, "hello deadline or read failed")
		return
	}

	hello, err := worldsync.DecodeClientHello(rawHello)
	if err != nil {
		_ = s.sendHelloAndClose(tr, worldsync.HelloRejected, "malformed hello")
		return
	}

	if hello.ProtocolVersion != msgpack.ProtocolVersion {
		status := worldsync.HelloUpdateRequired
		if hello.ProtocolVersion > msgpack.ProtocolVersion {
			status = worldsync.HelloServerOlder
		}

		_ = s.sendHelloAndClose(tr, status, fmt.Sprintf("protocol version %d unsupported", hello.ProtocolVersion))

		return
	}

	if status, msg := CheckSchemaCompat(
		hello.SchemaHash, hello.SchemaRevision, hello.AcceptedHashes, s.opts.Schema,
	); status != worldsync.HelloOK {
		_ = s.sendHelloAndClose(tr, status, msg)
		return
	}

	authCtx, cancelAuth := context.WithTimeout(ctx, s.opts.HelloDeadline)
	identity, err := s.opts.Auth.Authenticate(authCtx, hello.AuthToken, hello.DevPlayer)

	cancelAuth()

	if err != nil {
		switch {
		case errors.Is(err, ErrAuthUnavailable):
			_ = s.sendHelloAndClose(tr, worldsync.HelloServerOlder, "auth temporarily unavailable")
		case errors.Is(err, ErrAuthRejected):
			_ = s.sendHelloAndClose(tr, worldsync.HelloRejected, "auth rejected")
		default:
			_ = s.sendHelloAndClose(tr, worldsync.HelloUnauthorized, "unauthorized")
		}

		return
	}

	untrackPreAuth()
	s.runEstablished(tr, identity)
}

func (s *Server) trackPreAuth(tr Transport) (func(), bool) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		_ = tr.Send(worldsync.EncodeGoodbye(worldsync.GoodbyeStopping, "shard stopping"), s.opts.WriteTimeout)
		_ = tr.Close(CloseStopping, "stopping")

		return nil, false
	}

	s.preAuth[tr] = struct{}{}
	s.mu.Unlock()

	tracked := true

	return func() {
		if !tracked {
			return
		}

		tracked = false

		s.mu.Lock()
		delete(s.preAuth, tr)
		s.mu.Unlock()
	}, true
}

func (s *Server) sendHelloAndClose(tr Transport, status worldsync.HelloStatus, msg string) error {
	var (
		hash string
		rev  uint64
	)

	if s.opts.Schema != nil {
		hash = s.opts.Schema.SchemaHash
		rev = s.opts.Schema.SchemaRevision
	}

	frame := worldsync.EncodeServerHello(status, hash, rev, s.opts.TickRateHz, "", msg)
	_ = tr.Send(frame, s.opts.WriteTimeout)

	_, closeCode := EndOfHelloStatus(status)

	return tr.Close(closeCode, msg)
}

func (s *Server) runEstablished(tr Transport, id world.Identity) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		_ = tr.Send(worldsync.EncodeGoodbye(worldsync.GoodbyeStopping, "shard stopping"), s.opts.WriteTimeout)
		_ = tr.Close(CloseStopping, "stopping")

		return
	}
	s.mu.Unlock()

	tr.SetReadLimit(s.opts.MaxCommandBytes)

	connID := s.nextSessID.Add(1)
	sessID := strconv.FormatUint(connID, 10)

	var (
		hash string
		rev  uint64
	)

	if s.opts.Schema != nil {
		hash = s.opts.Schema.SchemaHash
		rev = s.opts.Schema.SchemaRevision
	}

	helloBytes := worldsync.EncodeServerHello(worldsync.HelloOK, hash, rev, s.opts.TickRateHz, sessID, "")
	if err := tr.Send(helloBytes, s.opts.WriteTimeout); err != nil {
		_ = tr.Close(0, "")
		return
	}

	sess := newConnSession(s, tr, id, connID, sessID)

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		_ = tr.Send(worldsync.EncodeGoodbye(worldsync.GoodbyeStopping, "shard stopping"), s.opts.WriteTimeout)
		_ = tr.Close(CloseStopping, "stopping")

		return
	}

	s.pendingJoin = append(s.pendingJoin, sess)
	s.mu.Unlock()

	var writerWG sync.WaitGroup

	writerWG.Go(func() {
		sess.writeLoop()
	})

	sess.readLoop()
	writerWG.Wait()

	s.mu.Lock()
	s.pendingDrop = append(s.pendingDrop, dropNotice{id: id, sess: sess})
	s.mu.Unlock()
}

// Poll admits newly authenticated sessions at a tick boundary (sending each its baseline and
// superseding any older session for the same identity) and emits Connected/Disconnected inputs.
// Call Poll from the tick-loop goroutine between ticks.
func (s *Server) Poll() []world.InputItem {
	s.mu.Lock()
	joins := s.pendingJoin
	s.pendingJoin = nil
	drops := s.pendingDrop
	s.pendingDrop = nil
	s.mu.Unlock()

	var signals []world.InputItem

	// Process drops first so a drop of an old session doesn't clear a replacement arriving in the same tick.
	for _, d := range drops {
		s.mu.Lock()

		cur := s.active[d.id]
		if cur == d.sess {
			delete(s.active, d.id)
			signals = append(signals, world.InputItem{
				Sender: world.HostIdentity,
				Body:   Disconnected{Player: d.id},
				Host:   true,
			})
		}
		s.mu.Unlock()
	}

	for _, sess := range joins {
		if sess.isClosed() {
			continue
		}

		baseline, err := s.builder.BuildBaseline(sess.id)
		if err != nil {
			sess.terminate(worldsync.GoodbyeStopping, CloseStopping, "baseline failed")
			continue
		}

		s.mu.Lock()
		old := s.active[sess.id]
		s.active[sess.id] = sess
		s.mu.Unlock()

		if old != nil {
			old.terminate(worldsync.GoodbyeReplaced, CloseReplaced, "superseded by newer session")
		} else {
			signals = append(signals, world.InputItem{
				Sender: world.HostIdentity,
				Body:   Connected{Player: sess.id},
				Host:   true,
			})
		}

		sess.enqueueBaseline(baseline)
	}

	return signals
}

// Inputs drains all player commands queued since the previous tick and appends them to dst.
// Stale commands queued by a superseded connection are dropped so their replies never collide
// with the replacement connection's sequence numbers.
func (s *Server) Inputs(dst []world.InputItem) []world.InputItem {
	s.mu.Lock()
	for _, entry := range s.inbox {
		if entry.sess != nil && entry.sess.pending > 0 {
			entry.sess.pending--
		}

		if cur := s.active[entry.item.Sender]; cur != nil && cur.connID != entry.item.ConnID {
			continue
		}

		dst = append(dst, entry.item)
	}

	clear(s.inbox)
	s.inbox = s.inbox[:0]
	s.mu.Unlock()

	return dst
}

// Publish fans out frames to every active session without blocking the tick loop.
// Quiet sessions share a single pre-framed [PreparedFrame] by reference.
func (s *Server) Publish(frames *worldsync.TickFrames) {
	if frames == nil {
		return
	}

	shared := NewPreparedFrame(frames.SharedFrame)

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()

	for id, sess := range s.active {
		if own, ok := frames.PerPlayer[id]; ok {
			sess.enqueueOwn(own, now)
		} else {
			sess.enqueueShared(shared, now)
		}
	}
}

// ConnectedCount returns the current number of active established sessions.
func (s *Server) ConnectedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.active)
}

// Shutdown stops accepting new sessions, aborts in-flight pre-auth handshakes, sends
// Goodbye(STOPPING) + WS 4006 to all active sessions, and waits until all session goroutines
// finish or ctx expires.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	sessions := make([]*connSession, 0, len(s.active)+len(s.pendingJoin))

	for _, sess := range s.active {
		sessions = append(sessions, sess)
	}

	sessions = append(sessions, s.pendingJoin...)

	preAuth := make([]Transport, 0, len(s.preAuth))
	for tr := range s.preAuth {
		preAuth = append(preAuth, tr)
	}
	s.mu.Unlock()

	for _, tr := range preAuth {
		_ = tr.Close(CloseStopping, "shard stopping")
	}

	for _, sess := range sessions {
		sess.terminate(worldsync.GoodbyeStopping, CloseStopping, "shard stopping")
	}

	done := make(chan struct{})

	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// -------------------------------------------------------------------------------------------------
// Per-connection session state & ref-counted ring buffer
// -------------------------------------------------------------------------------------------------

type queuedFrame struct {
	prepared *PreparedFrame
	raw      []byte
	enqueued time.Time
}

func (q queuedFrame) size() int {
	if q.prepared != nil {
		return len(q.prepared.Raw)
	}

	return len(q.raw)
}

type connSession struct {
	server *Server
	tr     Transport
	id     world.Identity
	connID uint64
	sessID string

	// pending is guarded by server.mu and bounds per-session unconsumed inbox commands.
	pending int

	mu           sync.Mutex
	ring         []queuedFrame
	queuedBytes  int
	baselineAt   time.Time
	backlogSince time.Time
	closed       bool
	byeReason    worldsync.GoodbyeReason
	closeCode    int
	closeMsg     string
	lastSeq      uint64
	wake         chan struct{}
}

func newConnSession(server *Server, tr Transport, id world.Identity, connID uint64, sessID string) *connSession {
	return &connSession{
		server: server,
		tr:     tr,
		id:     id,
		connID: connID,
		sessID: sessID,
		wake:   make(chan struct{}, 1),
	}
}

func (c *connSession) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.closed
}

func (c *connSession) signalWake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *connSession) enqueueBaseline(raw []byte) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}

	now := time.Now()
	c.baselineAt = now
	c.ring = append(c.ring, queuedFrame{raw: raw, enqueued: now})
	c.queuedBytes += len(raw)
	c.mu.Unlock()
	c.signalWake()
}

func (c *connSession) enqueueShared(pf *PreparedFrame, now time.Time) {
	c.enqueueLocked(queuedFrame{prepared: pf, enqueued: now}, now)
}

func (c *connSession) enqueueOwn(raw []byte, now time.Time) {
	c.enqueueLocked(queuedFrame{raw: raw, enqueued: now}, now)
}

func (c *connSession) enqueueLocked(f queuedFrame, now time.Time) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}

	n := f.size()
	if c.queuedBytes+n > c.server.opts.SendBufferBytes {
		c.closeLocked(worldsync.GoodbyeLagged, CloseLagged, "send buffer overflow")
		c.mu.Unlock()
		c.signalWake()

		return
	}

	if len(c.ring) > 0 && c.backlogSince.IsZero() {
		c.backlogSince = now
	}

	// Enforce steady-state LagLimit only after LoadGrace has elapsed since baseline.
	if !c.baselineAt.IsZero() && now.Sub(c.baselineAt) > c.server.opts.LoadGrace &&
		!c.backlogSince.IsZero() && now.Sub(c.backlogSince) > c.server.opts.LagLimit {
		c.closeLocked(worldsync.GoodbyeLagged, CloseLagged, "client lagged beyond limit")
		c.mu.Unlock()
		c.signalWake()

		return
	}

	c.ring = append(c.ring, f)
	c.queuedBytes += n
	c.mu.Unlock()
	c.signalWake()
}

func (c *connSession) terminate(reason worldsync.GoodbyeReason, closeCode int, msg string) {
	c.mu.Lock()
	c.closeLocked(reason, closeCode, msg)
	c.mu.Unlock()
	c.signalWake()
}

func (c *connSession) closeLocked(reason worldsync.GoodbyeReason, closeCode int, msg string) {
	if c.closed {
		return
	}

	c.closed = true
	c.byeReason = reason
	c.closeCode = closeCode
	c.closeMsg = msg
}

func (c *connSession) writeLoop() {
	pingTimer := time.NewTimer(c.server.opts.IdlePingInterval)
	defer pingTimer.Stop()

	for {
		f, hasFrame, closed, bye, code, msg := c.popNext()
		if hasFrame {
			resetTimer(pingTimer, c.server.opts.IdlePingInterval)

			if err := c.writeOne(f); err != nil {
				c.terminate(0, 0, "")
				_ = c.tr.Close(0, "")

				return
			}

			continue
		}

		if closed {
			c.finishClose(bye, code, msg)
			return
		}

		if !c.waitOrPing(pingTimer) {
			return
		}
	}
}

func (c *connSession) writeTimeout() time.Duration {
	wt := c.server.opts.WriteTimeout

	c.mu.Lock()
	baselineAt := c.baselineAt
	c.mu.Unlock()

	if !baselineAt.IsZero() {
		if rem := c.server.opts.LoadGrace - time.Since(baselineAt); rem > wt {
			return rem
		}
	}

	if c.server.opts.LagLimit > wt {
		return c.server.opts.LagLimit
	}

	return wt
}

func (c *connSession) writeOne(f queuedFrame) error {
	wt := c.writeTimeout()
	if f.prepared != nil {
		return c.tr.SendPrepared(f.prepared, wt)
	}

	return c.tr.Send(f.raw, wt)
}

func (c *connSession) finishClose(bye worldsync.GoodbyeReason, code int, msg string) {
	if bye != 0 {
		_ = c.tr.Send(worldsync.EncodeGoodbye(bye, msg), c.server.opts.WriteTimeout)
	}

	_ = c.tr.Close(code, msg)
}

func (c *connSession) waitOrPing(pingTimer *time.Timer) bool {
	select {
	case <-c.wake:
		return true
	case <-pingTimer.C:
		if err := c.tr.Ping(c.server.opts.WriteTimeout); err != nil {
			c.terminate(0, 0, "")
			_ = c.tr.Close(0, "")

			return false
		}

		pingTimer.Reset(c.server.opts.IdlePingInterval)

		return true
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}

	t.Reset(d)
}

func (c *connSession) popNext() (queuedFrame, bool, bool, worldsync.GoodbyeReason, int, string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.ring) > 0 && !c.closed {
		f := c.ring[0]
		c.ring[0] = queuedFrame{}
		c.ring = c.ring[1:]
		c.queuedBytes -= f.size()

		if len(c.ring) == 0 {
			c.ring = c.ring[:0]
			c.backlogSince = time.Time{}
		}

		return f, true, false, 0, 0, ""
	}

	if c.closed {
		return queuedFrame{}, false, true, c.byeReason, c.closeCode, c.closeMsg
	}

	return queuedFrame{}, false, false, 0, 0, ""
}

func (c *connSession) readLoop() {
	for {
		raw, err := c.tr.Recv(time.Time{})
		if err != nil {
			if errors.Is(err, websocket.ErrReadLimit) {
				c.terminate(worldsync.GoodbyeFlooded, CloseFlooded, "message exceeds size limit")
			} else {
				c.terminate(0, 0, "")
			}

			return
		}

		cmds, err := worldsync.DecodeCommandBatch(raw, c.server.opts.MaxBatchSize)
		if err != nil {
			c.terminate(worldsync.GoodbyeFlooded, CloseFlooded, "malformed command batch")
			return
		}

		if !c.admitBatch(cmds) {
			return
		}
	}
}

func (c *connSession) admitBatch(cmds []worldsync.WireCommand) bool {
	decoded := make([]world.InputItem, 0, len(cmds))
	for _, cmd := range cmds {
		if cmd.Seq <= c.lastSeq {
			continue
		}

		c.lastSeq = cmd.Seq

		body, err := c.server.w.DecodeCommand(cmd.TypeID, cmd.Payload)
		if err != nil {
			// Pass invalid/unknown command with nil body so World emits ReplyBadRequest for cmd.Seq.
			body = nil
		}

		decoded = append(decoded, world.InputItem{
			Sender: c.id,
			ConnID: c.connID,
			Seq:    cmd.Seq,
			TypeID: cmd.TypeID,
			Body:   body,
		})
	}

	if len(decoded) == 0 {
		return true
	}

	limit := max(c.server.opts.MaxPendingCommands, c.server.opts.MaxBatchSize)

	c.server.mu.Lock()
	if c.pending+len(decoded) > limit {
		c.server.mu.Unlock()
		c.terminate(worldsync.GoodbyeFlooded, CloseFlooded, "command flood")

		return false
	}

	c.pending += len(decoded)
	for _, item := range decoded {
		c.server.inbox = append(c.server.inbox, inboxItem{item: item, sess: c})
	}
	c.server.mu.Unlock()

	return true
}
