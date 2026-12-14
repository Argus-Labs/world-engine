package gen

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/intershard"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/server"
	"github.com/argus-labs/world-engine/pkg/world/wire"
	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"

	"github.com/argus-labs/world-engine/cli/commands/gen/testdata/linked"
	"github.com/argus-labs/world-engine/cli/commands/replay"
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
	"github.com/argus-labs/world-engine/cli/pkg/generate"
)

// linkedPkg is a game whose manifest includes session.Module and intershard.Module, with the lock
// `world gen` wrote for it checked in. linkedMain is its shard binary.
const (
	linkedPkg  = "./testdata/linked"
	linkedMain = "./cmd"
)

// TestLinkedLockCoversTheFrameworksModules: the checked-in lock of the linked game is the one
// `world gen` writes for it, and it pins the types of the framework's modules the manifest
// includes, although none of them is declared in the game's package.
func TestLinkedLockCoversTheFrameworksModules(t *testing.T) {
	t.Parallel()

	require.NoError(t, (&Cmd{Packages: []string{linkedPkg}, Check: true}).Run(t.Context()))

	lock, err := wire.ParseLock(linked.WireLock())
	require.NoError(t, err)

	for name, kind := range map[string]wire.Kind{
		"linked.Beacon":        wire.KindComponent,
		"linked.Visits":        wire.KindSingleton,
		"linked.Light":         wire.KindCommand,
		"session.Connected":    wire.KindSignal,
		"session.Disconnected": wire.KindSignal,
		"session.Started":      wire.KindSignal,
		"isc.Inbox":            wire.KindSingleton,
		"isc.Arrived":          wire.KindSignal,
		"isc.Mark":             wire.KindStruct,
	} {
		typ, ok := lock.Type(name)
		require.True(t, ok, name)
		assert.Equal(t, kind, typ.Kind, name)
	}

	// Nothing was generated into the framework: the game's Go file holds the game's codecs only.
	code, err := os.ReadFile(filepath.Join(linkedPkg, "wire.gen.go"))
	require.NoError(t, err)
	assert.Contains(t, string(code), "// linked.Beacon\n")
	assert.NotContains(t, string(code), "isc.Inbox")
	assert.NotContains(t, string(code), "session.Connected")
}

// tinyGame is a game with one singleton and, where the two markers stand, whatever framework
// module a test adds to its manifest.
const tinyGame = `// Package tiny is a game a test of package gen writes and removes again.
package tiny

import (
	"github.com/argus-labs/world-engine/pkg/world"
//import
)

// Score is the game's one singleton.
type Score struct {
	Points uint32
}

// Modules returns the shard's manifest.
func Modules() []world.ModuleDef {
	return []world.ModuleDef{
//module
		world.Module("tiny", world.Singleton[Score](world.Public)),
	}
}
`

