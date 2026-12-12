package transport_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// endedAttemptsEnv says how many sessions of each kind each carrier of
// TestEverySessionTheShardEndsIsToldWhy has the shard end: a few by default, so that the test runs
// with the others, and thousands for a stress run. The C# client's live tests read the same
// variable.
const endedAttemptsEnv = "CARDINAL_ENDED_ATTEMPTS"

const defaultEndedAttempts = 25

func endedAttempts(t *testing.T) int {
	t.Helper()

	text := os.Getenv(endedAttemptsEnv)
	if text == "" {
		return defaultEndedAttempts
	}

	n, err := strconv.Atoi(text)
	require.NoError(t, err, endedAttemptsEnv)

	return n
}

// endedSession is one session of the stress test, sending as fast as its carrier lets it until its
// stream ends.
type endedSession struct {
	// ready closes when the session has its baseline.
	ready chan struct{}
	// done closes when the stream has ended, and err is what it ended with.
	done chan struct{}
	err  error
	// close ends the session from the client's side and waits for its goroutines.
	close func()
	// sends counts the sends that went through, and sendErr is what the one that did not ended
	// with: what a session that is not ended in time reports.
	sends   atomic.Int64
	sendErr atomic.Pointer[error]
}

// noteSend counts a send, or keeps what it failed with.
func (s *endedSession) noteSend(err error) bool {
	if err != nil {
		s.sendErr.Store(&err)

		return false
	}

	s.sends.Add(1)

	return true
}

// String says how far the session's sending got.
func (s *endedSession) String() string {
	var err error
	if failed := s.sendErr.Load(); failed != nil {
		err = *failed
	}

	return fmt.Sprintf("sends=%d, the send that failed: %v", s.sends.Load(), err)
}

// endedCarrier is one way a Go program holds a session and sends on it.
type endedCarrier struct {
	name string
	// shares is set for a carrier whose sessions can share an HTTP/2 connection with another.
	shares bool
	// waits is set for a carrier whose stream the shard waits for after a goodbye: one with a
	// half of the client's that is still open.
	waits bool
	// open opens a session of the player, which sends a command the game rejects again and again
	// from the moment it has its baseline.
	open func(t *testing.T, h *harness, httpClient *http.Client, player string) *endedSession
}

// endedCarriers returns the carriers a Go client has for a session it sends on: Open through this
// package's Client, in the Connect protocol, gRPC and gRPC-Web, and Subscribe with Send through
// the generated client, over HTTP/2 and, for the two protocols that need no HTTP/2, over HTTP/1.1.
func endedCarriers() []endedCarrier {
	protocols := []struct {
		name   string
		option connect.ClientOption
	}{
		{name: "connect"},
		{name: "grpc", option: connect.WithGRPC()},
		{name: "grpc-web", option: connect.WithGRPCWeb()},
	}

	var carriers []endedCarrier

	for _, protocol := range protocols {
		var options []connect.ClientOption
		if protocol.option != nil {
			options = append(options, protocol.option)
		}

		carriers = append(carriers, endedCarrier{
			name: "open/" + protocol.name + "/h2", shares: true, waits: true,
			open: func(t *testing.T, h *harness, httpClient *http.Client, player string) *endedSession {
				t.Helper()

				return openSender(t, h, httpClient, player, protocol.option)
			},
		})

		subscribe := func(t *testing.T, h *harness, httpClient *http.Client, player string) *endedSession {
			t.Helper()

			return subscribeSender(t, h, httpClient, player, options)
		}

		carriers = append(
			carriers,
			endedCarrier{name: "subscribe+send/" + protocol.name + "/h2", shares: true, open: subscribe},
		)

		if protocol.name != "grpc" {
			carriers = append(carriers, endedCarrier{name: "subscribe+send/" + protocol.name + "/h1", open: subscribe})
		}
	}

	return carriers
}

// rejectedPut is the body of a Put the game rejects: it changes nothing, and its reply is a round
// trip.
func rejectedPut(t *testing.T, h *harness) []byte {
	t.Helper()

	codec, err := wire.CodecFor[Put](h.catalog)
	require.NoError(t, err)

	return codec.Append(nil, &Put{Value: -1})
}

