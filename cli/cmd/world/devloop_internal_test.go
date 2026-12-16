//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"

	"github.com/argus-labs/world-engine/cli/commands/replay"
	"github.com/argus-labs/world-engine/cli/commands/schedule"
	"github.com/argus-labs/world-engine/cli/commands/vet"
	"github.com/argus-labs/world-engine/cli/internal/scaffold"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
)

// envRunCLI makes the test binary be the World CLI: main runs on the command line and exits the
// process. The dev-loop test runs the CLI's commands that way, through main as a developer's
// shell does, without linking the CLI a second time.
const envRunCLI = "WORLD_CLI_TEST_RUN_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(envRunCLI) != "" {
		main() // Exits the process with the command's status.
	}

	os.Exit(m.Run())
}

const (
	// devLoopRelease is the World Engine release the template is scaffolded at: the tag
	// `world create` clones, and the version the project's go.mod requires.
	devLoopRelease = "v0.0.0"
	// devLoopTickRate is the tick rate of the project's shard, for the run and for its replays.
	devLoopTickRate = 200
	// devLoopCommandTimeout bounds one command of the dev loop. A command may build the shard,
	// and the machine is shared.
	devLoopCommandTimeout = 5 * time.Minute
	// attacked is the player the logged command hits, and corrupted the player the corrupted
	// command hits: names of one length, so the frame keeps its size.
	attacked, corrupted = "default-3", "default-4"
)

// TestDevLoopOnAScaffoldedBasicProject walks the developer's loop on a project scaffolded
// from the basic template: scaffold, `world gen --check`, `world vet`, `world schedule`,
// run the shard with a file journal, drive it with `world debug` and a command, stop it,
// `world replay` its journal, and then again after one logged input was changed.
//
// It needs no network and no service: the project's go.mod replaces World Engine with this
// repository, the Go modules come from the module cache that built this test, and the shard
// listens on 127.0.0.1:0. Not on Windows: it stops the shard with a signal to its process group.
func TestDevLoopOnAScaffoldedBasicProject(t *testing.T) {
	p := scaffoldBasic(t)

	// --- world gen --check: the scaffolded lock and codecs are current, and a changed type is drift.
	out, status := p.world(t, "gen", "--check")
	require.Equal(t, 0, status, "world gen --check on the fresh project:\n%s", out)
	assert.Contains(t, out, "3 generated files are up to date")

	types := filepath.Join(p.dir, "server", "game", "types.go")
	original := readFile(t, types)

	edited := strings.Replace(original, "type Health struct {\n", "type Health struct {\n\tShield int\n", 1)
	require.NotEqual(t, original, edited, "the template's Health component was not found")
	require.NoError(t, os.WriteFile(types, []byte(edited), 0o600))

	out, status = p.world(t, "check", "--json")
	require.Equal(t, 1, status)

	var checks []struct {
		Name   string
		OK     bool
		Detail string
	}
	decodeOnly(t, out, &checks)
	require.Len(t, checks, 1)
	assert.Equal(t, "gen", checks[0].Name)
	assert.False(t, checks[0].OK)
	assert.Contains(t, checks[0].Detail, "world.lock")

	require.NoError(t, os.WriteFile(types, []byte(original), 0o600))

	// --- world vet: the template is clean, with findings set to fail the run.
	var vetted vet.Report

	out, status = p.world(t, "vet", "--enforce", "--json")
	require.Equal(t, 0, status, "world vet --enforce:\n%s", out)
	decodeOnly(t, out, &vetted)
	assert.Contains(t, vetted.Packages, "mygame/server/game")
	assert.Zero(t, vetted.Total, "findings: %v", vetted.Findings)

	// --- world schedule --json: one JSON document, the schedule of the project's shard.
	var sched schedule.Schedule

	out, status = p.world(t, "schedule", "--json")
	require.Equal(t, 0, status, "world schedule --json:\n%s", out)
	decodeOnly(t, out, &sched)
	assert.Equal(t, devLoopTickRate, sched.TickRate)
	assert.Contains(t, systemNames(sched.Init), "game.SpawnDefaultPlayers")
	assert.Contains(t, systemNames(sched.Systems), "game.AttackPlayerSystem")

	// --- The shard runs a few hundred ticks, takes one command, and stops.
	journal := filepath.Join(t.TempDir(), "journal")
	commandTick, lastTick := p.runShard(t, journal)

	// --- world replay: the journal reproduces, and the binary that wrote it verifies every tick.
	var clean replay.Result

	out, status = p.world(t, "replay", "--journal", journal, "--json")
	require.Equal(t, 0, status, "world replay of the journal as written:\n%s", out)
	decodeOnly(t, out, &clean)
	require.Equal(t, replay.OutcomeOK, clean.Outcome, "the replay: %+v", clean)
	assert.Equal(t, clean.Ticks, clean.Verified, "a tick of the shard's own binary was not verified")
	assert.Nil(t, clean.OpenTail, "a clean stop leaves no open tail")
	assert.Equal(t, uint64(1), clean.From, "the replay did not start at the first tick")
	assert.GreaterOrEqual(t, clean.To, lastTick, "the replay stopped before the last tick the shard was seen at")
	assert.Equal(t, clean.To-clean.From+1, clean.Ticks)
	assert.GreaterOrEqual(t, clean.Ticks, uint64(300))
	assert.Len(t, clean.Digest, 16)
	require.True(t, clean.From <= commandTick && commandTick <= clean.To,
		"the command ran in tick %d, outside the replayed ticks %d to %d", commandTick, clean.From, clean.To)

	// A replay that could not run is not a divergence: its status is 2, and it prints no result.
	out, status = p.world(t, "replay", "no-such-shard", "--journal", journal, "--json")
	require.Equal(t, 2, status, "world replay of a shard the project does not have:\n%s", out)
	assert.Empty(t, strings.TrimSpace(out))

	// --- One logged input is changed: the replay names the tick it ran in.
	corruptTheLoggedAttack(t, journal)

	var broken replay.Result

	out, status = p.world(t, "replay", "--journal", journal, "--json")
	require.Equal(t, 1, status, "world replay of the journal with a changed input:\n%s", out)
	decodeOnly(t, out, &broken)
	require.Equal(t, replay.OutcomeDiverged, broken.Outcome)
	require.NotNil(t, broken.Divergence)
	assert.Equal(t, commandTick, broken.Divergence.Tick)
	assert.NotEqual(t, broken.Divergence.Want, broken.Divergence.Got)
	assert.Equal(t, commandTick-clean.From, broken.Ticks, "every tick before the changed input reproduces")

	out, status = p.world(t, "replay", "--journal", journal)
	require.Equal(t, 1, status, "world replay of the journal with a changed input:\n%s", out)
	assert.Contains(t, out, fmt.Sprintf("Replay diverged at tick %d", commandTick))

	t.Logf("the shard ran to tick %d and took the attack in tick %d; the replay reproduced %d ticks (%d to %d, "+
		"digest %s); with the attack changed it diverged at tick %d after %d ticks (journal %s, replay %s)",
		lastTick, commandTick, clean.Ticks, clean.From, clean.To, clean.Digest,
		broken.Divergence.Tick, broken.Ticks, broken.Divergence.Want, broken.Divergence.Got)
}

