package cardinal

import (
	"context"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/authn"
	"connectrpc.com/connect"
	"github.com/argus-labs/world-engine/pkg/micro"
	"github.com/argus-labs/world-engine/pkg/telemetry"
	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1/cardinalv1connect"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -------------------------------------------------------------------------------------------------
// SendCommand smoke tests
// -------------------------------------------------------------------------------------------------
// Verifies that the ConnectRPC command handler enqueues commands into the command manager and
// rejects commands addressed to the wrong shard.
// -------------------------------------------------------------------------------------------------

func TestService_SendCommand(t *testing.T) {
	t.Parallel()

	t.Run("happy path", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		fixture := newServiceFixture(t, prng, false)

		payload := testutils.SimpleCommand{Value: prng.IntN(1_000_000)}
		payloadBytes := payload.MarshalWire()
		userID := testutils.RandString(prng, 8)
		cmdPb := &iscv1.Command{
			Name:    payload.Name(),
			Address: fixture.world.address,
			Payload: payloadBytes,
		}

		_, err := fixture.svc.SendCommand(
			serviceTestContext(userID),
			connect.NewRequest(&cardinalv1.SendCommandRequest{Command: cmdPb}),
		)
		require.NoError(t, err)

		fixture.world.commands.drain()
		cmds, err := fixture.world.commands.get(fixture.commandID)
		require.NoError(t, err)
		require.Len(t, cmds, 1)
		assert.Equal(t, payload, cmds[0].payload)
		assert.Equal(t, playerSender(userID), cmds[0].sender)
	})

	t.Run("wrong address rejected", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		fixture := newServiceFixture(t, prng, false)

		payload := testutils.SimpleCommand{Value: 42}
		payloadBytes := payload.MarshalWire()
		cmdPb := &iscv1.Command{
			Name:    payload.Name(),
			Address: RandServiceAddress(prng),
			Payload: payloadBytes,
		}

		_, err := fixture.svc.SendCommand(
			serviceTestContext(testutils.RandString(prng, 8)),
			connect.NewRequest(&cardinalv1.SendCommandRequest{Command: cmdPb}),
		)
		require.Error(t, err)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		assert.Contains(t, err.Error(), "address")
	})
}

// -------------------------------------------------------------------------------------------------
// publishDefaultEvent smoke tests
// -------------------------------------------------------------------------------------------------
// Verifies that publishing a default event serializes the payload and delivers it to registered
// ConnectRPC reply waiters with round-trip integrity.
// -------------------------------------------------------------------------------------------------

func TestService_PublishDefaultEvent(t *testing.T) {
	t.Parallel()

	t.Run("reply waiter", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)
		fixture := newServiceFixture(t, prng, false)

		payload := testutils.SimpleEvent{Value: prng.Int()}
		playerID := testutils.RandString(prng, 8)

		waiter := newReplyWaiter(playerID, payload.Name())
		fixture.svc.armReplyWaiters([]*replyWaiter{waiter}) // As the tick admitting its command does

		defer fixture.svc.removeReplyWaiter(waiter)

		err := fixture.svc.publishDefaultEvent(context.Background(), eventRecord{
			kind:    eventKindDefault,
			payload: encodeTestEvent(t, payload),
		})
		require.NoError(t, err)

		out := <-waiter.done
		require.NoError(t, out.err)

		eventPb := out.event
		assert.Equal(t, payload.Name(), eventPb.GetName())
		decoded, err := testutils.SimpleEvent{}.UnmarshalWire(eventPb.GetPayload())
		require.NoError(t, err)
		assert.Equal(t, payload, decoded)
	})
}

// -------------------------------------------------------------------------------------------------
// publishInterShardCommand smoke tests
// -------------------------------------------------------------------------------------------------
// Verifies that an inter-shard command published by one service is received over the NATS ISC path
// and enqueued by the target service with correct payload and sender shard.
// -------------------------------------------------------------------------------------------------

