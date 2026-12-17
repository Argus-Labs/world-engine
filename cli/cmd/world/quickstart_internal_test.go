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
	"github.com/argus-labs/world-engine/cli/internal/scaffold"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// quickstartPage is the documentation page TestDevLoopOnTheQuickstart follows, from the
// repository's root.
const quickstartPage = "docs/quickstart.mdx"

// quickstartFile matches a fenced Go block whose title is the path of a file of the project,
// "```go server/game/score.go", up to the fence that closes it.
var quickstartFile = regexp.MustCompile("(?ms)^```go ([^\\s`]+\\.go)\\n(.*?)^```$")

// TestDevLoopOnTheQuickstart follows docs/quickstart.mdx on a project scaffolded the way it says,
// with the Go files from the page. Also check the stale lock diagnostic when
// editing outside watch mode. TestDevWatch exercises regeneration on save.
func TestDevLoopOnTheQuickstart(t *testing.T) {
	engine, err := filepath.Abs(shardtest.RepoRoot(t))
	require.NoError(t, err)

	files := quickstartFiles(t, filepath.Join(engine, filepath.FromSlash(quickstartPage)))

	// --- world setup ../my-game -t bare from the engine checkout
	bare, err := scaffold.GetTemplateByName("bare")
	require.NoError(t, err)

	dir := filepath.Join(t.TempDir(), "my-game")
	origin, err := scaffold.Instantiate(t.Context(), *bare,
		scaffold.Source{Dir: filepath.Join(engine, "templates")}, dir)
	require.NoError(t, err)
	assert.Equal(t, engine, origin.Checkout)

	req, err := scaffold.EngineRequirement(dir)
	require.NoError(t, err)
	assert.Equal(t, scaffold.Requirement{Version: "v0.0.0", Replacement: engine}, req,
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
	assert.JSONEq(
		t,
		`[{"name":"gen","ok":true},{"name":"build","ok":true},{"name":"test","ok":true},{"name":"vet","ok":true}]`,
		out,
	)

	// --- Play from another terminal with the same listener settings as world dev.
	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	shard := p.startShard(ctx, t, "WORLD_DEBUG=true")
	client := shardclient.New(shard.url, shardclient.Management{URL: shard.management})

	p.env = p.envWith("WORLD_LISTEN="+shard.ready.Address, "WORLD_MANAGEMENT_LISTEN="+shard.ready.Management)
	world := func(args ...string) string {
		t.Helper()
		cmdOut, cmdStatus := p.world(t, append(args, "--json")...)
		require.Zero(t, cmdStatus, "world %s:\n%s", strings.Join(args, " "), cmdOut)

		return cmdOut
	}

	assert.JSONEq(t, `{"type":"object","properties":{},"additionalProperties":false,"x-field-order":[]}`,
		world("inspect", "Collect"))

	var reply struct {
		Command string
		Status  string
		Tick    uint64
	}
	decodeOnly(t, world("send", "Collect"), &reply)
	require.Equal(t, "game.Collect", reply.Command)
	require.Equal(t, "ok", reply.Status)

	var state struct {
		Entities []struct{ Owner string }
		Tables   []struct {
			Name string
			Rows []struct{ JSON string }
		}
	}
	decodeOnly(t, world("state", "Score"), &state)
	require.Len(t, state.Tables, 1)
	require.Equal(t, "game.Score", state.Tables[0].Name)
	require.Len(t, state.Tables[0].Rows, 1)
	assert.JSONEq(t, `{"Points":1}`, state.Tables[0].Rows[0].JSON)
	require.Len(t, state.Entities, 1)
	assert.Equal(t, "p:dev", state.Entities[0].Owner)

	// Reusing the default player updates the same row. Another player gets a new one.
	world("send", "Collect")
	world("send", "Collect", "-p", "lee")
	decodeOnly(t, world("state", "game.Score"), &state)
	require.Len(t, state.Tables, 1)
	require.Len(t, state.Tables[0].Rows, 2)
	assert.JSONEq(t, `{"Points":2}`, state.Tables[0].Rows[0].JSON)
	assert.JSONEq(t, `{"Points":1}`, state.Tables[0].Rows[1].JSON)
	require.Len(t, state.Entities, 2)
	assert.Equal(t, "p:lee", state.Entities[1].Owner)

	world("pause")

	at, paused, err := client.Status(ctx)
	require.NoError(t, err)
	require.True(t, paused)
	world("step")
	world("step", "5")

	stepped, paused, err := client.Status(ctx)
	require.NoError(t, err)
	require.True(t, paused)
	require.Equal(t, at+6, stepped)
	world("resume")

	last := waitForTick(ctx, t, client, reply.Tick+20)
	shard.stop(ctx, t)

	// --- world replay: every tick reproduces, the Collect's among them, and
	// the binary that wrote them verifies each.
	var clean replay.Result

	out, status = p.world(t, "replay", "--json")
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
		"server/game/score.go", "server/game/module.go", "server/game/score_test.go",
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