// TestDevLoopOnAScaffoldedMultiShardProject scaffolds the multi-shard template and checks what
// a project with two shards adds to the loop: the generated files of both shards are current
// under the project's module name, `world vet` is clean, a shard must be named and each has its
// schedule, the project's own tests pass, and a journal replays under the names `world start`
// serves a shard with.
//
// The project is called "arena". The name sorts before the engine's import path, and a generated
// file imports both and is compared byte for byte by `world gen --check`. It is also the name of
// a package of Go's standard library, which a package at the root of the project would clash
// with.
func TestDevLoopOnAScaffoldedMultiShardProject(t *testing.T) {
	p := scaffoldProject(t, "demo", "arena")

	assert.Contains(
		t,
		readFile(t, filepath.Join(p.dir, "server", "game", "game", "wire.gen.go")),
		`"arena/server/bridge"`,
	)

	// --- world gen --check: each shard's lock and codecs are current.
	generated, code := p.world(t, "gen", "--check", "--json", "-v")
	require.Equal(t, 0, code)
	assert.JSONEq(t, `{"files":6,"changed":[]}`, generated)

	// --- world vet: both shards, and the packages they share.
	var vetted vet.Report

	out, status := p.world(t, "vet", "--enforce", "--json")
	require.Equal(t, 0, status, "world vet --enforce:\n%s", out)
	decodeOnly(t, out, &vetted)
	assert.Contains(t, vetted.Packages, "arena/server/game/game")
	assert.Contains(t, vetted.Packages, "arena/server/chat/chat")
	assert.Zero(t, vetted.Total, "findings: %v", vetted.Findings)

	// --- world schedule: with two shards one must be named, and each shard takes the other's
	// messages in a system of its own.
	out, status = p.world(t, "schedule", "--json")
	require.Equal(t, 2, status, "world schedule with no shard named:\n%s", out)

	for shard, system := range map[string]string{"game": "game.HearChatSystem", "chat": "chat.HearGameSystem"} {
		var sched schedule.Schedule

		out, status = p.world(t, "schedule", shard, "--json")
		require.Equal(t, 0, status, "world schedule %s --json:\n%s", shard, out)
		decodeOnly(t, out, &sched)
		assert.Contains(t, systemNames(sched.Systems), system)
	}

	// --- The project's own tests, which run both shards as hosts with a NATS server in the
	// test's process.
	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	tests := exec.CommandContext(ctx, "go", "test", "-count", "1", "./...") // #nosec G204 -- fixed arguments
	tests.Dir, tests.Env = p.dir, p.env

	tested, err := tests.CombinedOutput()
	require.NoError(t, err, "go test ./... in the project:\n%s", tested)

	// --- The game shard runs under the names `world start` gives it (by its ID, as `world replay
	// game` builds it), with no broker to reach.
	journal := filepath.Join(t.TempDir(), "journal")

	shard := p.startShard(ctx, t,
		"NATS_URL=nats://127.0.0.1:1", "WORLD_JOURNAL_DIR="+journal, "WORLD_DEBUG=true")
	last := waitForTick(ctx, t, shardclient.New(shard.url, shardclient.Management{URL: shard.management}), 100)
	shard.stop(ctx, t)

	// --- world replay: by the shard's ID the binary is built under world.toml's project, as it
	// was served, and the journal reproduces, every tick verified by the binary that wrote it.
	var clean replay.Result

	out, status = p.world(t, "replay", "game", "--journal", journal, "--json")
	require.Equal(t, 0, status, "world replay game:\n%s", out)
	decodeOnly(t, out, &clean)
	require.Equal(t, replay.OutcomeOK, clean.Outcome, "the replay: %+v", clean)
	assert.Equal(t, clean.Ticks, clean.Verified, "a tick of the shard's own binary was not verified")
	assert.GreaterOrEqual(t, clean.To, last)

	// By its package the binary is built as `go run` builds it by hand, under another project:
	// another configuration than the journal's. Its ticks replay, but none is verified, and the
	// replay says so with its own exit status.
	var other replay.Result

	out, status = p.world(t, "replay", "./server/game", "--journal", journal, "--json")
	require.Equal(t, 3, status, "world replay ./server/game of a journal world.toml's project wrote:\n%s", out)
	decodeOnly(t, out, &other)
	assert.Equal(t, replay.OutcomeUnverified, other.Outcome)
	assert.Zero(t, other.Verified, "a tick of another configuration was verified")
	assert.Equal(t, other.Ticks, other.Unverified)
}

