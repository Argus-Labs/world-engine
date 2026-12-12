// Package shardv2 is the CLI's client of a shard built on the new runtime (pkg/cardinal):
// its debug service, which describes, pauses, steps and reads the shard, and its session
// service, which carries commands in and replies out. The shard's own description is all it
// needs: no code of the game is linked.
//
// The two services are at two addresses. The session service is on the address players reach
// (CARDINAL_LISTEN). The debug service is an operator's service, on the shard's management
// listener (CARDINAL_MANAGEMENT_LISTEN, 127.0.0.1:5001 by default, logged as management_address),
// which may require a bearer token (CARDINAL_MANAGEMENT_TOKEN). The session address never serves
// it.
package shardv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// RPCTimeout bounds one request to a shard that is not a stream.
const RPCTimeout = 30 * time.Second

// replyPatience is how long a command's reply is waited for before the shard is asked whether
// it has been paused meanwhile.
const replyPatience = 2 * time.Second

// playerIDHeader is the header a shard in DEV auth mode reads the caller's identity from.
const playerIDHeader = "X-Player-Id"

// ErrNoReply is returned when a session ends before the reply to a command sent on it.
var ErrNoReply = errors.New("the session ended before the command's reply")

// ErrNoSessionAddress is returned by a send on a client that knows only the shard's management
// listener.
var ErrNoSessionAddress = errors.New("the shard's session address is not known")

// TokenEnv is the variable a shard reads its management listener's token from. The CLI reads the
// same variable for the token it sends.
const TokenEnv = "CARDINAL_MANAGEMENT_TOKEN"

// Client talks to one shard. To the shard's session service it is one client instance of each
// identity it sends commands for: see Send.
type Client struct {
	// URL is the base URL of the shard's session service: the address players reach.
	URL string
	// Debug is the shard's debug service, on its management listener. A shard serves it only
	// when it runs with CARDINAL_DEBUG=true.
	Debug cardinalv2connect.DebugServiceClient

	// streams carries the session streams, which no timeout may cut.
	streams *http.Client

	mu sync.Mutex
	// identities is what the client remembers of each identity it sent commands for, by the key
	// Send was given.
	identities map[string]*identity // Guarded by mu.
}

// identity is what a client remembers of one identity's sequence space.
type identity struct {
	// turn is held by the Send of the identity in progress: an identity has one session at a
	// time, and a newer session would replace the one that waits for its reply.
	turn chan struct{}

	// The rest belongs to the holder of turn. token and epoch are what the shard's hello said to
	// the identity's last session, and next is the number of its next command in the sequence
	// space the token names.
	token []byte
	epoch uint64
	next  uint64
}

// New returns a client of the shard whose session service is at url and whose management
// listener is management. url may be empty for a client that only drives the debug service.
// Nothing is sent until a method is called.
func New(url string, management Management) *Client {
	return &Client{
		URL:        strings.TrimRight(url, "/"),
		Debug:      management.Debug(),
		streams:    &http.Client{},
		identities: map[string]*identity{},
	}
}

// Management is how to reach a shard's management listener, which serves the operators'
// services, the debug service among them.
type Management struct {
	// URL is the listener's base URL: http:// and the management_address the shard logs
	// (CARDINAL_MANAGEMENT_LISTEN, 127.0.0.1:5001 by default).
	URL string
	// Token is the listener's bearer token (CARDINAL_MANAGEMENT_TOKEN), empty when the shard
	// was started without one.
	Token string
}

// Debug returns a client of the debug service on the management listener. It sends the token
// with every request, and turns the listener's refusal into an error that says which token it
// wants.
func (m Management) Debug() cardinalv2connect.DebugServiceClient {
	url := strings.TrimRight(m.URL, "/")

	return cardinalv2connect.NewDebugServiceClient(&http.Client{Timeout: RPCTimeout}, url,
		connect.WithInterceptors(operator{url: url, token: m.Token}))
}

// operator sends the operator's token to the management listener, and explains its refusal.
type operator struct {
	url, token string
}

func (o operator) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if o.token != "" {
			req.Header().Set("Authorization", "Bearer "+o.token)
		}

		res, err := next(ctx, req)

		return res, o.explain(err)
	}
}

