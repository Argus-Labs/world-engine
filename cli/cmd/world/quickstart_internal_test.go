//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/commands/replay"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/worldscaffold"
)

// quickstartPage is the documentation page TestDevLoopOnTheQuickstart follows, from the
// repository's root.
const quickstartPage = "docs/quickstart.mdx"

// quickstartFile matches a fenced Go block whose title is the path of a file of the project,
// "```go shards/game/game/score.go", up to the fence that closes it.
var quickstartFile = regexp.MustCompile("(?ms)^```go ([^\\s`]+\\.go)\\n(.*?)^```$")

// TestDevLoopOnTheQuickstart follows docs/quickstart.mdx on a project scaffolded the way it says,
// with the Go files the page gives, so that the page's code compiles and its steps do what it
// says they do: setup from a local template root (`world setup --template-dir`), a test that
// fails on the stale lock until `world gen`, `world gen`, `go test`, `world vet --enforce`, a run
// that takes a Collect command, and `world replay` of its journal by the shard's ID. Not on
// Windows: it stops the shard with a signal to its process group.
func TestDevLoopOnTheQuickstart(t *testing.T) {
	engine, err := filepath.Abs(shardtest.RepoRoot(t))
	require.NoError(t, err)

	files := quickstartFiles(t, filepath.Join(engine, filepath.FromSlash(quickstartPage)))

	// --- world setup my-game -t bare --template-dir <checkout>
	bare, err := worldscaffold.GetTemplateByName("bare")
	require.NoError(t, err)

	dir := filepath.Join(t.TempDir(), "my-game")
	origin, err := worldscaffold.Instantiate(t.Context(), *bare,
		worldscaffold.Source{Dir: filepath.Join(engine, "pkg", "template")}, dir)
	require.NoError(t, err)
	assert.Equal(t, engine, origin.Checkout)

	req, err := worldscaffold.EngineRequirement(dir)
	require.NoError(t, err)
	assert.Equal(t, worldscaffold.Requirement{Version: "v0.0.0", Replacement: engine}, req,
		"a project from a local template builds against the checkout it came from")

	buildAgainst(t, dir, engine)

	p := &devProject{dir: dir, env: devLoopEnv()}

	// --- The page's files: each is new, or replaces the template's.
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.DirExists(t, filepath.Dir(path), "%s is not in the scaffolded project", name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}

	// --- go test: the feature's test passes, and the lock test names the three new types.
	out, err := p.goTest(t)
	require.Error(t, err, "go test before world gen:\n%s", out)
	assert.Contains(t, out, "--- FAIL: TestLockMatchesTheGame")
	assert.Contains(t, out, "type added: game.Score (component)")
	assert.Contains(t, out, "type added: game.Collect (command)")
	assert.Contains(t, out, "type added: game.Scored (event)")
	assert.NotContains(t, out, "--- FAIL: TestCollectCountsPoints")

	// --- world gen, and then nothing is out of date.
	out, status := p.world(t, "gen")
	require.Equal(t, 0, status, "world gen:\n%s", out)

	out, status = p.world(t, "gen", "--check")
	require.Equal(t, 0, status, "world gen --check after world gen:\n%s", out)

	out, status = p.world(t, "check", "--json")
	require.Zero(t, status, out)
	assert.JSONEq(t, `[{"name":"gen","ok":true},{"name":"test","ok":true},{"name":"vet","ok":true}]`, out)

	// --- The shard runs with a journal and takes one Collect from a player.
	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	journal := filepath.Join(t.TempDir(), "journal")
	shard := p.startShard(ctx, t, "game", "WORLD_JOURNAL_DIR="+journal, "WORLD_DEBUG=true")
	client := shardv2.New(shard.url, shardv2.Management{URL: shard.management})

	out, status = p.world(t, "debug", "inspect", "game.Collect", "--url", shard.management, "--json")
	require.Zero(t, status, out)
	assert.JSONEq(t, `{"type":"object","properties":{},"additionalProperties":false,"x-field-order":[]}`, out)
	out, status = p.world(
		t,
		"debug",
		"send",
		"game.Collect",
		"--player",
		"lee",
		"--url",
		shard.management,
		"--api",
		shard.url,
		"--json",
	)
	require.Zero(t, status, out)

	var reply struct {
		Status string
		Tick   uint64
	}
	decodeOnly(t, out, &reply)
	require.Equal(t, "ok", reply.Status)
	out, status = p.world(t, "debug", "state", "game.Score", "--url", shard.management, "--json")
	require.Zero(t, status, out)

	var state struct {
		Tables []struct {
			Name string
			Rows []struct{ JSON string }
		}
	}
	decodeOnly(t, out, &state)
	require.Len(t, state.Tables, 1)
	require.Equal(t, "game.Score", state.Tables[0].Name)
	require.Len(t, state.Tables[0].Rows, 1)
	assert.JSONEq(t, `{"Points":1}`, state.Tables[0].Rows[0].JSON)

	last := waitForTick(ctx, t, client, reply.Tick+20)
	shard.stop(ctx, t)

	// --- world replay --journal: every tick reproduces, the Collect's among them, and
	// the binary that wrote them verifies each.
	var clean replay.Result

	out, status = p.world(t, "replay", "--journal", journal, "--json")
	require.Equal(t, 0, status, "world replay:\n%s", out)
	decodeOnly(t, out, &clean)
	require.Equal(t, replay.OutcomeOK, clean.Outcome, "the replay: %+v", clean)
	assert.Equal(t, clean.Ticks, clean.Verified, "a tick of the shard's own binary was not verified")
	assert.GreaterOrEqual(t, clean.To, last)
	assert.True(t, clean.From <= reply.Tick && reply.Tick <= clean.To,
		"the Collect ran in tick %d, outside the replayed ticks %d to %d", reply.Tick, clean.From, clean.To)
}

// quickstartFiles returns the project files the page gives, by their slash-separated path in the
// project, in the order the page gives them.
func quickstartFiles(t *testing.T, page string) map[string]string {
	t.Helper()

	files := make(map[string]string)

	for _, m := range quickstartFile.FindAllStringSubmatch(readFile(t, page), -1) {
		require.NotContains(t, files, m[1], "the page gives %s twice", m[1])
		files[m[1]] = m[2]
	}

	// What the test relies on: the feature, the manifest that declares it, and its test.
	for _, name := range []string{
		"shards/game/game/score.go", "shards/game/game/module.go", "shards/game/game/score_test.go",
	} {
		require.Contains(t, files, name, "%s gives no %s", page, name)
	}

	return files
}

// goTest runs the project's tests and returns what they printed.
func (p *devProject) goTest(t *testing.T) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "test", "-count", "1", "./...") // #nosec G204 -- fixed arguments
	cmd.Dir, cmd.Env = p.dir, p.env

	out, err := cmd.CombinedOutput()

	return strings.TrimSpace(string(out)), err
}
