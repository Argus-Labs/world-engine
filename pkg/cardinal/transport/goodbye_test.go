package transport_test

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// The reasons of a goodbye, as the tests name them.
const (
	byeReplaced = cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED
	byeFlooded  = cardinalv2.GoodbyeReason_GOODBYE_REASON_FLOODED
	byeLagged   = cardinalv2.GoodbyeReason_GOODBYE_REASON_LAGGED
	byeStalled  = cardinalv2.GoodbyeReason_GOODBYE_REASON_STALLED
	byeStopping = cardinalv2.GoodbyeReason_GOODBYE_REASON_STOPPING
)

// endStreamFlag marks the envelope a stream of the Connect protocol ends with.
const endStreamFlag = 0x02

// messagesOf returns the server messages among the frames of a stream, in order: what the DATA
// frames carry, envelope by envelope, without the envelope the Connect protocol ends a stream
// with. An envelope that has not arrived whole yet is left out.
func messagesOf(t *testing.T, frames []h2Frame) []*cardinalv2.ServerMessage {
	t.Helper()

	const prefix = 5

	var messages []*cardinalv2.ServerMessage

	for body := []byte(bodyOf(frames)); len(body) >= prefix; {
		size := int(binary.BigEndian.Uint32(body[1:prefix]))
		if len(body) < prefix+size {
			break
		}

		if body[0]&endStreamFlag == 0 {
			msg := &cardinalv2.ServerMessage{}
			require.NoError(t, proto.Unmarshal(body[prefix:prefix+size], msg))

			messages = append(messages, msg)
		}

		body = body[prefix+size:]
	}

	return messages
}

// goodbyeOf returns the goodbye the shard has sent on the stream, or nil.
func goodbyeOf(t *testing.T, frames []h2Frame) *cardinalv2.Goodbye {
	t.Helper()

	messages := messagesOf(t, frames)
	if len(messages) == 0 {
		return nil
	}

	return messages[len(messages)-1].GetGoodbye()
}

// rawOpen opens SessionService.Open as the player on a raw HTTP/2 connection and waits for the
// session's baseline.
func rawOpen(t *testing.T, h *harness, contentType, player string) *h2Conn {
	t.Helper()

	hello := freshHello(h)

	conn := dialH2(t, h.http.URL)
	conn.request(cardinalv2connect.SessionServiceOpenProcedure, contentType,
		connectVersion, "1", transport.DevPlayerIDHeader, player)
	conn.data(enveloped(t, &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: hello}}), false)

	// The hello, and the baseline once the tick loop has seen the session.
	require.Eventually(t, func() bool {
		h.poll()

		return len(messagesOf(t, conn.sent())) >= 2
	}, 10*time.Second, time.Millisecond, "the raw session of %s got no baseline: %s", player, frameNames(conn.sent()))

	return conn
}

// rawPut is a Put command with the value, as a client puts it on an Open stream.
func rawPut(t *testing.T, h *harness, seq uint64, value int64) []byte {
	t.Helper()

	return enveloped(t, &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{
		Command: &cardinalv2.Command{Seq: seq, TypeId: h.putID, Payload: h.putPayload(value)},
	}})
}

// awaitGoodbye waits for the shard's goodbye on the stream and returns it.
func awaitGoodbye(t *testing.T, conn *h2Conn) *cardinalv2.Goodbye {
	t.Helper()

	var goodbye *cardinalv2.Goodbye

	require.Eventually(t, func() bool {
		goodbye = goodbyeOf(t, conn.sent())

		return goodbye != nil
	}, 10*time.Second, time.Millisecond, "the shard said no goodbye: %s", frameNames(conn.sent()))

	return goodbye
}

// endedFrames returns what the server sent on the stream from the first frame that ended it on.
func endedFrames(frames []h2Frame) []h2Frame {
	for i, frame := range frames {
		if frame.ends() || frame.kind == h2RSTStream {
			return frames[i:]
		}
	}

	return nil
}

// awaitGoodbyes waits for the server's goodbye counters to be as wanted, apart from Waiting.
func awaitGoodbyes(t *testing.T, h *harness, want transport.GoodbyeStats) {
	t.Helper()

	require.Eventually(t, func() bool {
		got := h.srv.Goodbyes()
		got.Waiting = want.Waiting

		return got == want
	}, 10*time.Second, time.Millisecond, "goodbyes: %s, want %s", h.srv.Goodbyes(), want)
}