func (o operator) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		if o.token != "" {
			conn.RequestHeader().Set("Authorization", "Bearer "+o.token)
		}

		return conn
	}
}

func (o operator) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

// explain says what to do about a refusal of the management listener: give the CLI the token the
// shard was started with.
func (o operator) explain(err error) error {
	refusal, ok := errors.AsType[*connect.Error](err)
	if !ok || refusal.Code() != connect.CodeUnauthenticated {
		return err
	}

	what := "needs the operator's token"
	if o.token != "" {
		what = "refused the token it was sent"
	}

	return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
		"the management listener at %s %s: set %s in the CLI's environment (or pass world debug --token) "+
			"to the token the shard was started with (the shard says: %s)",
		o.url, what, TokenEnv, refusal.Message()))
}

// Description is what a shard says about itself, with the schema its lock pins.
type Description struct {
	*cardinalv2.IntrospectResponse

	Schema *Schema
}

// Describe asks the shard to describe itself. The error is the service's own when the shard did
// not answer: NotServed tells a shard that does not serve the service from one that failed.
func (c *Client) Describe(ctx context.Context) (*Description, error) {
	res, err := c.Debug.Introspect(ctx, connect.NewRequest(&cardinalv2.IntrospectRequest{}))
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller reads the Connect code off it
	}

	schema, err := ParseSchema(res.Msg.GetLock())
	if err != nil {
		return nil, err
	}

	return &Description{IntrospectResponse: res.Msg, Schema: schema}, nil
}

// NotServed reports whether err says that the address answered and does not serve the service:
// a shard built on the first Cardinal, or an address of a shard on the new runtime that is not
// its management listener, such as the address players reach.
func NotServed(err error) bool {
	code := connect.CodeOf(err)

	return code == connect.CodeUnimplemented || code == connect.CodeNotFound
}

// Status returns the last tick the shard committed and whether its tick loop is paused.
func (c *Client) Status(ctx context.Context) (uint64, bool, error) {
	// A type no shard registers: the answer carries the tick and nothing of the state.
	res, err := c.Debug.GetState(ctx, connect.NewRequest(&cardinalv2.GetStateRequest{
		Types: []string{"shardv2.none"}, OmitJson: true, OmitEntities: true,
	}))
	if err != nil {
		return 0, false, fmt.Errorf("read the shard's tick: %w", err)
	}

	return res.Msg.GetTickHeight(), res.Msg.GetIsPaused(), nil
}

// Reply is what became of a command.
type Reply struct {
	// Seq is the sequence number the command was sent with.
	Seq uint64
	// Queued is set when the shard has taken the command and is paused: the command runs in the
	// shard's next tick, and its reply was not waited for. Code and Message are then unset.
	Queued bool
	// Tick is the tick that ran the command, or the tick a paused shard stands at.
	Tick uint64
	// Code and Message are the shard's reply.
	Code    cardinalv2.ReplyCode
	Message string
}

// OK reports whether the command ran and its system did not reject it.
func (r Reply) OK() bool {
	return !r.Queued && r.Code == cardinalv2.ReplyCode_REPLY_CODE_OK
}

// CodeName returns the reply's code as a word: "ok", "rejected", "unknown" and so on.
func (r Reply) CodeName() string {
	return strings.ToLower(strings.TrimPrefix(r.Code.String(), "REPLY_CODE_"))
}

// AsPlayer returns the option that names the caller to a shard in DEV auth mode.
func AsPlayer(id string) connect.ClientOption {
	return connect.WithInterceptors(playerID(id))
}

type playerID string

func (p playerID) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set(playerIDHeader, string(p))

		return next(ctx, req)
	}
}

func (p playerID) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set(playerIDHeader, string(p))

		return conn
	}
}

func (p playerID) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

// SendCommand sends one command, given by name and as JSON, and returns the wire name of the
// command and the shard's reply. name is the command's wire name ("game.CreatePlayer"), or its
// bare name when only one module has such a command. The options carry the caller's
// credentials, and who names the identity they carry: see AsPlayer and Send.
func (c *Client) SendCommand(
	ctx context.Context, desc *Description, who, name string, payloadJSON []byte, opts ...connect.ClientOption,
) (string, Reply, error) {
	wireName, err := desc.Schema.Resolve(wire.KindCommand, name)
	if err != nil {
		return "", Reply{}, err
	}

	payload, err := desc.Schema.Encode(wireName, payloadJSON)
	if err != nil {
		return wireName, Reply{}, err
	}

	// A registered type of the lock has an ID.
	typ, _ := desc.Schema.Type(wireName)

	reply, err := c.Send(ctx, desc, who, typ.ID, payload, opts...)

	return wireName, reply, err
}

