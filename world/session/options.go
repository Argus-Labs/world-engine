package session

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/world"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// Defaults for the zero Options.
const (
	// DefaultQueueBytes bounds the unwritten messages one session may hold, in encoded bytes plus
	// a fixed charge each. It is a memory guard, not the lag signal: a reader that stopped
	// normally ends by DefaultLagLimit first.
	DefaultQueueBytes = 4 << 20
	// DefaultLagLimit is how long a message may wait, queued or mid-write, before its session
	// ends as lagged.
	DefaultLagLimit = 5 * time.Second
	// DefaultTeardownGrace is how long a cancelled session may stay blocked in one write, and how
	// long a handler that has returned or refused its client may take to finish its stream, before
	// the response is forced closed.
	DefaultTeardownGrace = time.Second
	// DefaultCommandRate and DefaultCommandBurst are the per-identity command rate limit: a
	// sustained rate per second, and how many commands may arrive at once.
	DefaultCommandRate  = 120
	DefaultCommandBurst = 240
	// DefaultMaxPending is how many commands of one session may wait for a tick before the
	// session is ended as flooding.
	DefaultMaxPending = 1024
	// MinDedupeWindow is the fewest numbers of an identity a server may remember: the window of
	// the protocol, how far a client's sequence numbers may run ahead of its oldest command
	// without a reply (FRAME.md, "Stay inside the window"). A shard that remembered fewer could
	// answer EXPIRED to a client that keeps that rule, for a command it sends again on a new
	// session, so a server configured with fewer is refused.
	MinDedupeWindow = 128
	// DefaultDedupeWindow is how many of an identity's most recent command sequence numbers, and
	// their replies, the shard remembers.
	DefaultDedupeWindow = MinDedupeWindow
	// DefaultRetention is how long the shard remembers the sequence numbers of an identity that
	// has no session.
	DefaultRetention = 10 * time.Minute
	// DefaultMaxMessageBytes is the largest message a client may send: a ClientMessage of Open, a
	// SubscribeRequest, a SendRequest. It bounds the message as it arrives and again once it is
	// inflated, so a small compressed body cannot make the shard hold more.
	//
	// It is the flow-control window net/http gives a stream of a server such as NewHTTPServer's,
	// 1 MiB: what a client may have on its way before the shard has read any of it. A message is
	// held whole to be decoded, and the limit keeps that to what the connection could already make
	// the shard buffer for the stream. The protocol has no cap of its own on a command's payload,
	// whose type the game decides, so this is that cap, and the most room the window leaves.
	DefaultMaxMessageBytes = 1 << 20
	// compressMinBytes is the size below which a message is sent uncompressed even to a client
	// that accepts compression: most tick frames are small, and compressing each one costs more
	// than it saves.
	compressMinBytes = 1024
	// readHeaderTimeout bounds how long a connection may take to send its request headers.
	readHeaderTimeout = 10 * time.Second
	// connectionProbe is how long an HTTP/2 connection may be silent before it is pinged, how
	// long the ping may go unanswered, and how long a write to it may make no progress, before
	// the connection is closed.
	connectionProbe = 15 * time.Second
	// tokenLen is the length of a reconnect token: the journal's history and the number of the
	// sequence space.
	tokenLen = 8 + 4
)