// rawEnd is one way the shard ends a raw session while its client goes on sending.
type rawEnd struct {
	name   string
	reason cardinalv2.GoodbyeReason
	status string
	tune   func(*transport.Options)
	// end makes the shard end the session of the player.
	end func(t *testing.T, h *harness, conn *h2Conn, player string)
}

func rawEnds() []rawEnd {
	return []rawEnd{
		{
			name: "replaced", reason: byeReplaced, status: "aborted",
			end: func(_ *testing.T, h *harness, _ *h2Conn, player string) {
				// A newer session of the same identity.
				h.open(player, h.fresh())
			},
		},
		{
			name: "flooded", reason: byeFlooded, status: "resource_exhausted",
			tune: func(o *transport.Options) { o.MaxPending = 4 },
			end: func(t *testing.T, h *harness, conn *h2Conn, _ string) {
				t.Helper()

				// More commands than the shard holds for a tick, and no tick.
				for seq := uint64(1); seq <= 5; seq++ {
					conn.data(rawPut(t, h, seq, int64(seq)), false)
				}
			},
		},
		{
			name: "oversized", reason: byeFlooded, status: "resource_exhausted",
			tune: func(o *transport.Options) { o.MaxMessageBytes = 4 << 10 },
			end: func(t *testing.T, h *harness, conn *h2Conn, _ string) {
				t.Helper()

				// A command larger than the shard reads.
				conn.data(enveloped(t, &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{
					Command: &cardinalv2.Command{Seq: 1, TypeId: h.putID, Payload: make([]byte, 8<<10)},
				}}), false)
			},
		},
	}
}

// rawProtocols are the two protocols a raw stream is read in: gRPC, whose status is in the
// trailers, and Connect's own, which writes it in the body.
var rawProtocols = []struct{ name, contentType string }{
	{name: "grpc", contentType: grpcContent},
	{name: "connect", contentType: connectStreamContent},
}

// TestAGoodbyeLeavesNothingToReset: what the end of an established session is on the wire, frame
// by frame, for a client that goes on sending until it has read the goodbye.
//
// The shard says why it ends the session in a message, and then ends nothing: what the client
// still sends arrives on a stream that is open, is read and dropped, and is answered by no frame
// at all. That is the whole of what protects the client. A shard that ended the stream here would
// have to answer those commands with RST_STREAM(STREAM_CLOSED), and a client that came to that
// reset before it had read the end would report a connection that broke, and come back. When the
// client has closed its half, the shard ends its own with the status, and a stream whose two
// halves have ended is not reset.
//
// The session is over for the shard from the goodbye on: it is out of the registry, and the
// commands that arrive after it never run and are never answered.
func TestAGoodbyeLeavesNothingToReset(t *testing.T) {
	t.Parallel()

	for _, end := range rawEnds() {
		for _, protocol := range rawProtocols {
			t.Run(end.name+"/"+protocol.name, func(t *testing.T) {
				t.Parallel()

				h := newHarness(t, func(o *transport.Options) {
					// Nothing but the client's half ends the wait.
					o.GoodbyeWait = time.Minute

					if end.tune != nil {
						end.tune(o)
					}
				})

				const player = "dana"

				conn := rawOpen(t, h, protocol.contentType, player)
				end.end(t, h, conn, player)

				goodbye := awaitGoodbye(t, conn)
				assert.Equal(t, end.reason, goodbye.GetReason())
				assert.NotEmpty(t, goodbye.GetMessage())

				// The session is over at once: the tick loop is told, and the registry holds the
				// newer session of the identity, or none.
				awaitStats(t, h, func(s transport.Stats) bool { return s.Closed == 1 })

				// The client had commands on their way. They find an open stream, and nothing
				// answers them: no reset, no end, no reply.
				said := len(conn.sent())
				before := h.srv.Stats()

				for seq := uint64(100); seq < 103; seq++ {
					conn.data(rawPut(t, h, seq, int64(seq)), false)
				}

				h.tick()
				h.tick()

				quiet := conn.settled()
				assert.Empty(
					t,
					quiet[said:],
					"the shard sent something after its goodbye: %s",
					frameNames(quiet[said:]),
				)
				assert.Empty(t, endedFrames(quiet), "the shard ended a stream its client had not closed")
				assert.Equal(
					t,
					before.Admitted,
					h.srv.Stats().Admitted,
					"a command that arrived after the goodbye was admitted",
				)
				assert.Equal(
					t,
					[]uint32{0, 0, 0},
					h.runs(100, 101, 102),
					"a command that arrived after the goodbye ran",
				)
				assert.Equal(t, uint64(1), h.srv.Goodbyes().Waiting)

				// The client closes its half. The shard ends its own with the status, and resets nothing.
				conn.data(nil, true)
				require.True(t, conn.awaitEnd(), "the shard did not end the stream: %s", frameNames(conn.sent()))

				all := conn.settled()
				t.Logf(
					"%s/%s: after the goodbye and the client's half: %s",
					end.name,
					protocol.name,
					frameNames(all[said:]),
				)

				assert.Empty(t, resets(all), "a stream whose client had closed its half was reset: %s", frameNames(all))
				assert.True(t, all[len(all)-1].ends(), "the last frame does not end the stream: %s", frameNames(all))

				if protocol.contentType != grpcContent {
					assert.Contains(t, bodyOf(all), `"code":"`+end.status+`"`)
				}

				awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 1, Answered: 1})
				assert.Zero(t, h.srv.Goodbyes().Waiting)
			})
		}
	}
}