// Send sends one encoded command on a session of its own and returns the shard's reply, which
// arrives in the frame of the tick that ran the command.
//
// who is the key the client knows the caller's identity by: the identity the options carry to
// the shard (for AsPlayer(id), id), or "" for the one identity of a caller that names none. The
// client is one client instance of each identity. Each session presents, in its hello, the
// reconnect token the shard gave the identity's session before: while the shard holds that
// sequence space, which outlives a restart of the shard when its journal kept the space, the
// command is the space's next number. Otherwise the shard starts a new space, and the command is
// its number 1. The sends of one identity take turns.
//
// A paused shard takes commands and runs no tick, so no reply comes: Send then returns a reply
// that is Queued, and the command runs in the shard's next tick, with the commands queued before
// it. A shard that stops before it ticks again loses what it had queued.
func (c *Client) Send(
	ctx context.Context, desc *Description, who string, typeID uint32, payload []byte, opts ...connect.ClientOption,
) (Reply, error) {
	if c.URL == "" {
		return Reply{}, ErrNoSessionAddress
	}

	id := c.identity(who)

	select {
	case id.turn <- struct{}{}:
	case <-ctx.Done():
		return Reply{}, fmt.Errorf("wait for the identity's send before: %w", ctx.Err())
	}

	defer func() { <-id.turn }()

	sessions := cardinalv2connect.NewSessionServiceClient(c.streams, c.URL, opts...)

	// The session answers a goodbye as a session on Subscribe can: it reads it as why the session
	// ended, whatever the stream does after it.
	sess, err := subscribe(ctx, sessions, &cardinalv2.ClientHello{
		ProtocolEpoch: desc.GetProtocolEpoch(), SchemaHash: desc.GetSchemaHash(),
		StreamEpoch: id.epoch, ReconnectToken: id.token,
	})
	if err != nil {
		return Reply{}, err
	}

	defer sess.close()

	// The shard went on in the identity's sequence space when it told the session the token the
	// hello presented; any other token names a space it has just started. The number is spent
	// here, whatever becomes of the request. Neither limit of FRAME.md's numbering is in reach of
	// a debug tool: 128 commands of the identity queued at once, or the last number.
	seq := uint64(1)
	if len(id.token) != 0 && bytes.Equal(sess.token, id.token) {
		seq = id.next
	}

	id.token, id.epoch, id.next = sess.token, sess.epoch, seq+1

	// Send returns once the shard has taken the command, which it does whether or not it ticks.
	// The request names the session's sequence space: should another session of the identity have
	// opened since, the shard refuses the command instead of counting it in that session's space.
	_, err = sessions.Send(ctx, connect.NewRequest(&cardinalv2.SendRequest{
		Commands:       []*cardinalv2.Command{{Seq: seq, TypeId: typeID, Payload: payload}},
		ReconnectToken: sess.token,
	}))
	if err != nil {
		return Reply{}, fmt.Errorf("send the command: %w", err)
	}

	return c.await(ctx, sess, seq)
}

// identity returns what the client remembers of the identity the key names.
func (c *Client) identity(who string) *identity {
	c.mu.Lock()
	defer c.mu.Unlock()

	id, ok := c.identities[who]
	if !ok {
		id = &identity{turn: make(chan struct{}, 1)}
		c.identities[who] = id
	}

	return id
}

// session is one open session, read by a goroutine of its own, which is the only one to touch
// the stream.
type session struct {
	cancel context.CancelFunc
	// messages carries what the shard sends, in order. ended is closed after the last, and err
	// is then why the stream ended, nil for a clean end.
	messages chan *cardinalv2.ServerMessage
	ended    chan struct{}
	err      error
	// token and epoch are the reconnect token and the stream epoch of the shard's hello: the
	// token names the session's sequence space.
	token []byte
	epoch uint64
}

