package gen

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/snapshot"
	"github.com/argus-labs/world-engine/world/wire"

	"github.com/argus-labs/world-engine/cli/commands/gen/testdata/linked"
	"github.com/argus-labs/world-engine/cli/internal/generate"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// linkedPkg is a game whose factory registers session.Signals and intershard.State, with the
// lock `world gen` wrote for it checked in.
const linkedPkg = "./testdata/linked"

// TestLinkedLockCoversTheFrameworksModules: the checked-in lock of the linked game is the one
// `world gen` writes for it, and it pins the types of the framework's subsystems the factory
// registers, although none of them is declared in the game's package.
func TestLinkedLockCoversTheFrameworksModules(t *testing.T) {
	t.Parallel()

	require.NoError(t, (&Cmd{Packages: []string{linkedPkg}, Check: true}).Run(t.Context()))

	lock, err := wire.ParseLock(linked.WireLock())
	require.NoError(t, err)

	for name, kind := range map[string]wire.Kind{
		"linked.Beacon":        wire.KindTable,
		"linked.Visits":        wire.KindVar,
		"linked.Light":         wire.KindCommand,
		"session.Connected":    wire.KindInput,
		"session.Disconnected": wire.KindInput,
		"isc.Inbox":            wire.KindVar,
		"isc.Outbound":         wire.KindVar,
		"isc.Arrived":          wire.KindInput,
		"isc.Buried":           wire.KindInput,
		"isc.Parking":          wire.KindInput,
		"isc.Inbox.Marks":      wire.KindStruct,
	} {
		typ, ok := lock.Type(name)
		require.True(t, ok, name)
		assert.Equal(t, kind, typ.Kind, name)
	}

	// wiregen generates codecs inline for both the game's own types and foreign framework types.
	code, err := os.ReadFile(filepath.Join(linkedPkg, "wire.gen.go"))
	require.NoError(t, err)
	assert.Contains(t, string(code), "// linked.Beacon\n")
	assert.Contains(t, string(code), "// isc.Inbox\n")
	assert.Contains(t, string(code), "// session.Connected\n")
}

// tinyGame is a game with one var and, where the markers stand, whatever framework subsystem a
// test adds to its factory.
const tinyGame = `// Package tiny is a game a test of package gen writes and removes again.
package tiny

import (
	"github.com/argus-labs/world-engine/world"
//import
)

// Score is the game's one var.
type Score struct {
	Points uint32
}

// Game holds the game's state.
type Game struct {
//field
	Score world.Var[Score]
}

// New registers the game's stores.
//
//world:game
func New(reg *world.Registry) *Game {
	return &Game{
//init
		Score: world.NewVar[Score](reg, "tiny.Score", world.Public),
	}
}

// Update runs one tick.
func (g *Game) Update(*world.Context) {}
`