// TestAGoodbyeNobodyAnswersIsWaitedForOnce: a client that does not close its half after a goodbye
// holds its stream for Options.GoodbyeWait and no longer. If it stopped
// sending when it read the goodbye, which is the half of the answer its safety rests on, the end
// is the status and the reset that is no failure, and nothing after it: there is no command of
// the client's left to meet a closed stream.
func TestAGoodbyeNobodyAnswersIsWaitedForOnce(t *testing.T) {
	t.Parallel()

	const wait = 400 * time.Millisecond

	for _, protocol := range rawProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, func(o *transport.Options) { o.GoodbyeWait = wait })

			conn := rawOpen(t, h, protocol.contentType, "dana")

			// The shard's wait starts when it has said the goodbye, which is after the session
			// that replaces this one is opened, and so after now: the time from here to the end
			// is the wait at least. Timed from when the client read the goodbye, which may be
			// late on a busy machine, it is not.
			replaced := time.Now()

			h.open("dana", h.fresh())

			awaitGoodbye(t, conn)
			require.True(t, conn.awaitEnd(), "the shard never ended the stream: %s", frameNames(conn.sent()))
			assert.GreaterOrEqual(t, time.Since(replaced), wait, "the shard did not wait for the client")

			ended := endedFrames(conn.settled())
			t.Logf("%s: at the end of the wait: %s", protocol.name, frameNames(ended))

			assert.Equal(t, []uint32{h2NoError}, resets(ended), "%s", frameNames(ended))
			awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 1, Unanswered: 1})
		})
	}
}

// TestSubscribeIsSaidGoodbyeAndEndsAtOnce: a session on SessionService.Subscribe has no half of
// the client's to wait for: its request ended before the session began. The client is still told
// why its session ends, in the message before the status, and the stream ends at once with no
// reset.
func TestSubscribeIsSaidGoodbyeAndEndsAtOnce(t *testing.T) {
	t.Parallel()

	for _, protocol := range rawProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, func(o *transport.Options) { o.GoodbyeWait = time.Minute })

			hello := freshHello(h)

			conn := dialH2(t, h.http.URL)
			conn.request(cardinalv2connect.SessionServiceSubscribeProcedure, protocol.contentType,
				connectVersion, "1", transport.DevPlayerIDHeader, "dana")
			conn.data(enveloped(t, &cardinalv2.SubscribeRequest{Hello: hello}), true)

			require.Eventually(t, func() bool {
				h.poll()

				return len(messagesOf(t, conn.sent())) >= 2
			}, 10*time.Second, time.Millisecond)

			h.open("dana", h.fresh())

			require.True(t, conn.awaitEnd(), "the shard never ended the stream: %s", frameNames(conn.sent()))

			all := conn.settled()

			goodbye := goodbyeOf(t, all)
			require.NotNil(t, goodbye, "no goodbye before the end: %s", frameNames(all))
			assert.Equal(t, byeReplaced, goodbye.GetReason())
			assert.Empty(t, resets(all), "%s", frameNames(all))

			if protocol.contentType != grpcContent {
				assert.Contains(t, bodyOf(all), `"code":"aborted"`)
			}

			// Said, and nothing to wait for: none of the outcomes of a wait is counted.
			assert.Equal(t, transport.GoodbyeStats{Said: 1}, h.srv.Goodbyes())
		})
	}
}

