package micro

import (
	"context"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/internal/telemetry"
	"github.com/argus-labs/world-engine/internal/testutil"
	microv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/micro/v1"
	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

func TestService_AddPing(t *testing.T) {
	t.Parallel()

	t.Run("valid ping echoes request_id", func(t *testing.T) {
		t.Parallel()
		rng := testutil.NewRand(t)
		svc, client := newTestService(t, rng)

		require.NoError(t, svc.AddPing())
		require.NoError(t, client.Flush())

		const requestID = "ping-req-123"

		reqBytes, err := proto.Marshal(&microv1.Request{
			RequestId:      new(requestID),
			ServiceAddress: svc.Address,
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		msg, err := client.RequestWithContext(ctx, Endpoint(svc.Address, pingEndpoint), reqBytes)
		require.NoError(t, err)

		var resp microv1.Response
		require.NoError(t, proto.Unmarshal(msg.Data, &resp))
		assert.Equal(t, int32(codes.OK), resp.GetStatus().GetCode())
		assert.Equal(t, requestID, resp.GetRequestId())
		assert.True(t, proto.Equal(svc.Address, resp.GetServiceAddress()))
	})

	t.Run("empty payload ping returns OK without request_id", func(t *testing.T) {
		t.Parallel()
		rng := testutil.NewRand(t)
		svc, client := newTestService(t, rng)

		require.NoError(t, svc.AddPing())
		require.NoError(t, client.Flush())

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		msg, err := client.RequestWithContext(ctx, Endpoint(svc.Address, pingEndpoint), nil)
		require.NoError(t, err)

		var resp microv1.Response
		require.NoError(t, proto.Unmarshal(msg.Data, &resp))
		assert.Equal(t, int32(codes.OK), resp.GetStatus().GetCode())
		assert.Nil(t, resp.RequestId)
		assert.True(t, proto.Equal(svc.Address, resp.GetServiceAddress()))
	})

	t.Run("malformed payload ping returns Internal error status", func(t *testing.T) {
		t.Parallel()
		rng := testutil.NewRand(t)
		svc, client := newTestService(t, rng)

		require.NoError(t, svc.AddPing())
		require.NoError(t, client.Flush())

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		msg, err := client.RequestWithContext(ctx, Endpoint(svc.Address, pingEndpoint), []byte{0xff, 0xff, 0xff})
		require.NoError(t, err)

		var resp microv1.Response
		require.NoError(t, proto.Unmarshal(msg.Data, &resp))
		assert.Equal(t, int32(codes.Internal), resp.GetStatus().GetCode())
		assert.Nil(t, resp.RequestId)
		assert.True(t, proto.Equal(svc.Address, resp.GetServiceAddress()))
	})

	t.Run("duplicate AddPing returns ErrEndpointAlreadyExists", func(t *testing.T) {
		t.Parallel()
		rng := testutil.NewRand(t)
		svc, _ := newTestService(t, rng)

		require.NoError(t, svc.AddPing())
		require.ErrorIs(t, svc.AddPing(), ErrEndpointAlreadyExists)
	})

	// A reply subject outside _INBOX. could turn the ping response into a command the service never
	// sent, so the ping is dropped and nothing is published there.
	t.Run("reply outside inbox is dropped", func(t *testing.T) {
		t.Parallel()
		rng := testutil.NewRand(t)
		svc, client := newTestService(t, rng)

		require.NoError(t, svc.AddPing())

		victim := CommandRoute{To: RandServiceAddress(t, rng), Name: "privileged", From: svc.Address}.Subject()
		spoofed, err := client.SubscribeSync(victim)
		require.NoError(t, err)
		require.NoError(t, client.Flush())

		spoof, err := proto.Marshal(&microv1.Request{RequestId: new("spoof")})
		require.NoError(t, err)
		require.NoError(t, client.PublishMsg(&nats.Msg{
			Subject: Endpoint(svc.Address, pingEndpoint),
			Reply:   victim,
			Data:    spoof,
		}))

		// Follow with a legitimate ping so we know the handler drained past the spoofed message.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		msg, err := client.RequestWithContext(ctx, Endpoint(svc.Address, pingEndpoint), nil)
		require.NoError(t, err)

		var resp microv1.Response
		require.NoError(t, proto.Unmarshal(msg.Data, &resp))
		assert.Equal(t, int32(codes.OK), resp.GetStatus().GetCode())

		_, err = spoofed.NextMsg(100 * time.Millisecond)
		require.ErrorIs(t, err, nats.ErrTimeout, "service replied onto another service's command subject")
	})
}

func TestService_AddCommandDuplicate(t *testing.T) {
	t.Parallel()
	rng := testutil.NewRand(t)
	svc, _ := newTestService(t, rng)

	noop := func(context.Context, Command) error { return nil }
	require.NoError(t, svc.AddCommand("move", noop))
	require.ErrorIs(t, svc.AddCommand("move", noop), ErrEndpointAlreadyExists)
}

func TestService_CloseUnsubscribesEndpoints(t *testing.T) {
	t.Parallel()
	rng := testutil.NewRand(t)
	svc, client := newTestService(t, rng)

	require.NoError(t, svc.AddPing())
	require.NoError(t, svc.AddCommand("move", func(context.Context, Command) error { return nil }))
	require.NoError(t, client.Flush())

	require.NoError(t, svc.Close())
	require.NoError(t, svc.Close(), "Close must be idempotent")
	require.NoError(t, client.Flush())

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err := client.RequestWithContext(ctx, Endpoint(svc.Address, pingEndpoint), nil)
	require.ErrorIs(t, err, nats.ErrNoResponders)

	err = client.SendCommand(ctx, RandServiceAddress(t, rng), svc.Address, "move", nil)
	require.ErrorIs(t, err, nats.ErrNoResponders)

	// Re-registering after Close succeeds because Close cleared the endpoint table.
	require.NoError(t, svc.AddPing())
}

func TestService_ConcurrentAddAndClose(t *testing.T) {
	t.Parallel()

	rng := testutil.NewRand(t)
	svc, _ := newTestService(t, rng)
	noop := func(context.Context, Command) error { return nil }

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			_ = svc.AddCommand("cmd-"+strconv.Itoa(i), noop)
			assert.NoError(t, svc.Close())
		})
	}

	wg.Wait()
	require.NoError(t, svc.Close())
}

func newTestService(t *testing.T, prng *rand.Rand) (*Service, *Client) {
	t.Helper()

	tel := &telemetry.Telemetry{
		Logger: zerolog.Nop(),
	}
	client := NewTestClient(t)
	address := RandServiceAddress(t, prng)

	svc := NewService(client, address, tel)

	t.Cleanup(func() { _ = svc.Close() })

	return svc, client
}
