package transport_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2/cardinalv2connect"
)

// refusedAttemptsEnv says how many calls each carrier of TestEveryRefusedCallerSeesARefusal makes
// as a caller the shard cannot name: a few by default, so that the test runs with the others, and
// thousands for a stress run.
const refusedAttemptsEnv = "CARDINAL_REFUSED_ATTEMPTS"

const defaultRefusedAttempts = 40

func refusedAttempts(t *testing.T) int {
	t.Helper()

	text := os.Getenv(refusedAttemptsEnv)
	if text == "" {
		return defaultRefusedAttempts
	}

	n, err := strconv.Atoi(text)
	require.NoError(t, err, refusedAttemptsEnv)

	return n
}

// refusedCarrier is one way a Go program reaches the session service: an RPC, the protocol that
// carries it and the version of HTTP under that.
type refusedCarrier struct {
	name string
	// shares is set for a carrier whose calls can share an HTTP/2 connection with a session.
	shares bool
	// call makes one call with the HTTP client and the headers, and returns the error it ended
	// with: nil when the shard served it.
	call func(ctx context.Context, httpClient *http.Client, header http.Header) error
}

// refusedCarriers returns every carrier a Go client has: Open through this package's Client, as
// the mirror helpers and the tools open their sessions, plain and with a command sent right
// behind the hello, and Subscribe and Send through the generated client; each in the Connect
// protocol, gRPC and gRPC-Web, and the two that need no HTTP/2 over HTTP/1.1 as well.
func refusedCarriers(h *harness) []refusedCarrier {
	protocols := []struct {
		name   string
		option connect.ClientOption
	}{
		{name: "connect"},
		{name: "grpc", option: connect.WithGRPC()},
		{name: "grpc-web", option: connect.WithGRPCWeb()},
	}

	hash := h.catalog.SchemaHash()
	hello := func() *cardinalv2.ClientHello {
		return &cardinalv2.ClientHello{ProtocolEpoch: h.catalog.Epoch(), SchemaHash: hash[:], ReconnectToken: []byte{}}
	}

	var carriers []refusedCarrier

	for _, protocol := range protocols {
		var options []connect.ClientOption
		if protocol.option != nil {
			options = append(options, protocol.option)
		}

		open := func(pipelined bool) func(context.Context, *http.Client, http.Header) error {
			return func(ctx context.Context, httpClient *http.Client, header http.Header) error {
				sess, err := transport.NewClient(httpClient, h.http.URL, options...).Open(ctx, hello(), header)
				if err != nil {
					return err
				}

				defer func() { _ = sess.Close() }()

				// Open returns before the shard has answered, so a caller can have a command on
				// its way behind the hello when the answer is a refusal.
				if pipelined {
					_ = sess.Send(1, h.putID, nil)
				}

				if _, err = sess.Receive(); err == nil {
					return nil
				}

				return err
			}
		}

		subscribe := func(ctx context.Context, httpClient *http.Client, header http.Header) error {
			req := connect.NewRequest(&cardinalv2.SubscribeRequest{Hello: hello()})
			maps.Copy(req.Header(), header)

			service := cardinalv2connect.NewSessionServiceClient(httpClient, h.http.URL, options...)

			stream, err := service.Subscribe(ctx, req)
			if err != nil {
				return err //nolint:wrapcheck // the test reads the Connect code off it
			}

			defer func() { _ = stream.Close() }()

			if stream.Receive() {
				return nil
			}

			return stream.Err() //nolint:wrapcheck // the test reads the Connect code off it
		}

		send := func(ctx context.Context, httpClient *http.Client, header http.Header) error {
			req := connect.NewRequest(&cardinalv2.SendRequest{
				Commands: []*cardinalv2.Command{{Seq: 1, TypeId: h.putID}},
			})
			maps.Copy(req.Header(), header)

			service := cardinalv2connect.NewSessionServiceClient(httpClient, h.http.URL, options...)

			_, err := service.Send(ctx, req)

			return err //nolint:wrapcheck // the test reads the Connect code off it
		}

		carriers = append(carriers,
			refusedCarrier{name: "open/" + protocol.name + "/h2", shares: true, call: open(false)},
			refusedCarrier{name: "open+command/" + protocol.name + "/h2", shares: true, call: open(true)},
			refusedCarrier{name: "subscribe/" + protocol.name + "/h2", shares: true, call: subscribe},
			refusedCarrier{name: "send/" + protocol.name + "/h2", shares: true, call: send},
		)

		// gRPC itself needs HTTP/2. The Connect protocol and gRPC-Web carry a request of one
		// message over HTTP/1.1.
		if protocol.name != "grpc" {
			carriers = append(carriers,
				refusedCarrier{name: "subscribe/" + protocol.name + "/h1", call: subscribe},
				refusedCarrier{name: "send/" + protocol.name + "/h1", call: send},
			)
		}
	}

	return carriers
}