func TestService_PublishInterShardCommand(t *testing.T) {
	t.Parallel()

	t.Run("happy path", func(t *testing.T) {
		t.Parallel()
		prng := testutils.NewRand(t)

		// Stand up two services on the same NATS.
		fixtureA := newServiceFixture(t, prng, true)
		fixtureB := newServiceFixture(t, prng, true)

		// Have service A send an inter-shard command targeting service B.
		payload := testutils.SimpleCommand{Value: prng.IntN(1_000_000)}
		err := fixtureA.svc.publishInterShardCommand(context.Background(), eventRecord{
			kind: eventKindInterShardCommand,
			payload: encodedEventPayload{
				name:    payload.Name(),
				address: fixtureB.world.address,
				data:    payload.MarshalWire(),
			},
		})
		require.NoError(t, err)
		fixtureA.svc.drainInterShardCommands() // what the tick does after dispatch

		// Drain service B and verify the command arrived with correct payload/sender.
		cmds := awaitCommands(t, fixtureB)
		assert.Equal(t, payload, cmds[0].payload)
		assert.Equal(t, shardSender(fixtureA.world.address), cmds[0].sender)
	})
}

func TestService_MountDebugServiceFinalizesIntrospection(t *testing.T) {
	t.Parallel()

	fixture := newServiceFixture(t, testutils.NewRand(t), false)
	debug := newIntrospectionTestModule()
	require.NoError(t, debug.register(introspectCommand, introspectionSample{}.Name(), introspectionSample{}))
	fixture.world.debug = debug

	mux := http.NewServeMux()
	require.NoError(t, fixture.svc.mountDebugService(mux))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client := cardinalv1connect.NewDebugServiceClient(server.Client(), server.URL)
	response, err := client.Introspect(
		context.Background(),
		connect.NewRequest(&cardinalv1.IntrospectRequest{}),
	)
	require.NoError(t, err)
	require.Empty(t, response.Msg.GetProtoDescriptorSet())
	require.NotEmpty(t, response.Msg.GetCommands())

	for _, command := range response.Msg.GetCommands() {
		require.NotNil(t, command.GetJsonSchema())
		assert.Empty(t, command.GetProtoMessageName())
	}
}

func TestService_ShutdownBeforeInitializationCompletes(t *testing.T) {
	t.Parallel()

	require.NoError(t, (&service{}).shutdown(context.Background()))
}

// -------------------------------------------------------------------------------------------------
// Fixture
// -------------------------------------------------------------------------------------------------

// awaitCommands drains fixture's world until its SimpleCommand queue has one command, and returns it.
func awaitCommands(t *testing.T, fixture *serviceFixture) []commandRecord {
	t.Helper()

	var cmds []commandRecord

	require.Eventually(t, func() bool {
		fixture.world.commands.drain()

		var err error

		cmds, err = fixture.world.commands.get(fixture.commandID)
		require.NoError(t, err)

		return len(cmds) == 1
	}, 5*time.Second, 10*time.Millisecond)

	return cmds
}

type serviceFixture struct {
	client    *micro.Client
	svc       *service
	world     *World
	commandID commandID
}

func newServiceFixture(t *testing.T, prng *rand.Rand, registerNATSEndpoints bool) *serviceFixture {
	t.Helper()

	address := RandServiceAddress(prng)
	tel := telemetry.Telemetry{
		Logger: zerolog.Nop(),
	}

	w := &World{
		state:        newECSState(),
		systemEvents: newSystemEventManager(),
		commands:     newCommandManager(),
		events:       newEventManager(1024),
		address:      address,
		tel:          tel,
	}

	svc := newService(w, AuthModeDev, "")
	w.service = svc

	// RegisterCommand is what makes the service accept SimpleCommand from clients.
	w.RegisterCommand[testutils.SimpleCommand]()
	cmdID, ok := w.commands.catalog[testutils.SimpleCommand{}.Name()]
	require.True(t, ok)

	fixture := &serviceFixture{
		svc:       svc,
		world:     w,
		commandID: cmdID,
	}

	if registerNATSEndpoints {
		client := NewTestClient(t)
		svc.client = client
		fixture.client = client
		svc.interShard = newInterShard(address, client, &w.commands, zerolog.Nop())
		// Registered after the client, so it runs first: queued sends finish before the client closes.
		t.Cleanup(func() { svc.interShard.stop(context.Background()) })

		microService := micro.NewService(client, address, &tel)

		t.Cleanup(func() { _ = microService.Close() })

		svc.microService = microService

		require.NoError(t, microService.AddPing())
		require.NoError(t, svc.interShard.start(microService, svc.commands))
		require.NoError(t, client.Flush())
	}

	return fixture
}

func serviceTestContext(userID PlayerID) context.Context {
	return authn.SetInfo(context.Background(), &Player{ID: userID})
}