// -------------------------------------------------------------------------------------------------
// The project
// -------------------------------------------------------------------------------------------------

// devProject is a project scaffolded for the test.
type devProject struct {
	// dir is the project directory.
	dir string
	// env is the environment of everything run in the project: the CLI, the go command and the
	// shard. A shard's run and its replays must see one configuration.
	env []string
}

// scaffoldBasic scaffolds the basic template into a project called "mygame".
func scaffoldBasic(t *testing.T) *devProject {
	t.Helper()

	p := scaffoldProject(t, "basic", "mygame")

	for _, generated := range []string{"world.lock", "wire.gen.go", "game.proto"} {
		assert.FileExists(t, filepath.Join(p.dir, "server", "game", generated))
	}

	return p
}

// scaffoldProject scaffolds a template, named as `world setup --template` names it, into a project
// directory of the given name, the way `world create` does: it clones the template out of a
// repository at a release tag and instantiates it. The repository is a local one that holds
// this checkout's copy of the template where World Engine's holds it, so nothing is fetched.
// The project's go.mod then replaces World Engine with this checkout.
func scaffoldProject(t *testing.T, template, project string) *devProject {
	t.Helper()

	engine, err := filepath.Abs(shardtest.RepoRoot(t))
	require.NoError(t, err)

	tmpl, err := scaffold.GetTemplateByName(template)
	require.NoError(t, err)

	subdir := filepath.FromSlash(tmpl.Subdir)
	source := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(source, subdir), os.DirFS(filepath.Join(engine, subdir))))

	repo, err := gogit.PlainInit(source, false)
	require.NoError(t, err)

	tree, err := repo.Worktree()
	require.NoError(t, err)

	_, err = tree.Add(".")
	require.NoError(t, err)

	head, err := tree.Commit("the template", &gogit.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	_, err = repo.CreateTag(devLoopRelease, head, nil)
	require.NoError(t, err)

	dir := filepath.Join(t.TempDir(), project)
	local := *tmpl
	local.URL = source
	_, err = scaffold.Instantiate(t.Context(), local, scaffold.Source{Ref: devLoopRelease}, dir)
	require.NoError(t, err)

	// What instantiation promises: a module named after the directory that requires World Engine
	// at the release and pins its CLI, the template's imports rewritten to it, and the project's
	// name in world.toml.
	goMod := readFile(t, filepath.Join(dir, "go.mod"))
	assert.Contains(t, goMod, "module "+project+"\n")
	assert.Contains(t, goMod, "require github.com/argus-labs/world-engine "+devLoopRelease+"\n")
	assert.Contains(t, goMod, "tool github.com/argus-labs/world-engine/cli/cmd/world\n")

	entry := "server"
	if template == "demo" {
		entry = "server/game"
	}

	assert.Contains(t, readFile(t, filepath.Join(dir, entry, "main.go")), `"`+project+"/"+entry+`/game"`)
	assert.Contains(t, readFile(t, filepath.Join(dir, "world.toml")), `project = "`+project+`"`)
	assert.Empty(t, filesMentioning(t, dir, "templates/"), "imports of the template were left behind")

	buildAgainst(t, dir, engine)

	return &devProject{dir: dir, env: devLoopEnv()}
}

// buildAgainst makes the project in dir build against the World Engine checkout engine, with no
// network: what `go mod tidy` does for a scaffolded project.
//
// World Engine is this checkout, and its go.sum already holds the checksum of every module
// the project can need. The project's go.mod gets World Engine's requirements, which is what
// `go mod tidy` gives a scaffolded project, without tidy's lookups of modules that only other
// platforms build. Left to -mod=mod, the go command would complete it by loading the whole
// module graph, go.mod files of modules no build uses included, and with the network off a
// module cache that has only ever built World Engine (CI's) does not have them.
func buildAgainst(t *testing.T, dir, engine string) {
	t.Helper()

	scaffolded, err := modfile.Parse("go.mod", []byte(readFile(t, filepath.Join(dir, "go.mod"))), nil)
	require.NoError(t, err)

	engineMod, err := modfile.Parse("go.mod", []byte(readFile(t, filepath.Join(engine, "go.mod"))), nil)
	require.NoError(t, err)

	for _, r := range engineMod.Require {
		scaffolded.AddNewRequire(r.Mod.Path, r.Mod.Version, true)
	}

	require.NoError(t, scaffolded.AddReplace("github.com/argus-labs/world-engine", "", engine, ""))

	replaced, err := scaffolded.Format()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), replaced, 0o600))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "go.sum"), []byte(readFile(t, filepath.Join(engine, "go.sum"))), 0o600),
	)
}