// openSender opens a session on SessionService.Open and sends on its stream.
func openSender(
	t *testing.T,
	h *harness,
	httpClient *http.Client,
	player string,
	protocol connect.ClientOption,
) *endedSession {
	t.Helper()

	c, err := h.tryOpen(player, clientOptions{hello: h.fresh().hello, via: httpClient, protocol: protocol})
	require.NoError(t, err)

	s := &endedSession{ready: make(chan struct{}), done: make(chan struct{})}
	payload := rejectedPut(t, h)

	var (
		stop    atomic.Bool
		sending sync.WaitGroup
	)

	sending.Go(func() {
		for !c.ready() {
			if !c.open() {
				return
			}

			time.Sleep(100 * time.Microsecond)
		}

		close(s.ready)

		// The numbers run ahead of the replies, further than a client that keeps the window
		// would let them: the shard answers what it no longer remembers as expired, which is a
		// reply like any other here.
		for seq := uint64(1); !stop.Load(); seq++ {
			if !s.noteSend(c.sess.Send(seq, h.putID, payload)) {
				return
			}
		}
	})

	go func() {
		<-c.done

		c.mu.Lock()
		s.err = c.err
		c.mu.Unlock()

		close(s.done)
	}()

	s.close = func() {
		stop.Store(true)
		c.cancel()
		sending.Wait()
		<-s.done
	}

	return s
}

// sendBatch is how many commands a sender on SessionService.Send sends in one call: four times as
// many as a flooding session may have waiting for a tick (endedKinds), so that a tick that falls
// in the middle of a call leaves more than that on one side of it.
const sendBatch = 64

// subscribeSender opens a session on SessionService.Subscribe and sends with SessionService.Send.
func subscribeSender(
	t *testing.T, h *harness, httpClient *http.Client, player string, options []connect.ClientOption,
) *endedSession {
	t.Helper()

	service := cardinalv2connect.NewSessionServiceClient(httpClient, h.http.URL, options...)
	ctx, cancel := context.WithCancel(context.Background())

	header := http.Header{}
	header.Set(transport.DevPlayerIDHeader, player)

	// The session answers a goodbye as far as a session on Subscribe can: it reads it, and takes
	// it for how the session ended.
	req := connect.NewRequest(&cardinalv2.SubscribeRequest{Hello: h.fresh().hello})
	maps.Copy(req.Header(), header)

	stream, err := service.Subscribe(ctx, req)
	require.NoError(t, err)

	s := &endedSession{ready: make(chan struct{}), done: make(chan struct{})}
	payload := rejectedPut(t, h)
	tokens := make(chan []byte, 1)

	var (
		stop    atomic.Bool
		running sync.WaitGroup
	)

	// The stream's reader: the hello's token is what Send names, and the session has its baseline
	// with the first message that is neither the hello nor a part with more to come.
	running.Go(func() {
		defer close(s.done)

		var goodbye *cardinalv2.Goodbye

		ready := false

		for stream.Receive() {
			msg := stream.Msg()

			if hello := msg.GetHello(); hello != nil {
				tokens <- hello.GetReconnectToken()
			}

			if said := msg.GetGoodbye(); said != nil {
				goodbye = said
			}

			if base := msg.GetBaseline(); base != nil && !base.GetMore() && !ready {
				ready = true

				close(s.ready)
			}
		}

		s.err = stream.Err()

		if goodbye != nil {
			s.err = &transport.GoodbyeError{
				Reason:  goodbye.GetReason(),
				Message: goodbye.GetMessage(),
				Err:     stream.Err(),
			}
		}
	})

	running.Go(func() {
		var token []byte

		select {
		case token = <-tokens:
		case <-s.done:
			return
		}

		select {
		case <-s.ready:
		case <-s.done:
			return
		}

		// Commands in batches, as a client that queues them while a Send is on its way sends them:
		// more of them to a tick than a flooding session may have waiting, however slowly the
		// calls go (the race detector makes each a millisecond).
		for seq := uint64(1); !stop.Load(); seq += sendBatch {
			commands := make([]*cardinalv2.Command, 0, sendBatch)
			for n := range uint64(sendBatch) {
				commands = append(commands, &cardinalv2.Command{Seq: seq + n, TypeId: h.putID, Payload: payload})
			}

			send := connect.NewRequest(&cardinalv2.SendRequest{Commands: commands, ReconnectToken: token})
			maps.Copy(send.Header(), header)

			if _, err := service.Send(ctx, send); !s.noteSend(err) {
				return
			}
		}
	})

	s.close = func() {
		stop.Store(true)
		cancel()

		_ = stream.Close()

		running.Wait()
	}

	return s
}