// TestEveryEndTheShardChoosesSaysGoodbye: the table under "How a stream ends" in FRAME.md, for
// the ends of an established session that the shard chooses, with the Go client: the goodbye's
// reason, the status the stream then ends with, and what the two mean for a client that wants its
// session back. The client answers each goodbye, so every stream ends with no reset.
func TestEveryEndTheShardChoosesSaysGoodbye(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		tune   func(*transport.Options)
		window int
		// end makes the shard end c's session.
		end    func(t *testing.T, h *harness, c *client)
		reason cardinalv2.GoodbyeReason
		code   connect.Code
		want   transport.StreamEnd
	}{
		{
			name: "replaced", reason: byeReplaced, code: connect.CodeAborted, want: transport.EndSuperseded,
			end: func(_ *testing.T, h *harness, _ *client) { h.open("erin", h.fresh()) },
		},
		{
			name: "flooded", reason: byeFlooded, code: connect.CodeResourceExhausted, want: transport.EndFailed,
			tune: func(o *transport.Options) { o.MaxPending = 4 },
			end: func(_ *testing.T, h *harness, c *client) {
				for seq := uint64(1); seq <= 8; seq++ {
					_ = c.sess.Send(seq, h.putID, nil)
				}
			},
		},
		{
			name: "oversized", reason: byeFlooded, code: connect.CodeResourceExhausted, want: transport.EndFailed,
			tune: func(o *transport.Options) { o.MaxMessageBytes = 4 << 10 },
			end: func(_ *testing.T, h *harness, c *client) {
				_ = c.sess.Send(1, h.putID, make([]byte, 8<<10))
			},
		},
		{
			// A reader that stops until its oldest frame has waited too long, and then reads
			// again: the write it held up goes through, and the goodbye behind it.
			name: "lagged", reason: byeLagged, code: connect.CodeUnavailable, want: transport.EndUnavailable,
			tune: func(o *transport.Options) {
				o.LagLimit, o.TeardownGrace = 300*time.Millisecond, time.Minute
			},
			window: 64 << 10,
			end: func(t *testing.T, h *harness, c *client) {
				t.Helper()

				resume := c.stall()

				for n := uint64(1); n <= 8; n++ { // 256 KiB: more than the stream's window.
					h.blast(n, 32<<10)
					h.tick()
				}

				awaitStats(t, h, func(s transport.Stats) bool { return s.Lagged == 1 })
				resume()
			},
		},
		{
			name: "stalled", reason: byeStalled, code: connect.CodeUnavailable, want: transport.EndUnavailable,
			tune: func(o *transport.Options) { o.HeldBytes = 2 << 10 },
			end: func(t *testing.T, h *harness, c *client) {
				t.Helper()

				// A journal that makes nothing durable while the ticks go on, and a durable command
				// a tick, whose replies are held for it until there are more than the shard keeps.
				h.behind.Store(true)

				for seq := uint64(1); h.srv.Stats().Stalled == 0 && seq <= 200; seq++ {
					c.buy(seq, int64(seq))
					awaitStats(t, h, func(s transport.Stats) bool { return s.Admitted == seq })
					h.tick()
				}

				require.Equal(t, uint64(1), h.srv.Stats().Stalled)
			},
		},
		{
			name: "stopping", reason: byeStopping, code: connect.CodeUnavailable, want: transport.EndUnavailable,
			end: func(t *testing.T, h *harness, _ *client) {
				t.Helper()

				// The client answers the goodbye, so the shutdown does not wait for the stream.
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()

				start := time.Now()

				require.NoError(t, h.srv.Shutdown(ctx))
				assert.Less(t, time.Since(start), 3*time.Second, "the shutdown waited for a client that had answered")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, func(o *transport.Options) {
				o.GoodbyeWait = time.Minute

				if tc.tune != nil {
					tc.tune(o)
				}
			})

			opts := h.fresh()
			opts.window = tc.window

			c := h.open("erin", opts).join()
			c.awaitTick(h.tick())

			tc.end(t, h, c)

			err := c.ended()

			goodbye, ok := errors.AsType[*transport.GoodbyeError](err)
			require.True(t, ok, "the stream ended with no goodbye: %v", err)
			assert.Equal(t, tc.reason, goodbye.Reason)
			assert.NotEmpty(t, goodbye.Message)
			assert.Equal(t, tc.want, goodbye.End())

			// The status is what it always was, and still there to be read.
			requireCode(t, tc.code, err)
			assert.Equal(t, tc.want, transport.EndOf(err))

			// The mirror the stream was applied to has the goodbye too.
			c.with(func() {
				said, kept := c.mirror.Goodbye()
				require.True(t, kept)
				assert.Equal(t, tc.reason, said.GetReason())
			})

			// Nothing more is sent on the stream: the session says why.
			sendErr := c.sess.Send(99, h.putID, nil)
			require.Error(t, sendErr)

			refused, ok := errors.AsType[*transport.GoodbyeError](sendErr)
			require.True(t, ok, "%v", sendErr)
			assert.Equal(t, tc.reason, refused.Reason)

			awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 1, Answered: 1})
		})
	}
}

