package server_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
)

const dumpSchemaSubprocessEnv = "WORLD_SERVER_TEST_DUMP_SCHEMA_HELPER"

type setupGame struct {
	Scores world.SyncMap[world.ID, scoreRow]
	tag    string
}

func newSetupGame(tag string) func(reg *world.Registry) *setupGame {
	return func(reg *world.Registry) *setupGame {
		return &setupGame{
			Scores: world.NewSyncMap[world.ID, scoreRow](reg, "setup.Score"),
			tag:    tag,
		}
	}
}

func (*setupGame) Update(*world.Context) {}

type probeHostLink struct {
	onRecover func() error
}

func (l *probeHostLink) Recovered(world.TickNum) error {
	if l.onRecover != nil {
		return l.onRecover()
	}

	return nil
}

func (*probeHostLink) Admit(dst []world.InputItem) []world.InputItem { return dst }
func (*probeHostLink) Committed(*world.TickResult)                   {}
func (*probeHostLink) Close(context.Context) error                   { return nil }

func TestRunArgsDumpSchemaHelperProcess(t *testing.T) {
	if os.Getenv(dumpSchemaSubprocessEnv) != "1" {
		return
	}

	var args []string

	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}

	err := server.RunArgs(
		world.MakeFactory(newSetupGame("schema-only")),
		args,
		server.WithSetup(func() ([]server.Option, error) {
			return nil, errors.New("WithSetup must not run when --dump-schema is set")
		}),
	)
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error())

		os.Exit(2)
	}

	os.Exit(0)
}

func TestRunArgsDumpSchemaSkipsSetup(t *testing.T) {
	t.Parallel()

	var expected bytes.Buffer
	require.NoError(t, server.DumpSchema(world.MakeFactory(newSetupGame("schema-only")), &expected))

	for _, args := range [][]string{
		{"--dump-schema"},
		{"-dump-schema"},
		{"--dump-schema=true"},
		{"-dump-schema=true"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Parallel()

			cmdArgs := append([]string{"-test.run=^TestRunArgsDumpSchemaHelperProcess$", "--"}, args...)
			cmd := exec.CommandContext(t.Context(), os.Args[0], cmdArgs...)

			cmd.Env = append(os.Environ(), dumpSchemaSubprocessEnv+"=1")

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			err := cmd.Run()
			require.NoError(t, err, "stderr: %s", stderr.String())
			assert.Empty(t, stderr.String())
			assert.Equal(t, expected.String(), stdout.String())

			parsed, parseErr := msgpack.ParseSchema(stdout.Bytes())
			require.NoError(t, parseErr)
			assert.NotEmpty(t, parsed.SchemaHash)
		})
	}
}

func TestRunArgsNormalStartupInvokesSetupAndSurfacesError(t *testing.T) {
	t.Parallel()

	errSetupBoom := errors.New("missing required env var")

	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "default args",
			args: []string{"--dev", "--addr=127.0.0.1:0", "--admin-addr=127.0.0.1:0"},
		},
		{
			name: "dump-schema false",
			args: []string{"--dump-schema=false", "--dev", "--addr=127.0.0.1:0", "--admin-addr=127.0.0.1:0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var setupCalls, factoryCalls atomic.Int32

			factory := world.MakeFactory(func(reg *world.Registry) *setupGame {
				factoryCalls.Add(1)
				return newSetupGame("default")(reg)
			})

			err := server.RunArgs(
				factory,
				tc.args,
				server.WithSetup(func() ([]server.Option, error) {
					setupCalls.Add(1)
					return nil, errSetupBoom
				}),
			)
			require.ErrorIs(t, err, errSetupBoom)
			assert.Equal(t, int32(1), setupCalls.Load())
			assert.Equal(t, int32(0), factoryCalls.Load())
		})
	}
}

