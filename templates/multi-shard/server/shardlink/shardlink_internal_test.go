package shardlink

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/wire"
)

const (
	testUser     = "fixture-user"
	testPassword = "fixture-password"
	testToken    = "fixture-token"
)

func containsCredential(s string) bool {
	return strings.Contains(s, testUser) || strings.Contains(s, testPassword) || strings.Contains(s, testToken)
}

func TestRedactNATSURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"plain", "nats://127.0.0.1:4222", "nats://127.0.0.1:4222"},
		{"user and password", "nats://" + testUser + ":" + testPassword + "@127.0.0.1:4222", "nats://127.0.0.1:4222"},
		{"token", "nats://" + testToken + "@127.0.0.1:4222", "nats://127.0.0.1:4222"},
		{"no scheme", testUser + ":" + testPassword + "@nats:4222", "nats://nats:4222"},
		{"tls scheme", "tls://" + testToken + "@nats:4222", "tls://nats:4222"},
		{"query dropped", "nats://nats:4222?" + testToken, "nats://nats:4222"},
		{
			"server list",
			"nats://" + testToken + "@a:4222, nats://" + testUser + ":" + testPassword + "@b:4222,,",
			"nats://a:4222,nats://b:4222",
		},
		{"unparseable", "nats://" + testUser + ":" + testPassword + "@127.0.0.1:bad port", invalidNATSURL},
		{"empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := redactNATSURL(tt.raw)
			assert.False(t, containsCredential(got), "redacted URL leaked credentials")
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRedactNATSServerURL(t *testing.T) {
	t.Parallel()

	got := redactNATSServerURL("nats://" + testToken + ",evil.example@nats:4222")
	assert.False(t, containsCredential(got), "redacted server URL leaked credentials")
	assert.Equal(t, "nats://nats:4222", got)
}

func TestLinkInvalidURLErrorOmitsCredentials(t *testing.T) {
	t.Parallel()

	type item struct{ N int32 }

	shard, err := world.New(world.Module("m", world.Component[item]()))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock := string(wire.NewLock(schema).Format())

	link := New(Options{
		Address: "local.game",
		URL:     "nats://" + testUser + ":" + testPassword + "@127.0.0.1:bad port",
		Lock:    lock,
		Log:     zerolog.Nop(),
	})

	err = link.Recovered(shard, 1, 0)
	require.Error(t, err)
	assert.False(t, containsCredential(err.Error()), "connect error leaked credentials")
}

func TestLinkLifecycleRaceFreeAndCloseIdempotent(t *testing.T) {
	t.Parallel()

	link := New(Options{Address: "local.game", Log: zerolog.Nop()})

	const workers = 4

	retryErrs := make([]error, workers)
	dropErrs := make([]error, workers)
	closeErrs := make([]error, workers)

	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			assert.Empty(t, link.Parked())
			retryErrs[i] = link.Retry("local.chat")
			dropErrs[i] = link.Drop("local.chat")
			closeErrs[i] = link.Close(t.Context())
		})
	}

	wg.Wait()

	for i := range workers {
		require.ErrorIs(t, retryErrs[i], intershard.ErrNotParked)
		require.ErrorIs(t, dropErrs[i], intershard.ErrNotParked)
		require.NoError(t, closeErrs[i])
	}

	require.NoError(t, link.Close(t.Context()))
	require.NoError(t, link.Close(t.Context()))
}

func TestConfigurePreservesExistingLogger(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	custom := zerolog.New(&buf).Level(zerolog.WarnLevel)
	opts := server.Options{Log: custom}

	Configure("game", "proj", nil)(&opts)

	require.Len(t, opts.Links, 1)

	link, ok := opts.Links[0].(*Link)
	require.True(t, ok)

	link.opts.Log.Warn().Msg("inherited")
	assert.Contains(t, buf.String(), "inherited")
}