// fakeShard serves SessionService.Open by hand: it reads the client's hello, sends the messages,
// and then does what after says with the stream.
func fakeShard(t *testing.T, messages []*cardinalv2.ServerMessage, after func(ctx context.Context) error) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.Handle(cardinalv2connect.SessionServiceOpenProcedure, connect.NewBidiStreamHandler(
		cardinalv2connect.SessionServiceOpenProcedure,
		func(ctx context.Context, stream *connect.BidiStream[cardinalv2.ClientMessage, cardinalv2.ServerMessage]) error {
			if _, err := stream.Receive(); err != nil {
				return err
			}

			for _, msg := range messages {
				if err := stream.Send(msg); err != nil {
					return err
				}
			}

			return after(ctx)
		},
	))

	server := httptest.NewUnstartedServer(mux)
	server.Config = transport.NewHTTPServer(mux)
	server.Start()

	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
	})

	return server.URL
}

// TestTheGoodbyeIsTheVerdict: a client that has read a goodbye knows how its session ended,
// whatever its stream does afterwards. A shard that is played by hand says goodbye and then ends
// the stream in every way but the right one: with another status, with a reset, or not at all.
// The session reports the goodbye each time. A reason the client does not know is one after which
// it stays away.
func TestTheGoodbyeIsTheVerdict(t *testing.T) {
	t.Parallel()

	hello := &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{Hello: &cardinalv2.ServerHello{
		Status: cardinalv2.HelloStatus_HELLO_STATUS_OK,
	}}}

	said := func(reason cardinalv2.GoodbyeReason) *cardinalv2.ServerMessage {
		return &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Goodbye{
			Goodbye: &cardinalv2.Goodbye{Reason: reason, Message: "by hand"},
		}}
	}

	for _, tc := range []struct {
		name   string
		reason cardinalv2.GoodbyeReason
		// after is what the shard does with the stream once it has said goodbye.
		after func(ctx context.Context) error
		want  transport.StreamEnd
	}{
		{
			name: "replaced, then a status that says the opposite", reason: byeReplaced, want: transport.EndSuperseded,
			after: func(context.Context) error { return connect.NewError(connect.CodeUnavailable, errors.New("come back")) },
		},
		{
			name: "replaced, then a reset of the stream", reason: byeReplaced, want: transport.EndSuperseded,
			after: func(context.Context) error { panic(http.ErrAbortHandler) },
		},
		{
			name: "replaced, then nothing at all", reason: byeReplaced, want: transport.EndSuperseded,
			after: func(ctx context.Context) error {
				<-ctx.Done()

				return ctx.Err()
			},
		},
		{
			name: "flooded, then a reset of the stream", reason: byeFlooded, want: transport.EndFailed,
			after: func(context.Context) error { panic(http.ErrAbortHandler) },
		},
		{
			name: "stopping, then the end of the stream with no status", reason: byeStopping, want: transport.EndUnavailable,
			after: func(context.Context) error { return nil },
		},
		{
			name: "a reason the client does not know, then a status a client comes back after", reason: 99,
			want:  transport.EndFailed,
			after: func(context.Context) error { return connect.NewError(connect.CodeUnavailable, errors.New("come back")) },
		},
		{
			name: "no reason, then the end of the stream", reason: 0, want: transport.EndFailed,
			after: func(context.Context) error { return nil },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			url := fakeShard(t, []*cardinalv2.ServerMessage{hello, said(tc.reason)}, tc.after)

			httpClient, closeIdle := transport.NewH2CClient()
			defer closeIdle()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			sess, err := transport.NewClient(httpClient, url).Open(ctx, &cardinalv2.ClientHello{}, nil)
			require.NoError(t, err)

			// The hello, and the goodbye: the session hands both over.
			for range 2 {
				_, err = sess.Receive()
				require.NoError(t, err)
			}

			// A shard that never ends the stream is waited for no longer than the caller likes.
			timer := time.AfterFunc(500*time.Millisecond, cancel)
			defer timer.Stop()

			_, err = sess.Receive()
			t.Logf("%s: the stream ended with: %v", tc.name, err)

			goodbye, ok := errors.AsType[*transport.GoodbyeError](err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.reason, goodbye.Reason)
			assert.Equal(t, "by hand", goodbye.Message)
			assert.Equal(t, tc.want, transport.EndOf(err))
			assert.Equal(t, tc.want == transport.EndUnavailable, transport.EndOf(err).MayReconnect())
		})
	}
}