// devLoopEnv returns the environment of the project's commands: this process's, without
// whatever would configure a shard or point it at a service, with the go command kept off the
// network, and with the shard's configuration.
func devLoopEnv() []string {
	dropped := []string{
		"WORLD_", "CARDINAL_", "OTEL_", "SENTRY_", "POSTHOG_", "LOG_", "GOFLAGS=", "GOPROXY=", "GOSUMDB=", "GOWORK=",
		envRunCLI + "=", envDelegated + "=",
	}

	var env []string

	for _, kv := range os.Environ() {
		if !slices.ContainsFunc(dropped, func(prefix string) bool { return strings.HasPrefix(kv, prefix) }) {
			env = append(env, kv)
		}
	}

	// -buildvcs=false: the project is in no repository, and a temporary directory may be under
	// one that is not the project's.
	goFlags := strings.TrimSpace(os.Getenv("GOFLAGS") + " -mod=mod -buildvcs=false")

	return append(env,
		"GOFLAGS="+goFlags,
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOWORK=off",
		// A snapshot every 100 ticks, all of them kept: the replay starts at the first tick and
		// passes the snapshots, however long the machine takes to stop the shard.
		"WORLD_TICK_RATE="+strconv.Itoa(devLoopTickRate),
		"WORLD_SNAPSHOT_RATE=100",
		"WORLD_SNAPSHOT_KEEP=-1",
		"LOG_FORMAT=json",
		"LOG_LEVEL=info",
	)
}

// envWith returns the project's environment with more variables, for one process.
func (p *devProject) envWith(more ...string) []string {
	return slices.Concat(p.env, more)
}

// world runs the World CLI with the arguments in the project directory, and returns what it
// wrote to standard output and its exit status. The CLI is this test binary: see envRunCLI.
func (p *devProject) world(t *testing.T, args ...string) (string, int) {
	t.Helper()

	self, err := os.Executable()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, self, args...) // #nosec G204 -- this test binary, run as the CLI
	cmd.Dir = p.dir
	// envDelegated: the project pins its CLI as a Go tool, and this binary is that CLI already.
	cmd.Env = p.envWith(envRunCLI+"=1", envDelegated+"=1")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 10 * time.Second

	err = cmd.Run()

	var exit *exec.ExitError

	switch {
	case err == nil:
		return stdout.String(), 0
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		t.Logf("world %s: exit status %d\n%s", strings.Join(args, " "), exit.ExitCode(), stderr.String())

		return stdout.String(), exit.ExitCode()
	default:
		require.NoError(t, err, "world %s did not run:\n%s", strings.Join(args, " "), stderr.String())

		return "", -1
	}
}

// -------------------------------------------------------------------------------------------------
// The shard
// -------------------------------------------------------------------------------------------------

// runShard runs the project's shard with `go run`, as `world replay` builds it, with a file
// journal in dir, and stops it after a few hundred ticks with SIGINT, as Ctrl-C does. While it
// runs, `world debug` pauses, steps and resumes it, and a session sends one attack. It returns the
// tick the attack ran in and the last tick the shard was seen at.
func (p *devProject) runShard(t *testing.T, dir string) (uint64, uint64) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	// The shard `world replay` replays with no shard named: the project's only one, by its ID.
	shard := p.startShard(ctx, t, "WORLD_JOURNAL_DIR="+dir, "WORLD_DEBUG=true")
	url, management := shard.url, shard.management

	require.NotEqual(t, url, management, "the shard serves its debug service where players reach it")

	client := shardclient.New(url, shardclient.Management{URL: management})

	// The first snapshot is behind the command, so the replay crosses one before it reaches it.
	waitForTick(ctx, t, client, 120)

	// The debugger, through the CLI: paused, the shard runs exactly the ticks it is stepped.
	out, status := p.world(t, "debug", "pause", "--url", management)
	require.Equal(t, 0, status, "world debug pause:\n%s", out)

	pausedAt, paused, err := client.Status(ctx)
	require.NoError(t, err)
	require.True(t, paused, "world debug pause left the shard running")

	out, status = p.world(t, "debug", "step", "--ticks", "5", "--url", management, "--json")
	require.Equal(t, 0, status, "world debug step:\n%s", out)

	var actions []struct {
		Tick     uint64
		Instance string
		OK       bool
	}
	decodeOnly(t, out, &actions)
	require.Len(t, actions, 1)
	assert.Equal(t, management, actions[0].Instance)
	assert.True(t, actions[0].OK)

	steppedTo, paused, err := client.Status(ctx)
	require.NoError(t, err)
	require.True(t, paused, "world debug step left the shard running")
	require.Equal(t, pausedAt+5, steppedTo)
	assert.Equal(t, steppedTo, actions[0].Tick)

	out, status = p.world(t, "debug", "resume", "--url", management)
	require.Equal(t, 0, status, "world debug resume:\n%s", out)

	// One command of a player, which the journal logs as an input.
	desc, err := client.Describe(ctx)
	require.NoError(t, err)

	attack := fmt.Sprintf(`{"Target": %q, "Damage": 30}`, attacked)

	_, reply, err := client.SendCommand(ctx, desc, "dev-loop", "game.AttackPlayer", []byte(attack),
		shardclient.AsPlayer("dev-loop"))
	require.NoError(t, err)
	require.True(t, reply.OK(), "the attack was not taken: %s %s", reply.CodeName(), reply.Message)
	require.Greater(t, reply.Tick, steppedTo)

	last := waitForTick(ctx, t, client, reply.Tick+200)

	shard.stop(ctx, t)

	return reply.Tick, last
}

