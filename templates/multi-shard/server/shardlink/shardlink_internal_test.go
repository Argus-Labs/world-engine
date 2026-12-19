package shardlink

import (
	"bytes"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	natsserver "github.com/nats-io/nats-server/v2/server"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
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

type testISCGame struct {
	isc *intershard.State
}

func (g *testISCGame) Update(ctx *world.Context) {
	g.isc.Process(ctx)
}

func containsCredential(s string) bool {
	return strings.Contains(s, testUser) ||
		strings.Contains(s, testPassword) ||
		strings.Contains(s, testToken) ||
		strings.Contains(s, "S3cretPrefix") ||
		strings.Contains(s, "tail")
}

func newTestShardAndCatalog(t *testing.T) (*world.World, *wire.Catalog) {
	t.Helper()

	shard, err := world.New(func(reg *world.Registry) world.Game {
		return &testISCGame{isc: intershard.NewState(reg)}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = shard.Close() })

	catalog, err := wire.ReflectCatalog(shard.Schema())
	require.NoError(t, err)
	require.NoError(t, shard.BindCodecs(catalog.Codecs()))

	return shard, catalog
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
		{"fragment in password", "nats://svc:S3cretPrefix#tail@host", invalidNATSURL},
		{"numeric password before fragment", "nats://svc:1234#tail@host", invalidNATSURL},
		{"empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := redactNATSURL(tt.raw)
			assert.False(t, containsCredential(got), "redacted URL leaked credentials: %q", got)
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

	shard, catalog := newTestShardAndCatalog(t)

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "space in port",
			raw:  "nats://" + testUser + ":" + testPassword + "@127.0.0.1:bad port",
		},
		{
			name: "hash in password triggers port parse error",
			raw:  "nats://svc:S3cretPrefix#tail@host",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			link := New(Options{
				Address: "local.game",
				URL:     tc.raw,
				Catalog: catalog,
				Log:     zerolog.Nop(),
			})

			err := link.Recovered(shard, 1, 0, nil)
			require.Error(t, err)
			require.ErrorIs(t, err, errInvalidNATSURL)
			assert.False(t, containsCredential(err.Error()), "connect error leaked credentials: %v", err)
			assert.NotContains(t, err.Error(), "svc")
		})
	}
}

func TestNATSLogHandlersRedactCredentials(t *testing.T) {
	t.Parallel()

	srv := natstest.RunServer(&natsserver.Options{
		Host:     "127.0.0.1",
		Port:     -1,
		NoLog:    true,
		NoSigs:   true,
		Username: testUser,
		Password: testPassword,
	})

	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})

	parsed, err := url.Parse(srv.ClientURL())
	require.NoError(t, err)

	redactedAddr := "nats://" + parsed.Host
	credURL := "nats://" + testUser + ":" + testPassword + "@" + parsed.Host

	nc, err := nats.Connect(credURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	// Confirm the live connection URL actually carries credentials before exercising the handlers.
	require.Contains(t, nc.ConnectedUrl(), testPassword)

	var buf bytes.Buffer

	link := New(Options{
		Address: "local.game",
		URL:     credURL,
		Log:     zerolog.New(&buf),
	})

	var opts nats.Options
	for _, opt := range link.natsOptions(redactNATSURL(credURL)) {
		require.NoError(t, opt(&opts))
	}

	require.NotNil(t, opts.ConnectedCB)
	require.NotNil(t, opts.ReconnectedCB)
	require.NotNil(t, opts.DisconnectedErrCB)

	// Exercise all three handlers with a live authenticated connection.
	opts.ConnectedCB(nc)
	opts.ReconnectedCB(nc)
	opts.DisconnectedErrCB(nc, errors.New("connection lost"))

	// Exercise fallback to safeURL when nc is nil and URL-error sanitization on disconnect.
	opts.ConnectedCB(nil)
	opts.ReconnectedCB(nil)
	opts.DisconnectedErrCB(nil, &url.Error{
		Op:  "parse",
		URL: "nats://svc:S3cretPrefix#tail@host",
		Err: errors.New(`invalid port ":S3cretPrefix" after host`),
	})

	logged := buf.String()
	assert.False(t, containsCredential(logged), "NATS handler logs leaked credentials:\n%s", logged)
	assert.Equal(t, 2, strings.Count(logged, `"message":"connected to NATS"`))
	assert.Equal(t, 2, strings.Count(logged, `"message":"reconnected to NATS"`))
	assert.Equal(t, 2, strings.Count(logged, `"message":"disconnected from NATS; posted messages wait in the outbox"`))
	assert.Equal(t, 6, strings.Count(logged, `"url":"`+redactedAddr+`"`))
	assert.Contains(t, logged, `"error":"invalid NATS URL"`)
}

func TestLinkLifecycleRaceFreeAndCloseIdempotent(t *testing.T) {
	t.Parallel()

	srv := natstest.RunServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		NoLog:     true,
		NoSigs:    true,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})

	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})

	shard, catalog := newTestShardAndCatalog(t)
	link := New(Options{
		Address: "local.game",
		URL:     srv.ClientURL(),
		Catalog: catalog,
		Log:     zerolog.Nop(),
	})

	// Race Recovered writing conn/inner against concurrent Parked/Retry/Drop reads.
	const readers = 4

	startRecover := make(chan struct{})
	stopReaders := make(chan struct{})

	var readerWG sync.WaitGroup
	for range readers {
		readerWG.Go(func() {
			<-startRecover

			for {
				_ = link.Parked()
				_ = link.Retry("local.chat")
				_ = link.Drop("local.chat")

				select {
				case <-stopReaders:
					return
				default:
				}
			}
		})
	}

	var (
		recErr error
		recWG  sync.WaitGroup
	)

	recWG.Go(func() {
		<-startRecover

		recErr = link.Recovered(shard, 1, 0, nil)
	})

	close(startRecover)
	recWG.Wait()
	close(stopReaders)
	readerWG.Wait()

	require.NoError(t, recErr)
	require.NotNil(t, link.inner)
	require.NotNil(t, link.conn)

	// Race concurrent Close calls against each other and against operator reads,
	// verifying that a recovered link is closed only once and cleared cleanly.
	const closers = 4

	startClose := make(chan struct{})
	closeErrs := make([]error, closers)

	var closeWG sync.WaitGroup
	for i := range closers {
		closeWG.Go(func() {
			<-startClose

			_ = link.Parked()
			closeErrs[i] = link.Close(t.Context())
			_ = link.Retry("local.chat")
			_ = link.Drop("local.chat")
		})
	}

	close(startClose)
	closeWG.Wait()

	for i := range closers {
		require.NoError(t, closeErrs[i])
	}

	assert.Nil(t, link.inner)
	assert.Nil(t, link.conn)

	// Repeated Close calls remain idempotent no-ops and operator methods report unparked.
	require.NoError(t, link.Close(t.Context()))
	require.ErrorIs(t, link.Retry("local.chat"), intershard.ErrNotParked)
	require.ErrorIs(t, link.Drop("local.chat"), intershard.ErrNotParked)
}

func TestConfigurePreservesExistingLogger(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	custom := zerolog.New(&buf).Level(zerolog.WarnLevel)
	opts := server.Options{Log: custom}

	Configure("game", "proj")(&opts)

	require.Len(t, opts.Links, 1)

	link, ok := opts.Links[0].(*Link)
	require.True(t, ok)

	link.opts.Log.Warn().Msg("inherited")
	assert.Contains(t, buf.String(), "inherited")
}