// Options configures a Server.
type Options struct {
	// Catalog is the shard's bound wire catalog: command bodies are decoded with its codecs, and
	// a client's hello is checked against it (wire.Catalog.AcceptsClient): the client's protocol
	// epoch must be the shard's, and its schema hash that of the shard's lock or of an ancestor
	// of it at that epoch. A client generated from a sibling of the shard's lock, or from a newer
	// revision of it, is refused. The catalog's schema hash is sent to the client, which may
	// compare it with its own.
	Catalog *wire.Catalog
	// Builder builds the baselines and frames the sessions are sent. The server calls it only
	// from the methods the tick loop calls.
	Builder *worldsync.Builder
	// Authenticator names the sender of every request.
	Authenticator Authenticator
	// StreamEpoch is the stream epoch sessions are told in the ServerHello.
	StreamEpoch uint64
	// History names the journal the shard's sequence spaces are numbered in: the number a host
	// draws when it starts a journal from nothing. It is part of every reconnect token, so that
	// the token of a journal that was wiped and started again names no space of the new one.
	// Zero is for a shard with no journal: the server then draws a number of its own, so that no
	// token of one process means anything to the next, which remembers nothing.
	History uint64
	// Memory is what the server remembers of its clients' commands. A host whose journal has
	// recovered the shard passes the memory it rebuilt meanwhile, and the server takes it over.
	// Nil means an empty one.
	Memory *Memory
	// ReserveSpaces returns a block of sequence space numbers, first to first+count-1, that no
	// earlier call has returned, in this process or in any before it on the same journal: a host
	// records the end of the block durably before it returns. The block starts at from or above
	// it: from is one more than the highest number Memory held when the server was made, which a
	// host whose record of the numbers is older than its journal would otherwise hand out again.
	// The server calls ReserveSpaces when it starts and whenever a block is used up, from the
	// handler of the session that needs a number, never from the tick loop. Nil means the numbers
	// are counted in memory, from above the highest Memory holds, which is right for a shard
	// whose memory does not outlive the process.
	ReserveSpaces func(from uint32) (first, count uint32, err error)
	// TickRate is the shard's tick rate, which sessions are told and the rate limit is counted in.
	TickRate int
	// Notices makes the server feed the shard the session signals of [Module]. Set it when the
	// shard's manifest includes the module: see HasModule.
	Notices bool
	// Interest returns the interest of an identity's sessions. Nil means every session sees the
	// whole shard.
	Interest func(id world.Identity) worldsync.Interest

	// MaxSessions caps distinct connected identities. Zero leaves the shard
	// uncapped. A new stream for a connected identity replaces its old one
	// even at capacity. Other arrivals receive CodeResourceExhausted.
	MaxSessions int

	// QueueBytes, LagLimit and TeardownGrace are the lag policy. Zero means the default.
	QueueBytes    int
	LagLimit      time.Duration
	TeardownGrace time.Duration
	// GoodbyeWait is how long the shard waits, after it has told a client that its session is
	// over, for the client to close its half of the stream: until then the shard ends nothing, so
	// that the client reads the reason on a stream that is whole (see farewell). A client that
	// answers closes its half at once; one that does not holds a stream, and no session, for this
	// long, or for TeardownGrace if that is shorter and the session ended with frames it had not
	// written or because the shard is stopping. Zero means the default, and a negative value that
	// the shard does not wait.
	GoodbyeWait time.Duration
	// GoodbyeWaiters is how many streams may wait for their clients after a goodbye at once. A
	// stream that finds no room is ended at once. Zero means the default.
	GoodbyeWaiters int
	// RefusalWait is how long a request whose caller the authenticator did not name may take to
	// arrive before it is refused all the same: a refusal is written once the client has sent
	// what it sends unasked, so that it reaches the client as a refusal and not as a broken
	// stream. A caller the shard cannot name holds a stream for at most this long and
	// TeardownGrace together. Zero means the default.
	RefusalWait time.Duration
	// CommandRate is how many commands per second an identity may send, sustained, and
	// CommandBurst how many it may send at once. Zero means the default; a negative rate turns
	// the limit off.
	CommandRate  float64
	CommandBurst int
	// MaxPending is how many commands of one session may wait for a tick. Zero means the default.
	MaxPending int
	// DedupeWindow is how many recent sequence numbers per identity are remembered with their
	// replies. Zero means the default. A window below MinDedupeWindow is refused.
	DedupeWindow int
	// Retention is how long an identity with no session is remembered. Zero means the default.
	Retention time.Duration
	// MaxMessageBytes is the largest message a client may send, encoded and once inflated: see
	// DefaultMaxMessageBytes. A game whose commands are larger raises it. Zero means the default.
	MaxMessageBytes int

	// Interceptors are added to the session handlers before the validating interceptor.
	Interceptors []connect.Interceptor
	// Log receives the server's own log lines. The zero value discards them.
	Log zerolog.Logger
}

func (o *Options) validate() error {
	switch {
	case o.MaxSessions < 0:
		return errors.New("transport: MaxSessions cannot be negative")
	case o.Catalog == nil:
		return errors.New("transport: no catalog")
	case o.Builder == nil:
		return errors.New("transport: no builder")
	case o.Authenticator == nil:
		return errors.New("transport: no authenticator")
	case o.TickRate <= 0:
		return errors.New("transport: no tick rate")
	case o.QueueBytes < 0:
		return errors.New("transport: QueueBytes cannot be negative")
	case o.LagLimit < 0:
		return errors.New("transport: LagLimit cannot be negative")
	case o.TeardownGrace < 0:
		return errors.New("transport: TeardownGrace cannot be negative")
	case o.RefusalWait < 0:
		return errors.New("transport: RefusalWait cannot be negative")
	case o.GoodbyeWaiters < 0:
		return errors.New("transport: GoodbyeWaiters cannot be negative")
	case math.IsNaN(o.CommandRate) || math.IsInf(o.CommandRate, 0):
		return errors.New("transport: CommandRate must be finite")
	case o.CommandBurst < 0:
		return errors.New("transport: CommandBurst cannot be negative")
	case o.MaxPending < 0 || o.MaxPending >= math.MaxInt32:
		return errors.New("transport: MaxPending must be between 0 and 2147483646")
	case o.DedupeWindow < 0:
		return errors.New("transport: DedupeWindow cannot be negative")
	case o.Retention < 0:
		return errors.New("transport: Retention cannot be negative")
	case o.MaxMessageBytes < 0 || o.MaxMessageBytes > math.MaxInt32:
		return errors.New("transport: MaxMessageBytes must be between 0 and 2147483647")
	}

	return nil
}