// encodeTestEvent encodes v the way Event[T].Send does so tests can enqueue or publish it directly.
func encodeTestEvent(tb testing.TB, v any) encodedEventPayload {
	tb.Helper()

	name, err := valueName(v)
	require.NoError(tb, err)

	data, err := serializeValue(v)
	require.NoError(tb, err)

	return encodedEventPayload{name: name, data: data, typ: reflect.TypeOf(v)}
}

func TestService_CanceledCommandsAreNotEnqueued(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"SendCommand", "SendCommandWithReply"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			for _, expired := range []bool{false, true} {
				name := "canceled"
				if expired {
					name = "expired deadline"
				}

				t.Run(name, func(t *testing.T) {
					t.Parallel()

					fixture := newServiceFixture(t, testutils.NewRand(t), false)
					payload := testutils.SimpleCommand{Value: 42}
					cmd := &iscv1.Command{
						Name: payload.Name(), Address: fixture.world.address, Payload: payload.MarshalWire(),
					}

					var (
						ctx    context.Context
						cancel context.CancelFunc
					)

					if expired {
						ctx, cancel = context.WithDeadline(serviceTestContext("alice"), time.Unix(1, 0))
						require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					} else {
						ctx, cancel = context.WithCancel(serviceTestContext("alice"))
						cancel()
						require.ErrorIs(t, ctx.Err(), context.Canceled)
					}

					defer cancel()

					var err error
					if method == "SendCommand" {
						_, err = fixture.svc.SendCommand(
							ctx,
							connect.NewRequest(&cardinalv1.SendCommandRequest{Command: cmd}),
						)
					} else {
						_, err = fixture.svc.SendCommandWithReply(
							ctx,
							connect.NewRequest(
								&cardinalv1.SendCommandWithReplyRequest{Command: cmd, EventName: "result"},
							),
						)
					}

					require.Error(t, err)
					assert.Equal(t, connect.CodeCanceled, connect.CodeOf(err))

					fixture.world.commands.drain()
					commands, err := fixture.world.commands.get(fixture.commandID)
					require.NoError(t, err)
					assert.Empty(t, commands, "a request canceled before handler entry must not reach game systems")
				})
			}
		})
	}
}

// serveFixture serves the fixture's client-facing mux on a loopback listener as svc.server, the
// way init does, and returns its URL.
func serveFixture(t *testing.T, fixture *serviceFixture) string {
	t.Helper()

	mux, err := fixture.svc.newMux(authenticatorDev{}.authenticate)
	require.NoError(t, err)

	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	fixture.svc.server = newHTTPServer(l.Addr().String(), mux)

	go func() { _ = fixture.svc.server.Serve(l) }()

	t.Cleanup(func() { _ = fixture.svc.server.Close() })

	return "http://" + l.Addr().String()
}

// An open event stream does not hold up shutdown: shutdown ends it, closes the server, and releases
// NATS, so no inbound inter-shard command is acknowledged afterwards.
func TestService_ShutdownEndsOpenStreamsAndReleasesNATS(t *testing.T) {
	t.Parallel()

	fixture := newServiceFixture(t, testutils.NewRand(t), true)
	url := serveFixture(t, fixture)

	req := connect.NewRequest(&cardinalv1.StartEventStreamRequest{})
	req.Header().Set(devPlayerIDHeader, "alice")

	streamCtx, cancelStream := context.WithCancel(context.Background())
	t.Cleanup(cancelStream)

	stream, err := newH2CClient(t, url, nil).StartEventStream(streamCtx, req)
	require.NoError(t, err)
	require.True(t, stream.Receive(), "the stream is open")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	require.NoError(t, fixture.svc.shutdown(ctx))
	assert.False(t, stream.Receive(), "shutdown ended the stream")
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(stream.Err()), "error: %v", stream.Err())
	assert.False(t, fixture.client.IsConnected(), "shutdown closed the NATS client")

	sender := NewTestClient(t)

	sendCtx, sendCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer sendCancel()

	err = sender.SendCommand(sendCtx, micro.GetAddress("other", "sender"), fixture.world.address,
		testutils.SimpleCommand{}.Name(), testutils.SimpleCommand{Value: 1}.MarshalWire())
	require.Error(t, err, "no inter-shard command is acknowledged after shutdown")
	assert.Zero(t, fixture.world.commands.queues[fixture.commandID].len())
}