// TestOneStreamOfAnIdentityWaitsAndTheRestAreBounded: what clients that say they answer a goodbye
// and never do can make the shard hold. An identity has one stream that waits: when another of
// its streams comes to wait, the one before is ended at once. All identities together have
// Options.GoodbyeWaiters, and a stream that finds no room is ended at once too. A shutdown that
// runs out of time ends the ones that still wait.
func TestOneStreamOfAnIdentityWaitsAndTheRestAreBounded(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *transport.Options) {
		o.GoodbyeWait, o.GoodbyeWaiters = time.Minute, 2
		o.TeardownGrace = 200 * time.Millisecond
	})

	// Three sessions of one identity, each replaced by the next, and none answers.
	first := rawOpen(t, h, grpcContent, "dana")
	second := rawOpen(t, h, grpcContent, "dana")

	awaitGoodbye(t, first)
	require.Eventually(t, func() bool { return h.srv.Goodbyes().Waiting == 1 }, 10*time.Second, time.Millisecond)
	assert.Empty(t, endedFrames(first.settled()), "the first stream was not waited for")

	third := rawOpen(t, h, grpcContent, "dana")

	awaitGoodbye(t, second)
	require.True(t, first.awaitEnd(), "the identity's earlier stream still waits")
	assert.Equal(t, []uint32{h2NoError}, resets(endedFrames(first.settled())))
	assert.Empty(t, endedFrames(second.settled()), "the second stream was not waited for")
	awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 2, Cut: 1})
	assert.Equal(t, uint64(1), h.srv.Goodbyes().Waiting)

	// Another identity takes the room that is left, and a third finds none.
	erin := rawOpen(t, h, grpcContent, "erin")
	h.open("erin", h.fresh())
	awaitGoodbye(t, erin)
	require.Eventually(t, func() bool { return h.srv.Goodbyes().Waiting == 2 }, 10*time.Second, time.Millisecond)

	fred := rawOpen(t, h, grpcContent, "fred")
	h.open("fred", h.fresh())
	awaitGoodbye(t, fred)
	require.True(t, fred.awaitEnd(), "a stream with no room to wait in was not ended")
	awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 4, Cut: 2})
	assert.Empty(t, endedFrames(erin.settled()))

	// The shard stops, and gives its sessions less time than the two that wait would take.
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := h.srv.Shutdown(ctx)

	assert.Less(t, time.Since(start), 5*time.Second, "the shutdown waited for clients that do not answer")
	require.NoError(t, err, "the streams that waited were cut off in time")
	require.True(t, second.awaitEnd())
	require.True(t, erin.awaitEnd())
	require.True(t, third.awaitEnd())
	assert.Zero(t, h.srv.Goodbyes().Waiting)
}