// TestCheckFailsWhenTheManifestGainsAFrameworkModule: a game whose lock is current stops passing
// `world gen --check` the moment a framework subsystem is added to its factory, and passes again
// once the lock is generated again, with the types it had keeping their numbers.
func TestCheckFailsWhenTheManifestGainsAFrameworkModule(t *testing.T) {
	t.Parallel()

	const (
		intershardImport  = "\t\"github.com/argus-labs/world-engine/world/intershard\"\n"
		intershardField   = "\tISC      *intershard.State\n"
		intershardInit    = "\t\tISC:      intershard.NewState(reg),\n"
		intershardProcess = "\tg.ISC.Process(ctx)\n\n"
	)

	linkedGame, err := os.ReadFile(filepath.Join(linkedPkg, "linked.go"))
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(linkedGame), intershardImport))
	require.Equal(t, 1, strings.Count(string(linkedGame), intershardField))
	require.Equal(t, 1, strings.Count(string(linkedGame), intershardInit))
	require.Equal(t, 1, strings.Count(string(linkedGame), intershardProcess))

	tests := []struct {
		name string
		// without is the game before the subsystem joins its factory, and with after.
		without, with string
		// had is in the lock before, and gained in the lock generated after.
		had, gained []string
	}{
		{
			name: "intershard.State joins the linked game",
			without: strings.NewReplacer(
				intershardImport, "",
				intershardField, "",
				intershardInit, "",
				intershardProcess, "",
			).Replace(string(linkedGame)),
			with:   string(linkedGame),
			had:    []string{"public table linked.Beacon = ", "input session.Connected = "},
			gained: []string{"var isc.Inbox = ", "input isc.Arrived = ", "struct isc.Inbox.Marks {"},
		},
		{
			name:    "session.Signals joins a game with no framework subsystem",
			without: tinyGame,
			with: strings.NewReplacer(
				"//import\n", "\t\"github.com/argus-labs/world-engine/world/session\"\n",
				"//field\n", "\tSessions session.Signals\n",
				"//init\n", "\t\tSessions: session.NewSignals(reg),\n",
			).Replace(tinyGame),
			had: []string{"public var tiny.Score = "},
			gained: []string{
				"input session.Connected = ", "input session.Disconnected = ",
			},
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

			// The subsystem joins the factory: the lock no longer covers the shard.
			write(tt.with)

			err = (&Cmd{Packages: []string{pkg}, Check: true}).Run(t.Context())
			require.ErrorIs(t, err, generate.ErrDrift)
			assert.Equal(t, before, lock(), "a check writes nothing")

			// Generated again, the lock covers the subsystem.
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
// it takes from another shard: the intershard.Arrived input, from the host. It stands in for
// intershard.Link, which needs a message bus.
type neighbour struct {
	// messages is how many messages arrive, one per tick.
	messages uint64
	arrived  uint64
}

func (n *neighbour) Recovered(*world.World, uint64, world.TickNum, []string) error { return nil }

func (n *neighbour) Admit(dst []world.InputItem) ([]world.InputItem, []string) {
	if n.arrived == n.messages {
		return dst, nil
	}

	n.arrived++

	return append(dst, world.InputItem{
		Sender:  world.HostIdentity,
		Durable: true,
		Body:    &intershard.Arrived{Sender: "world.lobby", History: 7, Epoch: 1, Tick: n.arrived, Seq: 1},
	}), nil
}

func (n *neighbour) Committed(*world.TickResult, []world.Reply) []world.OutboxID { return nil }
func (n *neighbour) Durable(world.TickNum)                                       {}
func (n *neighbour) Flush(context.Context) error                                 { return nil }
func (n *neighbour) Close(context.Context) error                                 { return nil }

// linkedState is what the linked game holds, as the debug service shows it.
type linkedState struct {
	Visits string
	Inbox  string
	Beacon string
}

func readLinkedState(t *testing.T, shard *shardtest.Shard) linkedState {
	t.Helper()

	res, err := shard.Management().Debug().GetState(t.Context(), connect.NewRequest(&worldv3.GetStateRequest{}))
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

// snapshotRecovery boots a host on a copy of a snapshot directory that a running shard is
// writing, which is what a crash would have left of it, and returns what recovery found.
func snapshotRecovery(t *testing.T, dir string, opts func(string, *neighbour) shardtest.Options) server.Recovery {
	t.Helper()

	for deadline := time.Now().Add(shardtest.Timeout); ; {
		image := t.TempDir()

		// A temp file the snapshot writer is renaming into place can vanish under the copy: copy again.
		if err := os.CopyFS(image, os.DirFS(dir)); err == nil {
			h, _ := shardtest.Boot(t, opts(image, &neighbour{}))

			rec := h.Recovery()
			require.NoError(t, h.Close())

			if !rec.Fresh && rec.Snapshot > 0 {
				return rec
			}
		}

		require.True(t, time.Now().Before(deadline), "no copy of the snapshot directory held a valid snapshot")
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLinkedShardOnTheGeneratedLock: a shard whose factory registers session.Signals and
// intershard.State boots through the host on the lock `world gen` wrote, runs with sessions and
// with messages arriving from another shard, snapshots, and recovers cleanly from both a copied
// live directory and a clean stop. Both game and framework types use generated codecs.
func TestLinkedShardOnTheGeneratedLock(t *testing.T) {
	t.Parallel()

	const messages = 25

	dir := t.TempDir()

	opts := func(dir string, link *neighbour) shardtest.Options {
		return shardtest.Options{
			SnapshotDir:   dir,
			Factory:       world.MakeFactory(linked.New),
			Lock:          linked.WireLock(),
			Codecs:        linked.WireCodecs(),
			SnapshotRate:  40,
			KeepSnapshots: 10,
			Links:         []server.Link{link},
		}
	}

	// Boots: the host checked the shard's schema against the lock.
	first := shardtest.Start(t, opts(dir, &neighbour{messages: messages}))
	assert.True(t, first.Host.Recovery().Fresh)

	for _, name := range []string{"session.Connected", "isc.Inbox", "isc.Arrived", "linked.Beacon"} {
		entry, ok := first.Host.Catalog().ByName(name)
		require.True(t, ok, name)
		assert.True(t, entry.Codec.Generated(), "%s has a generated codec", name)
	}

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
		Inbox:  `{"Marks":[{"key":"world.lobby/7","value":{"Epoch":"1","Tick":"25","Seq":1}}],"Owed":[]}`,
		Beacon: `{"Lit":true,"Switched":1}`,
	}
	assert.Equal(t, want, readLinkedState(t, first))

	// Recovers from a copy of the live snapshot directory, as after a crash.
	crashed := snapshotRecovery(t, dir, opts)
	assert.False(t, crashed.Fresh)
	assert.True(t, crashed.SameSchema)
	assert.Positive(t, crashed.Snapshot)
	assert.Equal(t, crashed.Tick, crashed.Snapshot)
	assert.Nil(t, crashed.Halt)

	// Wait for multiple snapshots to reach disk, then advance beyond the latest one so a clean
	// stop writes a newer final snapshot.
	var beforeStop []world.TickNum

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ticks, err := snapshot.Ticks(dir)
		assert.NoError(c, err)
		assert.GreaterOrEqual(c, len(ticks), 4, ticks)

		beforeStop = ticks
	}, shardtest.Timeout, 10*time.Millisecond)

	current, _ := first.Tick()
	first.WaitForTick(current + 1)
	first.Stop()

	ticks, err := snapshot.Ticks(dir)
	require.NoError(t, err)
	require.NotEmpty(t, ticks)
	assert.Greater(t, ticks[0], beforeStop[0], "clean stop wrote a newer final snapshot")

	// Recovers after the clean stop, from that last snapshot: the state is what it was.
	second := shardtest.Start(t, opts(dir, &neighbour{}))

	recovered := second.Host.Recovery()
	assert.False(t, recovered.Fresh)
	assert.True(t, recovered.SameSchema)
	assert.GreaterOrEqual(t, uint64(recovered.Tick), at)
	assert.Equal(t, recovered.Tick, recovered.Snapshot)
	assert.Nil(t, recovered.Halt)
	assert.Equal(t, want, readLinkedState(t, second))

	send(second, `{"On": false}`)

	second.WaitForTick(uint64(recovered.Tick) + 60)
	assert.Equal(t, linkedState{
		Visits: `{"Sessions":2}`, Inbox: want.Inbox, Beacon: `{"Lit":false,"Switched":2}`,
	}, readLinkedState(t, second))

	second.Stop()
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