// requireUndisturbed requires of a session that only looked on that it is open and missed
// nothing: no tick, and a reply to each of its commands 1 to sent.
func requireUndisturbed(t *testing.T, bystander *client, sent uint64) {
	t.Helper()

	assert.True(t, bystander.open(), "stream %s ended", bystander.id)

	bystander.with(func() {
		assert.Zero(t, bystander.mirror.Gaps(), "stream %s missed ticks", bystander.id)

		for seq := uint64(1); seq <= sent; seq++ {
			if assert.Len(t, bystander.replies[seq], 1, "stream %s, command %d", bystander.id, seq) {
				assert.True(t, bystander.replies[seq][0].OK(), "stream %s, command %d", bystander.id, seq)
			}
		}
	})
}

// endedKind is one way the shard ends an established session while its client sends.
type endedKind struct {
	name string
	// tune sets the shard up for it.
	tune func(*transport.Options)
	// replaces is set when a newer session of the same identity is what ends the session.
	replaces bool
	// want is what the end must be read as, code the status the stream ends with, and reason what
	// the goodbye before it says.
	want   transport.StreamEnd
	code   connect.Code
	reason cardinalv2.GoodbyeReason
}

func endedKinds() []endedKind {
	return []endedKind{
		{
			// A sender that is not to be ended for what it sends: the shard holds as many of its
			// commands as arrive.
			name: "replaced", replaces: true, want: transport.EndSuperseded, code: connect.CodeAborted,
			reason: cardinalv2.GoodbyeReason_GOODBYE_REASON_REPLACED,
			tune:   func(o *transport.Options) { o.MaxPending = 1 << 30 },
		},
		{
			name: "flooded", want: transport.EndFailed, code: connect.CodeResourceExhausted,
			reason: cardinalv2.GoodbyeReason_GOODBYE_REASON_FLOODED,
			tune:   func(o *transport.Options) { o.MaxPending = 16 },
		},
	}
}