// TestCheckFailsWhenTheManifestGainsAFrameworkModule: a game whose lock is current stops passing
// `world gen --check` the moment a framework module is added to its manifest, and passes again
// once the lock is generated again, with the types it had keeping their numbers.
func TestCheckFailsWhenTheManifestGainsAFrameworkModule(t *testing.T) {
	t.Parallel()

	const (
		intershardImport = "\t\"github.com/argus-labs/world-engine/pkg/world/intershard\"\n"
		intershardModule = "\t\tintershard.Module(),\n"
	)

	linkedGame, err := os.ReadFile(filepath.Join(linkedPkg, "linked.go"))
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(linkedGame), intershardImport))
	require.Equal(t, 1, strings.Count(string(linkedGame), intershardModule))

	tests := []struct {
		name string
		// without is the game before the module joins its manifest, and with after.
		without, with string
		// had is in the lock before, and gained in the lock generated after.
		had, gained []string
	}{
		{
			name: "intershard.Module joins the linked game",
			without: strings.Replace(
				strings.Replace(string(linkedGame), intershardImport, "", 1),
				intershardModule,
				"",
				1,
			),
			with:   string(linkedGame),
			had:    []string{"component linked.Beacon = ", "signal session.Connected = "},
			gained: []string{"singleton isc.Inbox = ", "signal isc.Arrived = ", "struct isc.Mark {"},
		},
		{
			name:    "session.Module joins a game with no framework module",
			without: tinyGame,
			with: strings.NewReplacer(
				"//import\n", "\t\"github.com/argus-labs/world-engine/pkg/world/session\"\n",
				"//module\n", "\t\tsession.Module(),\n",
			).Replace(tinyGame),
			had: []string{"singleton tiny.Score = "},
			gained: []string{
				"signal session.Connected = ", "signal session.Disconnected = ", "signal session.Started = ",
			},
		},
		{
			// The opt-in module that lets the debug service reset a run: its signal is logged as
			// an input like any other.
			name:    "server.DebugModule joins a game with no framework module",
			without: tinyGame,
			with: strings.NewReplacer(
				"//import\n", "\t\"github.com/argus-labs/world-engine/pkg/world/server\"\n",
				"//module\n", "\t\tserver.DebugModule(),\n",
			).Replace(tinyGame),
			had:    []string{"singleton tiny.Score = "},
			gained: []string{"signal debug.ResetRequested = "},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Inside the module, so that the game can import the framework.
			//nolint:usetesting // t.TempDir is outside the module, where the game could not import anything
			dir, err := os.MkdirTemp("testdata", "run-")
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

			pkg := "./" + filepath.ToSlash(dir)
			write := func(content string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "game.go"), []byte(content), 0o600))
			}
			lock := func() string {
				text, err := os.ReadFile(filepath.Join(dir, wire.LockFileName))
				require.NoError(t, err)

				return string(text)
			}

			// The game before, and the lock generated for it.
			write(tt.without)
			require.NoError(t, (&Cmd{Packages: []string{pkg}}).Run(t.Context()))
			require.NoError(t, (&Cmd{Packages: []string{pkg}, Check: true}).Run(t.Context()))

			before := lock()
			for _, line := range tt.had {
				assert.Contains(t, before, line)
			}

			for _, line := range tt.gained {
				assert.NotContains(t, before, line)
			}

			// The module joins the manifest: the lock no longer covers the shard.
			write(tt.with)

			err = (&Cmd{Packages: []string{pkg}, Check: true}).Run(t.Context())
			require.ErrorIs(t, err, generate.ErrDrift)
			assert.Equal(t, before, lock(), "a check writes nothing")

			// Generated again, the lock covers the module.
			require.NoError(t, (&Cmd{Packages: []string{pkg}}).Run(t.Context()))
			require.NoError(t, (&Cmd{Packages: []string{pkg}, Check: true}).Run(t.Context()))

			after := lock()
			for _, line := range append(tt.had, tt.gained...) {
				assert.Contains(t, after, line)
			}

			was, err := wire.ParseLock(before)
			require.NoError(t, err)

			now, err := wire.ParseLock(after)
			require.NoError(t, err)

			for i := range was.Types {
				kept, ok := now.Type(was.Types[i].Name)
				require.True(t, ok, was.Types[i].Name)
				assert.Equal(t, was.Types[i].ID, kept.ID, was.Types[i].Name)
			}
		})
	}
}

// neighbour is a link that feeds the shard what an inter-shard link feeds it for every message
// it takes from another shard: the intershard.Arrived signal, from the host. It stands in for intershard.Link,
// which needs a message bus.
type neighbour struct {
	// messages is how many messages arrive, one per tick.
	messages uint64
	arrived  uint64
}

func (n *neighbour) Recovered(*world.World, uint64, world.TickNum) error { return nil }

func (n *neighbour) Admit(dst []world.Input) []world.Input {
	if n.arrived == n.messages {
		return dst
	}

	n.arrived++

	return append(dst, world.Input{
		Sender: world.HostIdentity,
		Body:   &intershard.Arrived{Sender: "world.lobby", History: 7, Tick: n.arrived, Seq: 1},
	})
}

func (n *neighbour) Committed(*world.TickResult, []world.Reply) {}
func (n *neighbour) Durable(world.TickNum)                      {}
func (n *neighbour) Close(context.Context) error                { return nil }

// linkedState is what the linked game holds, as the debug service shows it.
type linkedState struct {
	Visits string
	Inbox  string
	Beacon string
}