func TestRunArgsSetupWithFactoryAndCLIOverride(t *testing.T) {
	t.Setenv("WORLD_ARGUS_AUTH_URL", "https://auth.example.test")
	t.Setenv("WORLD_GAME_ID", "")

	var dumped bytes.Buffer
	require.NoError(t, server.DumpSchema(world.MakeFactory(newSetupGame("runtime-config")), &dumped))

	schemaPath := t.TempDir() + "/schema.json"
	require.NoError(t, os.WriteFile(schemaPath, dumped.Bytes(), 0o600))

	errStopBoot := errors.New("stop boot after verification")

	var (
		defaultCalls atomic.Int32
		runtimeCalls atomic.Int32
		seenTag      string
	)

	defaultFactory := world.MakeFactory(func(reg *world.Registry) *setupGame {
		defaultCalls.Add(1)
		return newSetupGame("default")(reg)
	})

	err := server.RunArgs(
		defaultFactory,
		[]string{
			"--addr=127.0.0.1:0",
			"--admin-addr=127.0.0.1:0",
			"--tick-rate=50",
			"--schema=" + schemaPath,
		},
		server.WithSetup(func() ([]server.Option, error) {
			return []server.Option{
				server.WithTickRate(30),
				// Deliberately invalid schema JSON: CLI --schema must override it.
				server.WithSchemaJSON([]byte("{invalid-json")),
				server.WithAuth(session.DevAuthenticator{}),
				server.WithFactory(func(reg *world.Registry) *setupGame {
					runtimeCalls.Add(1)
					return newSetupGame("runtime-config")(reg)
				}),
				server.WithHostLink(func(g *setupGame) server.HostLink {
					seenTag = g.tag
					return &probeHostLink{onRecover: func() error { return errStopBoot }}
				}),
			}, nil
		}),
	)
	require.ErrorIs(t, err, errStopBoot)
	assert.Equal(t, int32(0), defaultCalls.Load(), "WithFactory from WithSetup should replace default factory")
	assert.Equal(t, int32(1), runtimeCalls.Load())
	assert.Equal(t, "runtime-config", seenTag)
}