func (o *Options) normalize() error {
	if err := o.validate(); err != nil {
		return err
	}

	o.QueueBytes = orDefault(o.QueueBytes, DefaultQueueBytes)
	o.LagLimit = orDefault(o.LagLimit, DefaultLagLimit)
	o.TeardownGrace = orDefault(o.TeardownGrace, DefaultTeardownGrace)
	o.RefusalWait = orDefault(o.RefusalWait, DefaultRefusalWait)
	o.GoodbyeWaiters = orDefault(o.GoodbyeWaiters, DefaultGoodbyeWaiters)
	o.CommandBurst = orDefault(o.CommandBurst, DefaultCommandBurst)
	o.MaxPending = orDefault(o.MaxPending, DefaultMaxPending)
	o.DedupeWindow = orDefault(o.DedupeWindow, DefaultDedupeWindow)
	o.Retention = orDefault(o.Retention, DefaultRetention)
	o.MaxMessageBytes = orDefault(o.MaxMessageBytes, DefaultMaxMessageBytes)

	if o.DedupeWindow < MinDedupeWindow {
		return fmt.Errorf("transport: the dedupe window is %d numbers, and clients may have %d commands without "+
			"a reply (FRAME.md): a window below %d could answer EXPIRED to a client that keeps the protocol",
			o.DedupeWindow, MinDedupeWindow, MinDedupeWindow)
	}

	if o.Memory == nil {
		o.Memory = NewMemory(o.DedupeWindow)
	}

	// A server that was given no history has no journal behind it, and what it remembers ends
	// with the process. Its tokens must end with it too: a number that started at 1 again in the
	// next process would name a space there to a client that kept it from this one.
	journaled := o.History != 0

	if !journaled {
		o.History = processHistory()
	}

	if o.Memory.window != uint64(o.DedupeWindow) {
		return fmt.Errorf("transport: the memory keeps %d numbers of an identity, and the server is configured for %d",
			o.Memory.window, o.DedupeWindow)
	}

	// A history is a journal, and a journal's sequence spaces outlive the process: a number that
	// was counted again from the memory's highest could be one a client of the process before
	// still holds the token of, for a space no command of which got into the journal.
	if journaled && o.ReserveSpaces == nil {
		return errors.New("transport: Options.History names a journal, whose sequence space numbers " +
			"Options.ReserveSpaces must reserve")
	}

	if o.CommandRate == 0 {
		o.CommandRate = DefaultCommandRate
	}

	if o.GoodbyeWait == 0 {
		o.GoodbyeWait = DefaultGoodbyeWait
	}

	return nil
}

func orDefault[T int | time.Duration](v, def T) T {
	if v == 0 {
		return def
	}

	return v
}

// hello returns the encoded ServerHello of a session that counts its commands in a sequence space.
func (s *Server) hello(space uint32) ([]byte, error) {
	hash := s.opts.Catalog.SchemaHash()

	data, err := proto.Marshal(&worldv2.ServerMessage{Kind: &worldv2.ServerMessage_Hello{
		Hello: &worldv2.ServerHello{
			ProtocolEpoch:  s.opts.Catalog.Epoch(),
			SchemaHash:     hash[:],
			StreamEpoch:    s.opts.StreamEpoch,
			Status:         worldv2.HelloStatus_HELLO_STATUS_OK,
			TickRate:       uint32(s.opts.TickRate), //nolint:gosec // a tick rate is small and positive
			ReconnectToken: s.token(space),
		},
	}})
	if err != nil {
		return nil, fmt.Errorf("transport: encode the hello: %w", err)
	}

	return data, nil
}

// processHistory draws the history of a server with no journal: 64 random bits, and never zero.
func processHistory() uint64 {
	var raw [8]byte

	for {
		// crypto/rand.Read does not fail.
		_, _ = rand.Read(raw[:])

		if history := binary.BigEndian.Uint64(raw[:]); history != 0 {
			return history
		}
	}
}

// token returns the reconnect token that names a sequence space. A space's number is never handed
// out twice in one history of a journal, and the history is in the token, so a token names one
// space for ever: after a restart too, which is what lets a client that kept it go on.
func (s *Server) token(space uint32) []byte {
	token := make([]byte, 0, tokenLen)
	token = binary.BigEndian.AppendUint64(token, s.opts.History)

	return binary.BigEndian.AppendUint32(token, space)
}

// tokenIs reports whether a client's reconnect token names the sequence space.
func (s *Server) tokenIs(token []byte, space uint32) bool {
	return len(token) == tokenLen &&
		binary.BigEndian.Uint64(token) == s.opts.History && binary.BigEndian.Uint32(token[8:]) == space
}

// NewHTTPServer returns an HTTP server for handler that speaks HTTP/1.1 and unencrypted HTTP/2,
// which the session streams need.
//
// A connection whose peer is gone without saying so, a phone that left its network, is found by
// HTTP/2 pings and closed, which ends its sessions. The lag policy alone would not: it ends the
// session, and the connection under it would stay.
func NewHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		Protocols:         h2cProtocols(),
		HTTP2: &http.HTTP2Config{
			SendPingTimeout:  connectionProbe,
			PingTimeout:      connectionProbe,
			WriteByteTimeout: connectionProbe,
		},
	}
}