func readLinkedState(t *testing.T, shard *shardtest.Shard) linkedState {
	t.Helper()

	res, err := shard.Management().Debug().GetState(t.Context(), connect.NewRequest(&worldv2.GetStateRequest{}))
	require.NoError(t, err)

	var state linkedState

	for _, singleton := range res.Msg.GetSingletons() {
		switch singleton.GetName() {
		case "linked.Visits":
			state.Visits = singleton.GetJson()
		case "isc.Inbox":
			state.Inbox = singleton.GetJson()
		}
	}

	for _, table := range res.Msg.GetTables() {
		if table.GetName() == "linked.Beacon" {
			require.Len(t, table.GetRows(), 1)

			state.Beacon = table.GetRows()[0].GetJson()
		}
	}

	return state
}

// crashRecovery boots a host on a copy of a journal directory that a running shard is writing,
// which is what a crash would have left of it, and returns what the recovery found. It copies
// again until the copy holds ticks past its newest snapshot, so that the recovery replays some.
func crashRecovery(t *testing.T, dir string, opts func(string, *neighbour) shardtest.Options) journal.Recovery {
	t.Helper()

	for deadline := time.Now().Add(shardtest.Timeout); ; {
		image := t.TempDir()

		// A file the journal is renaming into place can vanish under the copy: copy again.
		if err := os.CopyFS(image, os.DirFS(dir)); err == nil {
			h, _ := shardtest.Boot(t, opts(image, &neighbour{}))

			rec := h.Recovery()
			require.NoError(t, h.Close())

			if rec.Replayed > 0 {
				return rec
			}
		}

		require.True(t, time.Now().Before(deadline), "no copy of the journal held a tick past its newest snapshot")
	}
}