// Isolated runs leave the project alone and report readiness even when
// log formatting changes. Explicit journals must never become disposable.
func TestEphemeralDev(t *testing.T) {
	p := scaffoldBasic(t)
	temp := t.TempDir()
	p.env = p.envWith("TMPDIR="+temp, "LOG_FORMAT=pretty")

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	s := p.startDev(ctx, t, []string{"--ephemeral", "--no-debug"})
	require.Equal(t, "mygame", s.ready.Project)
	require.Equal(t, "game", s.ready.Shard)
	require.Equal(t, devLoopTickRate, s.ready.TickRate)
	require.Empty(t, s.ready.Management)
	require.Equal(t, temp, filepath.Dir(s.ready.Journal))
	require.FileExists(t, filepath.Join(s.ready.Journal, "host.json"))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/readyz", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	s.stop(ctx, t)
	require.NoDirExists(t, s.ready.Journal)
	require.NoDirExists(t, filepath.Join(p.dir, "journal"))

	out, code := p.world(t, "dev", "--ephemeral", "--journal", p.dir, "--json")
	require.Equal(t, 2, code)
	require.Empty(t, out)
	require.FileExists(t, filepath.Join(p.dir, "world.toml"))

	// A boot error emits no ready event and also removes the temporary journal.
	p.env = p.envWith("WORLD_LISTEN=not-an-address")
	out, code = p.world(t, "dev", "--ephemeral", "--json")
	require.NotZero(t, code)
	require.Empty(t, out)

	left, err := filepath.Glob(filepath.Join(temp, "world-dev-*"))
	require.NoError(t, err)
	require.Empty(t, left)
}

// shardProcess is a shard of the project, serving: the go command and the binary it runs.
type shardProcess struct {
	// url is the base URL of the shard's services, and management its management listener's.
	url, management string

	cmd     *exec.Cmd
	output  *shardOutput
	stdout  *shardOutput
	ready   servedAt
	exited  chan error
	stopped bool
}

// startShard launches the actual dev command for the game shard on ephemeral listeners. The replay
// assertions below require both its configuration and build to match world replay.
func (p *devProject) startShard(ctx context.Context, t *testing.T, env ...string) *shardProcess {
	t.Helper()

	return p.startDev(ctx, t, []string{"game"}, env...)
}

func (p *devProject) launchDev(t *testing.T, line chan<- string, args []string, env ...string) *shardProcess {
	t.Helper()

	self, err := os.Executable()
	require.NoError(t, err)

	s := &shardProcess{
		cmd:    exec.Command(self, append([]string{"dev"}, args...)...), // #nosec G204 -- this test binary
		stdout: &shardOutput{line: line},
		output: &shardOutput{},
		exited: make(chan error, 1),
	}

	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.cmd.WaitDelay = 10 * time.Second
	s.cmd.Dir = p.dir
	// The management listener's default, 127.0.0.1:5001, is one per machine.
	listen := []string{"WORLD_LISTEN=127.0.0.1:0", "WORLD_MANAGEMENT_LISTEN=127.0.0.1:0"}
	s.cmd.Env = p.envWith(slices.Concat(listen, []string{envRunCLI + "=1", envDelegated + "=1"}, env)...)
	s.cmd.Stdout, s.cmd.Stderr = s.stdout, s.output

	require.NoError(t, s.cmd.Start())

	go func() { s.exited <- s.cmd.Wait() }()

	t.Cleanup(func() {
		if !s.stopped {
			// Let world dev stop its separate go run group and release the journal.
			_ = s.cmd.Process.Signal(os.Interrupt)

			<-s.exited
		}
	})

	return s
}

func (p *devProject) startDev(ctx context.Context, t *testing.T, args []string, env ...string) *shardProcess {
	t.Helper()

	line := make(chan string, 1)
	s := p.launchDev(t, line, append([]string{"--json"}, args...), env...)

	select {
	case out := <-line:
		decodeOnly(t, out, &s.ready)
		require.Equal(t, "ready", s.ready.Event)
		require.NotEmpty(t, s.ready.Address)

		s.url = "http://" + s.ready.Address
		if s.ready.Management != "" {
			s.management = "http://" + s.ready.Management
		}
	case err := <-s.exited:
		s.stopped = true

		require.FailNowf(t, "the shard exited before it served", "%v\n%s", err, s.output.String())
	case <-ctx.Done():
		require.FailNowf(t, "the shard did not say that it serves", "%s", s.output.String())
	}

	return s
}

// stop stops the shard with SIGINT, as Ctrl-C does, and cleanly: it syncs its journal, takes a
// last snapshot and frees the journal directory.
func (s *shardProcess) stop(ctx context.Context, t *testing.T) {
	t.Helper()

	s.interrupt(ctx, t)

	var got servedAt
	decodeOnly(t, s.stdout.String(), &got)
	assert.Equal(t, s.ready, got)
	assert.Contains(t, s.output.String(), "the shard stopped cleanly")
	assert.NotContains(t, s.output.String(), "exit status", "the shard's binary failed")
}

func (s *shardProcess) interrupt(ctx context.Context, t *testing.T) {
	t.Helper()

	require.NoError(t, syscall.Kill(-s.cmd.Process.Pid, syscall.SIGINT))

	select {
	case err := <-s.exited:
		s.stopped = true

		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 130, exit.ExitCode(), s.output.String())
	case <-ctx.Done():
		require.FailNowf(t, "the shard did not stop", "%s", s.output.String())
	}
}