// TestWhatArrivesAfterAGoodbyeIsDroppedUpToABound: a client that goes on sending after the
// goodbye is read, and what it sends dropped, up to a bound: a megabyte, the window an HTTP/2
// stream starts with, after as much as Options.MaxMessageBytes. Then the shard stops reading and
// ends the stream.
func TestWhatArrivesAfterAGoodbyeIsDroppedUpToABound(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(o *transport.Options) { o.GoodbyeWait = time.Minute })

	conn := rawOpen(t, h, grpcContent, "dana")
	h.open("dana", h.fresh())
	awaitGoodbye(t, conn)

	// Commands with a payload that fills most of a frame, a little more of them than the bound.
	const size = 12 << 10

	command := enveloped(t, &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Command{
		Command: &cardinalv2.Command{Seq: 1, TypeId: h.putID, Payload: make([]byte, size)},
	}})

	before := h.srv.Stats()
	sent := 0

	for ; sent <= transport.GoodbyeDropBytes+size && len(endedFrames(conn.sent())) == 0; sent += size {
		conn.data(command, false)
		time.Sleep(time.Millisecond)
	}

	require.True(t, conn.awaitEnd(), "the shard went on reading")
	assert.Greater(t, sent, transport.GoodbyeDropBytes, "the shard stopped reading before the bound")
	awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 1, Cut: 1})

	h.tick()
	assert.Equal(t, before.Admitted, h.srv.Stats().Admitted)
	assert.Equal(t, before.Malformed, h.srv.Stats().Malformed, "a dropped command was looked at")
}

// TestWhatArrivesAfterAGoodbyeCountsAsItArrived: what a client sends after the goodbye counts
// against the bound as the bytes it arrived as, whatever it is. A second hello is no command, and
// a command whose payload comes many times over decodes to the last of them: neither is let past
// the bound by what it decodes to.
func TestWhatArrivesAfterAGoodbyeCountsAsItArrived(t *testing.T) {
	t.Parallel()

	// Each message fills most of a frame, as in TestWhatArrivesAfterAGoodbyeIsDroppedUpToABound.
	const size = 12 << 10

	for _, tc := range []struct {
		name    string
		message func(h *harness) []byte
	}{
		{
			name: "hello",
			message: func(h *harness) []byte {
				hello := freshHello(h)
				hello.SchemaHash = make([]byte, size)

				return enveloped(t, &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: hello}})
			},
		},
		{
			name: "repeated payload",
			message: func(h *harness) []byte {
				// Command.payload, field 3, a kilobyte at a time: only the last one is kept.
				var command []byte

				command = protowire.AppendTag(command, 2, protowire.VarintType)
				command = protowire.AppendVarint(command, uint64(h.putID))

				for range size >> 10 {
					command = protowire.AppendTag(command, 3, protowire.BytesType)
					command = protowire.AppendBytes(command, make([]byte, 1<<10))
				}

				// ClientMessage.command, field 2.
				message := protowire.AppendTag(nil, 2, protowire.BytesType)
				message = protowire.AppendBytes(message, command)

				decoded := &cardinalv2.ClientMessage{}
				require.NoError(t, proto.Unmarshal(message, decoded))
				require.Less(t, proto.Size(decoded), 2<<10, "the payload did not decode to one kilobyte")

				return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, func(o *transport.Options) { o.GoodbyeWait = time.Minute })

			conn := rawOpen(t, h, grpcContent, "dana")
			h.open("dana", h.fresh())
			awaitGoodbye(t, conn)

			message := tc.message(h)
			sent := 0

			for sent <= transport.GoodbyeDropBytes+len(message) && len(endedFrames(conn.sent())) == 0 {
				conn.data(message, false)
				sent += len(message)

				time.Sleep(time.Millisecond)
			}

			require.True(t, conn.awaitEnd(), "the shard went on reading")
			assert.Greater(t, sent, transport.GoodbyeDropBytes, "the shard stopped reading before the bound")
			awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 1, Cut: 1})
		})
	}
}