// TestLinkedShardOnTheGeneratedLock: a shard whose manifest includes session.Module and
// intershard.Module boots through the host on the lock `world gen` wrote, runs with sessions and with
// messages arriving from another shard, snapshots, recovers after a crash and after a clean
// stop, and replays, every tick reproducing. The framework's types have no generated codec: the
// lock binds them to the codecs built from reflection.
//
// Not parallel: the shard binary that replays reads its tick rate from the environment.
func TestLinkedShardOnTheGeneratedLock(t *testing.T) {
	t.Setenv("WORLD_TICK_RATE", strconv.Itoa(shardtest.TickRate))

	const messages = 25

	dir := t.TempDir()
	// The shard logs its ticks as the game's binary, which replays them at the end, so that the
	// replay checks every tick against the outcome this process logged: logged as this test
	// binary, another build, they would replay unverified.
	version := shardtest.SimVersion(t, shardbin.Target{Dir: linkedPkg, Package: linkedMain})

	opts := func(dir string, link *neighbour) shardtest.Options {
		return shardtest.Options{
			JournalDir: dir, Modules: linked.Modules(), Lock: linked.WireLock(), Codecs: linked.WireCodecs(),
			SnapshotEvery: 40, KeepSnapshots: -1, Links: []server.Link{link}, SimVersion: version,
		}
	}

	// Boots: the host checked the shard's schema against the lock.
	first := shardtest.Start(t, opts(dir, &neighbour{messages: messages}))
	assert.True(t, first.Host.Recovery().Fresh)

	for _, name := range []string{"session.Connected", "isc.Inbox", "isc.Arrived"} {
		entry, ok := first.Host.Catalog().ByName(name)
		require.True(t, ok, name)
		assert.False(t, entry.Codec.Generated(), "%s is coded by reflection", name)
	}

	entry, ok := first.Host.Catalog().ByName("linked.Beacon")
	require.True(t, ok)
	assert.True(t, entry.Codec.Generated(), "the game's own types have generated codecs")

	// Runs: a session, whose signals the game counts, a command, and the messages.
	send := func(shard *shardtest.Shard, payload string) {
		client := shard.Client()

		desc, err := client.Describe(t.Context())
		require.NoError(t, err)

		_, reply, err := client.SendCommand(t.Context(), desc, "tester", "Light", []byte(payload),
			shardclient.AsPlayer("tester"))
		require.NoError(t, err)
		require.True(t, reply.OK(), "%+v", reply)
	}

	send(first, `{"On": true}`)

	at := first.WaitForTick(150)

	want := linkedState{
		Visits: `{"Sessions":1}`,
		Inbox:  `{"Marks":[{"key":"world.lobby/7","value":{"Tick":"25","Seq":1}}],"Owed":[]}`,
		Beacon: `{"Lit":true,"Switched":1}`,
	}
	assert.Equal(t, want, readLinkedState(t, first))

	// Recovers from what a crash would leave: the ticks past the newest snapshot are run again
	// from the log, and each is checked against the digest the log records.
	crashed := crashRecovery(t, dir, opts)
	assert.False(t, crashed.Fresh)
	assert.Positive(t, crashed.Replayed)
	assert.Zero(t, crashed.Unverified)
	assert.Nil(t, crashed.Halt)

	// A busy writer may replace a queued snapshot with a newer one. Wait for
	// genesis and three periodic snapshots to reach disk, then advance beyond
	// the latest one so a clean stop must write a distinct final snapshot.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		files, err := filepath.Glob(filepath.Join(dir, "*.snap"))
		assert.NoError(c, err)
		assert.GreaterOrEqual(c, len(files), 4, files)
	}, shardtest.Timeout, 10*time.Millisecond)

	current, _ := first.Tick()
	first.WaitForTick(current + 1)
	first.Stop()

	snapshots, err := filepath.Glob(filepath.Join(dir, "*.snap"))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(snapshots), 5, snapshots)

	// Recovers after the clean stop, from that last snapshot: the state is what it was.
	second := shardtest.Start(t, opts(dir, &neighbour{}))

	recovered := second.Host.Recovery()
	assert.False(t, recovered.Fresh)
	assert.GreaterOrEqual(t, uint64(recovered.Tick), at)
	assert.Equal(t, recovered.Tick, recovered.Snapshot)
	assert.Zero(t, recovered.Replayed)
	assert.Equal(t, want, readLinkedState(t, second))

	send(second, `{"On": false}`)

	last := second.WaitForTick(uint64(recovered.Tick) + 60)
	assert.Equal(t, linkedState{
		Visits: `{"Sessions":2}`, Inbox: want.Inbox, Beacon: `{"Lit":false,"Switched":2}`,
	}, readLinkedState(t, second))

	second.Stop()

	// Replays: `world replay` on the game's own binary reproduces and verifies every tick of both
	// runs.
	var out bytes.Buffer

	cmd := &replay.Cmd{Dir: linkedPkg, Shard: linkedMain, Journal: dir, JSON: true}
	require.NoError(t, cmd.Execute(t.Context(), &out), out.String())

	var result replay.Result
	require.NoError(t, json.Unmarshal(out.Bytes(), &result))

	assert.Equal(t, replay.OutcomeOK, result.Outcome)
	assert.Equal(t, uint64(1), result.From)
	assert.GreaterOrEqual(t, result.To, last)
	assert.Equal(t, result.To, result.Ticks, "every tick from the first reproduced")
	assert.Equal(t, result.Ticks, result.Verified, "every tick was checked against the journal")
}

func TestProjectCheckIncludesConfiguredClients(t *testing.T) {
	t.Parallel()
	//nolint:usetesting // The temporary Go package must belong to this module.
	dir, err := os.MkdirTemp("testdata", "bindings-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })
	require.NoError(t, os.WriteFile(filepath.Join(dir, "game.go"), []byte(tinyGame), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "world.toml"), []byte(`organization="example"
project="arena"
[clients]
typescript="browser"
csharp="unity"
[[shards]]
id="arena"
path="."
`), 0o600))
	opts := generate.Options{Dir: dir}
	_, err = generate.Run(t.Context(), opts)
	require.NoError(t, err)

	stale := []string{filepath.Join(dir, "browser", "tiny.gen.ts"), filepath.Join(dir, "unity", "Tiny.g.cs")}
	for _, file := range stale {
		require.NoError(t, os.Remove(file))
	}

	opts.Check = true
	report, err := generate.Run(t.Context(), opts)
	require.ErrorIs(t, err, generate.ErrDrift)

	for i, file := range stale {
		require.NoFileExists(t, file)
		stale[i], err = filepath.Abs(file)
		require.NoError(t, err)
	}

	assert.ElementsMatch(t, stale, report.Changed)
}