// waitForTick waits until the shard has committed the tick, and returns the tick it is at.
func waitForTick(ctx context.Context, t *testing.T, client *shardclient.Client, tick uint64) uint64 {
	t.Helper()

	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		at, paused, err := client.Status(ctx)
		require.NoError(t, err)

		if at >= tick {
			return at
		}

		require.False(t, paused, "the shard is paused at tick %d and will not reach tick %d", at, tick)

		select {
		case <-ctx.Done():
			require.FailNowf(
				t,
				"shard did not reach tick",
				"the shard is at tick %d and did not reach tick %d: %v",
				at, tick, ctx.Err(),
			)
		case <-ticker.C:
		}
	}
}

// A launcher reads a single ready event independently of any log output.
type servedAt struct {
	Event      string `json:"event"`
	Address    string `json:"address"`
	Management string `json:"management_address"`
	Project    string `json:"project"`
	Shard      string `json:"shard"`
	TickRate   int    `json:"tick_rate"`
	Journal    string `json:"journal"`
}

type shardOutput struct {
	mu   sync.Mutex
	all  bytes.Buffer
	line chan<- string
}

func (o *shardOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.all.Write(p)

	if o.line != nil && bytes.IndexByte(p, '\n') >= 0 {
		o.line <- o.all.String()

		o.line = nil
	}

	return len(p), nil
}

func (o *shardOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.all.String()
}

// -------------------------------------------------------------------------------------------------
// The journal
// -------------------------------------------------------------------------------------------------

// corruptTheLoggedAttack changes the one attack in the journal's log into an attack on another
// player. The frame's checksum is recomputed, so the journal reads the frame as whole: only a
// replay can tell, by the digest of the tick the attack ran in.
func corruptTheLoggedAttack(t *testing.T, dir string) {
	t.Helper()

	// A frame is a 4-byte length, a 4-byte CRC-32C of the payload, and the payload.
	const header = 8

	castagnoli := crc32.MakeTable(crc32.Castagnoli)

	segments, err := filepath.Glob(filepath.Join(dir, "*.seg"))
	require.NoError(t, err)
	require.NotEmpty(t, segments, "the journal has no segment")

	// Every place the log names the attacked player: the file, where the frame starts in it, and
	// where the name starts in the frame's payload.
	type mention struct {
		path        string
		frame, name int
	}

	var mentions []mention

	for _, path := range segments {
		data, err := os.ReadFile(path)
		require.NoError(t, err)

		for at := 0; at+header <= len(data); {
			n := int(binary.LittleEndian.Uint32(data[at:]))
			require.LessOrEqual(t, at+header+n, len(data), "a frame runs past the end of %s", path)

			payload := data[at+header : at+header+n]
			require.Equal(t, binary.LittleEndian.Uint32(data[at+4:]), crc32.Checksum(payload, castagnoli),
				"the test does not read the journal's frames right")

			for from := 0; ; {
				i := bytes.Index(payload[from:], []byte(attacked))
				if i < 0 {
					break
				}

				mentions = append(mentions, mention{path: path, frame: at, name: from + i})
				from += i + len(attacked)
			}

			at += header + n
		}
	}

	// Nothing is written unless the log names the player once: the one input the shard took.
	require.Len(t, mentions, 1, "the journal's log should name %s once, in the one attack", attacked)

	hit := mentions[0]

	data, err := os.ReadFile(hit.path)
	require.NoError(t, err)

	n := int(binary.LittleEndian.Uint32(data[hit.frame:]))
	payload := data[hit.frame+header : hit.frame+header+n]

	copy(payload[hit.name:], corrupted)
	binary.LittleEndian.PutUint32(data[hit.frame+4:], crc32.Checksum(payload, castagnoli))
	require.NoError(t, os.WriteFile(hit.path, data, 0o600))
}

// -------------------------------------------------------------------------------------------------
// Helpers
// -------------------------------------------------------------------------------------------------

// decodeOnly decodes the one JSON document that out must be, with nothing before or after it:
// what a program reading a command's --json output relies on.
func decodeOnly(t *testing.T, out string, into any) {
	t.Helper()

	dec := json.NewDecoder(strings.NewReader(out))
	require.NoError(t, dec.Decode(into), "not a JSON document:\n%s", out)

	var more json.RawMessage

	require.ErrorIs(t, dec.Decode(&more), io.EOF, "output after the JSON document:\n%s", out)
}

func systemNames(systems []schedule.System) []string {
	names := make([]string, 0, len(systems))
	for _, system := range systems {
		names = append(names, system.Name)
	}

	return names
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	return string(data)
}

// filesMentioning returns the Go files under dir that contain the text.
func filesMentioning(t *testing.T, dir, text string) []string {
	t.Helper()

	var found []string

	require.NoError(t, filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}

		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), text) {
			found = append(found, path)
		}

		return err
	}))

	return found
}