// TestTheBoundAfterAGoodbyeIsTheBytesThatArrive: the bound on what is read after a goodbye holds
// inside a message, too. One that says it is larger than the shard reads is not read to its end
// to be dropped: the shard stops at the bound. And a shard that takes larger messages reads that
// much more of a stream before it stops.
func TestTheBoundAfterAGoodbyeIsTheBytesThatArrive(t *testing.T) {
	t.Parallel()

	// What each DATA frame carries: most of a frame.
	chunk := make([]byte, 12<<10)

	for _, tc := range []struct {
		name string
		// limit is Options.MaxMessageBytes, and head the bytes sent before the chunks.
		limit int
		head  func(h *harness) []byte
		// message is what each chunk is: a whole message, or a piece of the one that head began.
		message func(h *harness) []byte
	}{
		{
			name: "inside a message larger than the shard reads", limit: transport.DefaultMaxMessageBytes,
			head: func(*harness) []byte {
				// The prefix of a message of 64 MiB, which never comes whole.
				return binary.BigEndian.AppendUint32([]byte{0}, 64<<20)
			},
			message: func(*harness) []byte { return chunk },
		},
		{
			name: "a shard that takes larger messages", limit: 3 << 20,
			head: func(*harness) []byte { return nil },
			message: func(h *harness) []byte {
				hello := freshHello(h)
				hello.SchemaHash = make([]byte, len(chunk)-64)

				return enveloped(t, &cardinalv2.ClientMessage{Kind: &cardinalv2.ClientMessage_Hello{Hello: hello}})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, func(o *transport.Options) {
				o.GoodbyeWait, o.MaxMessageBytes = time.Minute, tc.limit
			})

			// What the shard reads from the session's end on: an HTTP/2 stream's first window, and
			// a message.
			bound := transport.GoodbyeDropBytes - transport.DefaultMaxMessageBytes + tc.limit

			conn := rawOpen(t, h, grpcContent, "dana")
			h.open("dana", h.fresh())
			awaitGoodbye(t, conn)

			conn.data(tc.head(h), false)

			message := tc.message(h)
			sent := 0

			for sent <= bound+len(message) && len(endedFrames(conn.sent())) == 0 {
				conn.data(message, false)
				sent += len(message)

				time.Sleep(time.Millisecond)
			}

			require.True(t, conn.awaitEnd(), "the shard went on reading")
			assert.Greater(t, sent, bound, "the shard stopped reading before the bound")
			awaitGoodbyes(t, h, transport.GoodbyeStats{Said: 1, Cut: 1})
		})
	}
}

// TestGoodbyeIn: what is, and is not, a goodbye among the bytes of a stream, for a transport that
// must act on one before anything applies the message.
func TestGoodbyeIn(t *testing.T) {
	t.Parallel()

	marshal := func(msg *cardinalv2.ServerMessage) []byte {
		data, err := proto.Marshal(msg)
		require.NoError(t, err)

		return data
	}

	goodbye := marshal(&cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Goodbye{
		Goodbye: &cardinalv2.Goodbye{Reason: byeFlooded, Message: "too many"},
	}})
	frame := marshal(
		&cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Tick{Tick: &cardinalv2.TickFrame{Tick: 7}}},
	)

	// A field nobody knows, number 99, as a varint.
	unknown := []byte{0x98, 0x06, 0x01}

	for _, tc := range []struct {
		name string
		msg  []byte
		want bool
	}{
		{name: "a goodbye", msg: goodbye, want: true},
		{name: "a tick frame", msg: frame},
		{name: "no member at all", msg: nil},
		{name: "a goodbye behind a field nobody knows", msg: append(append([]byte{}, unknown...), goodbye...), want: true},
		{name: "a goodbye before a field nobody knows", msg: append(append([]byte{}, goodbye...), unknown...), want: true},
		{
			name: "a goodbye and then a tick frame: the last member is the one that is set",
			msg:  append(append([]byte{}, goodbye...), frame...),
		},
		{name: "a tick frame and then a goodbye", msg: append(append([]byte{}, frame...), goodbye...), want: true},
		{name: "bytes that are no message", msg: []byte{0x2a, 0x7f, 0x01}},
		{name: "field 5 as a number", msg: []byte{0x28, 0x01}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := replica.GoodbyeIn(tc.msg)
			require.Equal(t, tc.want, ok)

			if ok {
				assert.Equal(t, byeFlooded, got.GetReason())
				assert.Equal(t, "too many", got.GetMessage())
			}
		})
	}
}