// TestEveryRefusedCallerSeesARefusal: many callers the shard cannot name, on every carrier a Go
// client has, each of which must end with the status "unauthenticated" and with nothing else: a
// refusal that reached its caller as a broken stream would be tried again, and refused again.
// Sessions of callers the shard does name stream from the same shard meanwhile, one of them on
// the HTTP/2 connection half of the refused calls are made on, and must not notice.
//
// CARDINAL_REFUSED_ATTEMPTS says how many calls each carrier makes.
func TestEveryRefusedCallerSeesARefusal(t *testing.T) {
	t.Parallel()

	attempts := refusedAttempts(t)
	h := newHarness(t, nil)

	stop := h.ticks(5 * time.Millisecond)
	stopped := false

	defer func() {
		if !stopped {
			stop()
		}
	}()

	// Two callers the shard names, streaming throughout: alice on the connection the refused
	// calls share, and bob on one of his own.
	shared := &http.Client{Transport: h2cTransport(t, 0)}
	alice := h.open("alice", clientOptions{hello: h.fresh().hello, via: shared})
	bob := h.open("bob", h.fresh())

	require.Eventually(t, func() bool { return alice.ready() && bob.ready() }, 10*time.Second, time.Millisecond)

	// The two send a command every so often, by the clock: an identity may send 120 a second, and
	// a thousand refused calls take about a tenth of one.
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

	total, wrong := 0, 0

	for _, carrier := range refusedCarriers(h) {
		own := &http.Client{Transport: &http.Transport{}}
		if carrier.shares {
			own = &http.Client{Transport: h2cTransport(t, 0)}
		}

		outcomes := make(map[string]int)
		misclassified := 0

		for attempt := range attempts {
			// Every other caller sends an empty name, and the rest none. Every other call of a
			// carrier that can is made on alice's connection.
			header := http.Header{}
			if attempt%4 < 2 {
				header.Set(transport.DevPlayerIDHeader, "")
			}

			httpClient := own
			if carrier.shares && attempt%2 == 0 {
				httpClient = shared
			}

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			err := carrier.call(ctx, httpClient, header)

			cancel()

			outcome := "served"
			if err != nil {
				outcome = connect.CodeOf(err).String()
			}

			if err == nil || connect.CodeOf(err) != connect.CodeUnauthenticated {
				misclassified++

				// What the caller saw instead, once per kind.
				outcome = fmt.Sprintf("%s (%v)", outcome, err)
			}

			outcomes[outcome]++

			if time.Since(asked) >= every {
				ask()
			}
		}

		own.CloseIdleConnections()

		kinds := slices.Sorted(maps.Keys(outcomes))
		for i, kind := range kinds {
			kinds[i] = fmt.Sprintf("%s x%d", kind, outcomes[kind])
		}

		t.Logf("refused callers (%s): attempts=%d misclassified=%d; %s",
			carrier.name, attempts, misclassified, strings.Join(kinds, "; "))

		total += attempts
		wrong += misclassified
	}

	t.Logf("refused callers (every Go carrier): attempts=%d misclassified=%d", total, wrong)
	assert.Zero(t, wrong, "refused callers that saw something other than a refusal")

	// The callers the shard does name were not disturbed: the same stream, every tick, every reply.
	ask()

	for _, bystander := range []*client{alice, bob} {
		answered := func() bool { return len(bystander.repliesTo(sent)) == 1 }

		require.Eventually(t, answered, 10*time.Second, time.Millisecond,
			"stream %s got no reply to its last command", bystander.id)
	}

	stop()

	stopped = true

	for _, bystander := range []*client{alice, bob} {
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

	stats := h.srv.Stats()
	assert.Equal(t, uint64(2), stats.Opened, "a caller with no name gets no session")
	assert.Equal(t, 2, h.srv.Sessions())
	assert.EqualValues(t, total, stats.Unnamed, "every refused call was refused in the one place")
}