func TestCheckReleased(t *testing.T) {
	p := scaffoldBasic(t)
	repo, err := gogit.PlainInit(p.dir, false)
	require.NoError(t, err)
	tree, err := repo.Worktree()
	require.NoError(t, err)

	lock := "server/game/world.lock"
	_, err = tree.Add(lock)
	require.NoError(t, err)
	_, err = tree.Commit("published game", &gogit.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	require.NoError(t, err)

	out, code := p.world(t, "check", "--released", "HEAD", "--released", "HEAD:"+lock, "--json")
	require.Equal(t, 0, code, out)

	var checks []struct {
		Name   string
		OK     bool
		Detail string
	}
	decodeOnly(t, out, &checks)
	require.Len(t, checks, 4)
	require.Equal(t, "build", checks[1].Name)
	require.Equal(t, "gen", checks[0].Name)
	require.True(t, checks[0].OK)
	assert.Equal(t, 2, strings.Count(checks[0].Detail, "descends from HEAD:"+lock))

	out, code = p.world(t, "check", "--released", "unknown-revision", "--json")
	require.Equal(t, 2, code, out)
	decodeOnly(t, out, &checks)
	require.Len(t, checks, 1)
	assert.False(t, checks[0].OK)
	assert.Contains(t, checks[0].Detail, "unknown-revision")
}

func TestCheckRequiresExecutableShards(t *testing.T) {
	p := scaffoldBasic(t)
	main := filepath.Join(p.dir, "server", "main.go")
	src := readFile(t, main)

	for _, tc := range []struct {
		name, from, to, want string
	}{
		{"library", "package main", "package library", "package main"},
		{"missing main", "func main()", "func unfinished()", "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replacement := strings.Replace(src, tc.from, tc.to, 1)
			require.NotEqual(t, src, replacement)
			require.NoError(t, os.WriteFile(main, []byte(replacement), 0o600))
			out, code := p.world(t, "check", "--json")
			require.Equal(t, 1, code, out)

			var checks []struct {
				Name   string
				OK     bool
				Detail string
			}

			decodeOnly(t, out, &checks)
			require.Len(t, checks, 2, out)
			require.True(t, checks[0].OK)
			require.Equal(t, "build", checks[1].Name)
			require.False(t, checks[1].OK)
			assert.Contains(t, checks[1].Detail, tc.want)
		})
	}
}

func TestCheckAndDevFromAnotherDirectory(t *testing.T) {
	p := scaffoldBasic(t)
	caller := devProject{dir: t.TempDir(), env: p.env}

	out, status := caller.world(t, "check", "-C", p.dir, "--json")
	require.Zero(t, status, out)
	require.Contains(t, out, `"name":"vet","ok":true`)

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	s := caller.startDev(ctx, t, []string{"-C", p.dir})
	require.Equal(t, "game", s.ready.Shard)
	require.Equal(t, filepath.Join(p.dir, "journal", "game"), s.ready.Journal)
	s.stop(ctx, t)
	require.NoDirExists(t, filepath.Join(caller.dir, "journal"))

	s = caller.startDev(ctx, t, []string{"--dir", p.dir, "--journal", "alternate"})
	require.Equal(t, filepath.Join(caller.dir, "alternate"), s.ready.Journal)
	s.stop(ctx, t)
	require.NoDirExists(t, filepath.Join(p.dir, "alternate"))
}

// A package-only check would miss both the configured clients and the main
// package. All the default commands should see the same project from here.
func TestNestedProjectLoop(t *testing.T) {
	p := scaffoldBasic(t)
	config := filepath.Join(p.dir, "world.toml")
	settings := readFile(t, config) + "\n[clients]\ntypescript = 'client/generated'\n"
	require.NoError(t, os.WriteFile(config, []byte(settings), 0o600))

	game := devProject{dir: filepath.Join(p.dir, "server", "game"), env: p.env}
	client := devProject{dir: filepath.Join(p.dir, "client", "generated"), env: p.env}

	out, code := game.world(t, "gen", ".", "--json")
	require.Zero(t, code, out)

	binding := filepath.Join(client.dir, "game.gen.ts")
	require.Contains(t, readFile(t, binding), "organization/mygame")
	require.NoError(t, os.WriteFile(binding, []byte("// stale"), 0o600))

	out, code = game.world(t, "check", "--json")
	require.Equal(t, 1, code, out)
	require.Contains(t, out, "game.gen.ts")

	out, code = client.world(t, "gen", "--json")
	require.Zero(t, code, out)
	require.Contains(t, readFile(t, binding), "organization/mygame")

	out, code = game.world(t, "vet", "--json")
	require.Zero(t, code, out)

	var report vet.Report
	decodeOnly(t, out, &report)
	require.Contains(t, report.Packages, "mygame/server")

	out, code = game.world(t, "vet", ".", "--json")
	require.Zero(t, code, out)
	decodeOnly(t, out, &report)
	require.Equal(t, []string{"mygame/server/game"}, report.Packages)

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	s := client.startDev(ctx, t, nil)
	require.Equal(t, filepath.Join(p.dir, "journal", "game"), s.ready.Journal)
	s.stop(ctx, t)

	out, code = game.world(t, "replay", "--local", "--json")
	require.Zero(t, code, out)

	var result replay.Result
	decodeOnly(t, out, &result)
	require.Positive(t, result.Ticks)
	require.Equal(t, result.Ticks, result.Verified)
	require.NoDirExists(t, filepath.Join(client.dir, "journal"))

	_, code = game.world(t, "replay", "--local", "--journal", s.ready.Journal)
	require.Equal(t, 2, code)
}