func TestNewWithSetupAndWithFactoryLiveServer(t *testing.T) {
	t.Parallel()

	var dumped bytes.Buffer
	require.NoError(t, server.DumpSchema(world.MakeFactory(newSetupGame("schema-only")), &dumped))

	expectedHashes, err := server.AcceptedSchemaHashes(dumped.Bytes())
	require.NoError(t, err)

	var defaultCalls atomic.Int32

	defaultFactory := world.MakeFactory(func(reg *world.Registry) *setupGame {
		defaultCalls.Add(1)
		return newSetupGame("schema-only")(reg)
	})

	srv, err := server.New(
		defaultFactory,
		server.WithSchemaJSON(dumped.Bytes()),
		server.WithSetup(func() ([]server.Option, error) {
			return []server.Option{
				server.WithAddr("127.0.0.1:0"),
				server.WithAdminAddr("127.0.0.1:0"),
				server.WithDevMode(true),
				server.WithTickRate(40),
				server.WithBuildStamp("setup-stamp-1"),
				server.WithFactory(newSetupGame("runtime-loaded")),
			}, nil
		}),
	)
	require.NoError(t, err)

	assert.Equal(t, int32(0), defaultCalls.Load())
	assert.Equal(t, expectedHashes, srv.AcceptedHashes())
	assert.Equal(t, "runtime-loaded", srv.World().Game().(*setupGame).tag)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx) }()

	require.Eventually(t, func() bool {
		resp, reqErr := http.Get("http://" + srv.Addr() + "/readyz")
		if reqErr != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	resp, err := http.Get("http://" + srv.AdminAddr() + "/debug/info")
	require.NoError(t, err)

	var info struct {
		TickRateHz     int      `json:"tickRateHz"`
		BuildStamp     string   `json:"buildStamp"`
		AcceptedHashes []string `json:"acceptedHashes"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&info))
	_ = resp.Body.Close()

	assert.Equal(t, 40, info.TickRateHz)
	assert.Equal(t, "setup-stamp-1", info.BuildStamp)
	assert.Equal(t, expectedHashes, info.AcceptedHashes)

	cancel()
	require.NoError(t, <-done)
}

func TestWithSetupOrderingNestingRecursionAndErrorCleanup(t *testing.T) {
	t.Parallel()

	t.Run("in-place ordering and nil options", func(t *testing.T) {
		t.Parallel()

		srv, err := server.New(
			world.MakeFactory(newSetupGame("base")),
			server.WithAddr("127.0.0.1:0"),
			server.WithAdminAddr("127.0.0.1:0"),
			server.WithDevMode(true),
			server.WithTickRate(25),
			server.WithSetup(nil),
			server.WithSetup(func() ([]server.Option, error) {
				return []server.Option{
					server.WithTickRate(40),
					server.WithFactory[*setupGame](nil),
					server.WithSetup(func() ([]server.Option, error) {
						return []server.Option{server.WithBuildStamp("nested-stamp")}, nil
					}),
				}, nil
			}),
			server.WithTickRate(60),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Close() })

		assert.Equal(t, 60, srv.World().TickRate(), "later option must override WithSetup default")
		assert.Equal(t, "base", srv.World().Game().(*setupGame).tag)
	})

	t.Run("error short-circuits remaining setups and closes auth", func(t *testing.T) {
		t.Parallel()

		errFirst := errors.New("first setup failed")
		auth := &closeTrackingAuth{}

		var secondCalls atomic.Int32

		srv, err := server.New(
			world.MakeFactory(newSetupGame("base")),
			server.WithSetup(func() ([]server.Option, error) {
				return []server.Option{server.WithAuth(auth)}, nil
			}),
			server.WithSetup(func() ([]server.Option, error) {
				return nil, errFirst
			}),
			server.WithSetup(func() ([]server.Option, error) {
				secondCalls.Add(1)
				return nil, nil
			}),
		)
		require.ErrorIs(t, err, errFirst)
		assert.Nil(t, srv)
		assert.Equal(t, int32(0), secondCalls.Load())
		assert.Equal(t, 1, auth.closed)
	})

	t.Run("recursive setup fails cleanly", func(t *testing.T) {
		t.Parallel()

		var (
			calls int
			loop  func() ([]server.Option, error)
		)

		loop = func() ([]server.Option, error) {
			calls++
			if calls > 100 {
				return nil, errors.New("safety stop")
			}

			return []server.Option{server.WithSetup(loop)}, nil
		}

		srv, err := server.New(
			world.MakeFactory(newSetupGame("base")),
			server.WithDevMode(true),
			server.WithSetup(loop),
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recursion depth")
		assert.Nil(t, srv)
	})
}

func TestAcceptedSchemaHashes(t *testing.T) {
	t.Parallel()

	t.Run("deduplicates current rolling and released hashes", func(t *testing.T) {
		t.Parallel()

		raw := []byte(`{"protocolVersion":4,"schemaHash":"hash_cur","schemaRevision":3,` +
			`"acceptedHashes":["hash_old","hash_cur","","hash_old"],` +
			`"releasedHashes":["hash_rel","hash_old","hash_cur",""],"types":[]}`)

		hashes, err := server.AcceptedSchemaHashes(raw)
		require.NoError(t, err)
		assert.Equal(t, []string{"hash_cur", "hash_old", "hash_rel"}, hashes)
	})

	t.Run("matches Server.AcceptedHashes for checked-in schema", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		require.NoError(t, server.DumpSchema(world.MakeFactory(newSetupGame("base")), &buf))

		parsed, err := msgpack.ParseSchema(buf.Bytes())
		require.NoError(t, err)

		parsed.AcceptedHashes = []string{"prev_hash_1"}
		parsed.ReleasedHashes = []string{"rel_hash_1"}

		checkedIn, err := parsed.MarshalJSONIndent()
		require.NoError(t, err)

		hashes, err := server.AcceptedSchemaHashes(checkedIn)
		require.NoError(t, err)

		srv, err := server.New(
			world.MakeFactory(newSetupGame("base")),
			server.WithAddr("127.0.0.1:0"),
			server.WithAdminAddr("127.0.0.1:0"),
			server.WithDevMode(true),
			server.WithSchemaJSON(checkedIn),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Close() })

		assert.Equal(t, srv.AcceptedHashes(), hashes)
		assert.Equal(t, []string{parsed.SchemaHash, "prev_hash_1", "rel_hash_1"}, hashes)
	})

	t.Run("rejects empty malformed and missing schemaHash inputs", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name string
			raw  []byte
		}{
			{name: "nil", raw: nil},
			{name: "empty", raw: []byte("")},
			{name: "invalid json", raw: []byte("{not-json")},
			{name: "missing schemaHash", raw: []byte(`{"protocolVersion":4,"acceptedHashes":["old"]}`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				hashes, err := server.AcceptedSchemaHashes(tc.raw)
				require.Error(t, err)
				assert.Nil(t, hashes)
			})
		}
	})
}