// subscribe opens a session and waits for the shard to accept it.
func subscribe(
	ctx context.Context, sessions cardinalv2connect.SessionServiceClient, hello *cardinalv2.ClientHello,
) (*session, error) {
	ctx, cancel := context.WithCancel(ctx)

	stream, err := sessions.Subscribe(ctx, connect.NewRequest(&cardinalv2.SubscribeRequest{Hello: hello}))
	if err != nil {
		cancel()

		return nil, fmt.Errorf("open a session on the shard: %w", err)
	}

	sess := &session{
		cancel: cancel, messages: make(chan *cardinalv2.ServerMessage), ended: make(chan struct{}),
	}

	go func() {
		defer close(sess.ended)
		defer func() { _ = stream.Close() }()

		for stream.Receive() {
			select {
			case sess.messages <- stream.Msg():
			case <-ctx.Done():
				return
			}
		}

		sess.err = stream.Err()
	}()

	if err := sess.accepted(); err != nil {
		sess.close()

		return nil, err
	}

	return sess, nil
}

// close ends the session and waits for its reader.
func (s *session) close() {
	s.cancel()
	<-s.ended
}

// accepted reads the session's hello and reports a session the shard refused.
func (s *session) accepted() error {
	select {
	case msg := <-s.messages:
		hello := msg.GetHello()

		switch {
		case hello == nil:
			return errors.New("open a session on the shard: its first message is not a hello")
		case hello.GetStatus() != cardinalv2.HelloStatus_HELLO_STATUS_OK:
			return fmt.Errorf("the shard refused the session: %s", hello.GetMessage())
		}

		s.token, s.epoch = hello.GetReconnectToken(), hello.GetStreamEpoch()

		return nil
	case <-s.ended:
		if s.err != nil {
			return fmt.Errorf("open a session on the shard: %w", s.err)
		}

		return errors.New("open a session on the shard: the stream ended before the shard's hello")
	}
}

// await waits for the reply to the command with the sequence number, on the session it was sent
// on.
func (c *Client) await(ctx context.Context, sess *session, seq uint64) (Reply, error) {
	// The common case of a paused shard is known at once, with no patience spent on it.
	if tick, paused, err := c.Status(ctx); err == nil && paused {
		return Reply{Seq: seq, Queued: true, Tick: tick}, nil
	}

	patience := time.NewTimer(replyPatience)
	defer patience.Stop()

	for {
		select {
		case msg := <-sess.messages:
			if goodbye := msg.GetGoodbye(); goodbye != nil {
				return Reply{}, fmt.Errorf("%w: %w", ErrNoReply, goodbyeError(goodbye))
			}

			// The reply is in the frame of the tick that ran the command, or, for a command the game
			// declared durable, in a batch of replies once that tick is in the shard's journal. A
			// reply of a batch names its tick itself.
			replies, tick := msg.GetTick().GetReplies(), msg.GetTick().GetTick()
			if batch := msg.GetReplies(); batch != nil {
				replies, tick = batch.GetReplies(), 0
			}

			for _, reply := range replies {
				if reply.GetSeq() == seq {
					return Reply{
						Seq: seq, Tick: max(tick, reply.GetTick()), Code: reply.GetCode(), Message: reply.GetMessage(),
					}, nil
				}
			}
		case <-sess.ended:
			if sess.err != nil {
				return Reply{}, fmt.Errorf("%w: %w", ErrNoReply, sess.err)
			}

			return Reply{}, ErrNoReply
		case <-patience.C:
			// No reply yet: the shard may have been paused after the command was sent.
			if tick, paused, err := c.Status(ctx); err == nil && paused {
				return Reply{Seq: seq, Queued: true, Tick: tick}, nil
			}

			patience.Reset(replyPatience)
		}
	}
}

// ErrEnded is returned, beside ErrNoReply, when the shard ended the session and said why: a
// newer session of the same identity replaced it, it sent more than the shard holds, it did not
// read, or the shard is stopping.
var ErrEnded = errors.New("the shard ended the session")

// goodbyeError says why the shard ended the session, in the shard's words.
func goodbyeError(goodbye *cardinalv2.Goodbye) error {
	reason := strings.ToLower(strings.TrimPrefix(goodbye.GetReason().String(), "GOODBYE_REASON_"))

	return fmt.Errorf("%w (%s): %s", ErrEnded, reason, goodbye.GetMessage())
}