func TestDevWatch(t *testing.T) {
	p := scaffoldBasic(t)
	dir := t.TempDir()
	p.env = p.envWith("TMPDIR=" + dir)
	settings := filepath.Join(p.dir, "world.toml")
	config := readFile(t, settings) + "\n[clients]\ntypescript = 'client/web'\ncsharp = 'client/unity'\n"
	require.NoError(t, os.WriteFile(settings, []byte(config), 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	s := p.startDev(ctx, t, []string{"--watch"})
	require.FileExists(t, filepath.Join(p.dir, "client/web/game.gen.ts"))
	require.FileExists(t, filepath.Join(p.dir, "client/unity/Game.g.cs"))

	types := filepath.Join(p.dir, "server/game/types.go")
	source := readFile(t, types)
	write := func(file, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	}
	waitFor := func(test func() bool) {
		t.Helper()
		require.Eventuallyf(t, test, time.Minute, 20*time.Millisecond, "watch output: %s", s.output)
	}
	alive := func(event servedAt) {
		t.Helper()

		client := shardclient.New("http://"+event.Address, shardclient.Management{URL: "http://" + event.Management})
		_, _, err := client.Status(ctx)
		require.NoError(t, err)
	}

	// Failed generation or compilation must not evict a working playtest.
	write(types, source+"\nvar _ = doesNotExist\n")
	waitFor(func() bool { return strings.Contains(s.output.String(), "Waiting for edits.") })
	require.Contains(t, s.output.String(), "doesNotExist")
	alive(s.ready)
	require.FileExists(t, filepath.Join(s.ready.Journal, "host.json"))

	write(types, strings.Replace(source, "HP int", "HP int\n\tBonus int", 1))
	waitFor(func() bool { return strings.Count(s.stdout.String(), "\n") >= 2 })

	events := strings.Split(strings.TrimSpace(s.stdout.String()), "\n")
	require.Len(t, events, 2)

	var next servedAt
	decodeOnly(t, events[1], &next)
	require.Equal(t, "ready", next.Event)
	require.NotEqual(t, s.ready.Journal, next.Journal)
	require.NoDirExists(t, s.ready.Journal)
	require.Contains(t, readFile(t, filepath.Join(p.dir, "client/web/game.gen.ts")), "Bonus")
	require.Contains(t, readFile(t, filepath.Join(p.dir, "client/unity/Game.g.cs")), "Bonus")

	// A broken test's package clause can block Go even outside go test.
	// Repairing just that file has to retry the failed build.
	testFile := filepath.Join(p.dir, "server/game/session_test.go")
	write(testFile, "broken package declaration")
	write(types, readFile(t, types)+"\n// saved while editing tests\n")
	waitFor(func() bool { return strings.Count(s.output.String(), "Waiting for edits.") >= 2 })
	alive(next)
	write(testFile, "package game_test\n")
	waitFor(func() bool { return strings.Count(s.stdout.String(), "\n") >= 3 })

	events = strings.Split(strings.TrimSpace(s.stdout.String()), "\n")
	require.Len(t, events, 3)
	decodeOnly(t, events[2], &next)

	// Removing the new field requires an explicit protocol decision.
	write(types, source)
	waitFor(func() bool { return strings.Contains(s.output.String(), "BREAKING") })
	alive(next)
	s.interrupt(ctx, t)
	require.Equal(t, 3, strings.Count(s.stdout.String(), "\n"))
	require.NoDirExists(t, filepath.Join(p.dir, "journal"))
	left, err := filepath.Glob(filepath.Join(dir, "world-dev-*"))
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestDevWatchRejectsPersistentStorageAndUndeclaredPackages(t *testing.T) {
	t.Parallel()
	p := scaffoldBasic(t)

	for _, args := range [][]string{{"--journal", "saved"}, {"./server"}} {
		out, code := p.world(t, append([]string{"dev", "--watch", "--json"}, args...)...)
		require.Equal(t, 2, code)
		require.Empty(t, out)
	}

	p.env = p.envWith("WORLD_JOURNAL_DIR=saved")
	out, code := p.world(t, "dev", "--watch", "--json")
	require.Equal(t, 2, code)
	require.Empty(t, out)
	require.NoDirExists(t, filepath.Join(p.dir, "saved"))
}

// The player and management ports are both selected by the OS. Exercise the
// exact inspection command printed to a person using world dev.
func TestDevPrintsWorkingDebugCommand(t *testing.T) {
	t.Parallel()

	p := scaffoldBasic(t)
	s := p.launchDev(t, nil, []string{"--ephemeral"}, "LOG_LEVEL=error")

	const hint = "Debug  world inspect --url "

	require.Eventuallyf(t, func() bool {
		_, command, ok := strings.Cut(s.output.String(), hint)
		return ok && strings.Contains(command, "\n")
	}, time.Minute, 20*time.Millisecond, "server output: %s", s.output)

	status := s.output.String()
	require.Contains(t, status, "Ready  game  http://127.0.0.1:")
	_, command, _ := strings.Cut(status, hint)
	url, _, _ := strings.Cut(command, "\n")

	out, code := p.world(t, "inspect", "--url", url)
	require.Zero(t, code)
	require.Contains(t, out, "game.Health")
	require.Contains(t, out, "game.CreatePlayerSystem")
	require.NotContains(t, out, "world.lock")
	out, code = p.world(t, "state", "Health", "--url", url)
	require.Zero(t, code)
	require.Contains(t, out, `"HP":`)
	require.NotContains(t, out, `"payload":`)

	ctx, cancel := context.WithTimeout(t.Context(), devLoopCommandTimeout)
	defer cancel()

	s.interrupt(ctx, t)
	require.Empty(t, s.stdout.String())
}