// TestEverySessionTheShardEndsIsToldWhy: many sessions that the shard ends while their clients are
// sending, on every carrier a Go client has: a session a newer one of its identity replaces, and
// one that sends more than the shard holds. Each must read the end for what it is. A client that
// took either for a broken connection would open a new stream by itself: the flooding one to do
// it again, the replaced one to replace the session that replaced it. The newer session of a
// replaced one must be served as if nothing had been there before it, and two sessions of other
// identities stream from the same shard meanwhile, one of them on the HTTP/2 connection half of
// the ended sessions are on, and must not notice.
//
// Every one of them is told in a goodbye, and every one on Open answers it: the shard counts no
// stream that it waited for in vain, and none that it had to cut off.
//
// CARDINAL_ENDED_ATTEMPTS says how many sessions of each kind each carrier ends.
func TestEverySessionTheShardEndsIsToldWhy(t *testing.T) {
	t.Parallel()

	attempts := endedAttempts(t)

	for _, kind := range endedKinds() {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, func(o *transport.Options) {
				// Commands by the thousand, from one identity after another: not what is tested here.
				o.CommandRate = -1
				// Nor is the shard's patience. Under load a client can take longer than the default
				// second to read its goodbye or to answer it; it must still count as told and as
				// answering, not as a client that stopped reading.
				o.TeardownGrace, o.GoodbyeWait = time.Minute, time.Minute

				kind.tune(o)
			})

			stop := h.ticks(5 * time.Millisecond)
			stopped := false

			defer func() {
				if !stopped {
					stop()
				}
			}()

			shared := &http.Client{Transport: h2cTransport(t, 0)}
			alice := h.open("alice", clientOptions{hello: h.fresh().hello, via: shared})
			bob := h.open("bob", h.fresh())

			require.Eventually(t, func() bool { return alice.ready() && bob.ready() }, 10*time.Second, time.Millisecond)

			const every = 50 * time.Millisecond

			var (
				sent  uint64
				asked time.Time
			)

			ask := func() {
				sent++
				asked = time.Now()

				alice.put(sent, 1)
				bob.put(sent, 1)
			}

			total, wrong, disturbed, untold, answering := 0, 0, 0, 0, 0

			for _, carrier := range endedCarriers() {
				own := &http.Client{Transport: &http.Transport{}}
				if carrier.shares {
					own = &http.Client{Transport: h2cTransport(t, 0)}
				}

				outcomes := make(map[string]int)
				misclassified := 0

				for attempt := range attempts {
					player := fmt.Sprintf("%s-%s-%d", kind.name, carrier.name, attempt)

					httpClient := own
					if carrier.shares && attempt%2 == 0 {
						httpClient = shared
					}

					first := carrier.open(t, h, httpClient, player)

					var second *client

					if kind.replaces {
						select {
						case <-first.ready:
						case <-first.done:
						case <-time.After(20 * time.Second):
							require.FailNow(t, "the session got no baseline", "%s", player)
						}

						// The newer session, while the first sends.
						second = h.open(player, h.fresh())
					}

					select {
					case <-first.done:
					case <-time.After(20 * time.Second):
						require.FailNow(t, "the shard did not end the session", "%s: %s; shard: %+v; goodbyes: %s",
							player, first, h.srv.Stats(), h.srv.Goodbyes())
					}

					end := transport.EndOf(first.err)
					outcome := fmt.Sprintf("%s/%s", end, connect.CodeOf(first.err))

					// The goodbye, and the status behind it, which is still the one it always was.
					if goodbye, ok := errors.AsType[*transport.GoodbyeError](
						first.err,
					); !ok ||
						goodbye.Reason != kind.reason {
						untold++

						outcome = fmt.Sprintf("%s, no goodbye (%v)", outcome, first.err)
					} else {
						outcome = fmt.Sprintf("goodbye %s, then %s", goodbye.Reason, outcome)
					}

					if end != kind.want || end.MayReconnect() {
						misclassified++

						outcome = fmt.Sprintf("%s (%v)", outcome, first.err)
					}

					outcomes[outcome]++

					first.close()

					if second != nil {
						// It is served: its baseline, and the reply to a command of its own.
						second.join()
						second.put(1, -1)

						answered := func() bool { return len(second.repliesTo(1)) == 1 || !second.open() }
						require.Eventually(
							t,
							answered,
							10*time.Second,
							time.Millisecond,
							"%s: the newer session got no reply",
							player,
						)

						if !second.open() || len(second.repliesTo(1)) != 1 {
							disturbed++
						}

						second.cancel()
						<-second.done
					}

					if time.Since(asked) >= every {
						ask()
					}
				}

				own.CloseIdleConnections()

				kinds := slices.Sorted(maps.Keys(outcomes))
				for i, name := range kinds {
					kinds[i] = fmt.Sprintf("%s x%d", name, outcomes[name])
				}

				t.Logf("%s while sending (%s): attempts=%d misclassified=%d; %s",
					kind.name, carrier.name, attempts, misclassified, strings.Join(kinds, "; "))

				total += attempts
				wrong += misclassified

				if carrier.waits {
					answering += attempts
				}
			}

			t.Logf(
				"%s while sending (every Go carrier): attempts=%d misclassified=%d not told=%d newer sessions disturbed=%d",
				kind.name,
				total,
				wrong,
				untold,
				disturbed,
			)
			assert.Zero(t, wrong, "sessions that read their end as something else")
			assert.Zero(t, untold, "sessions that read no goodbye, or another one")
			assert.Zero(t, disturbed, "newer sessions that were not served")

			// The callers that only looked on were not disturbed: the same stream, every tick, every reply.
			ask()

			for _, bystander := range []*client{alice, bob} {
				answered := func() bool { return len(bystander.repliesTo(sent)) == 1 }

				require.Eventually(t, answered, 10*time.Second, time.Millisecond,
					"stream %s got no reply to its last command", bystander.id)
			}

			stop()

			stopped = true

			for _, bystander := range []*client{alice, bob} {
				requireUndisturbed(t, bystander, sent)
			}

			stats := h.srv.Stats()
			if kind.replaces {
				assert.EqualValues(t, total, stats.Superseded, "one session replaced per attempt")
			} else {
				assert.EqualValues(t, total, stats.Flooded, "one session ended for flooding per attempt")
			}

			// One goodbye per session the shard ended. Each of those on Open was waited for and
			// answered; those on Subscribe have nothing to answer with. The shard counts an answer
			// on the stream's own goroutine once the client's half has ended, which can be after
			// the client saw its end: wait until every stream on Open has an outcome.
			require.Eventually(t, func() bool {
				g := h.srv.Goodbyes()

				return g.Unwritten+g.Answered+g.Gone+g.Unanswered+g.Cut >= uint64(answering)
			}, time.Minute, time.Millisecond, "goodbyes: %s", h.srv.Goodbyes())

			said := h.srv.Goodbyes()
			t.Logf("%s while sending: goodbyes: %s", kind.name, said)
			assert.Equal(t, transport.GoodbyeStats{Said: uint64(total), Answered: uint64(answering)}, said)
		})
	}
}
