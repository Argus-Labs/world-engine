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
	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/shardtest"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/worldscaffold"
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
	out, status := p.world(t, "gen", "--check", "./shards/game/...")
	require.Equal(t, 0, status, "world gen --check on the fresh project:\n%s", out)
	assert.Contains(t, out, "3 generated files are up to date")

	types := filepath.Join(p.dir, "shards", "game", "game", "types.go")
	original := readFile(t, types)

	edited := strings.Replace(original, "type Health struct {\n", "type Health struct {\n\tShield int\n", 1)
	require.NotEqual(t, original, edited, "the template's Health component was not found")
	require.NoError(t, os.WriteFile(types, []byte(edited), 0o600))

	out, status = p.world(t, "gen", "--check", "./shards/game/...")
	require.Equal(t, 1, status, "world gen --check after a component gained a field:\n%s", out)
	assert.Contains(t, out, "out of date")

	require.NoError(t, os.WriteFile(types, []byte(original), 0o600))

	// --- world vet: the template is clean, with findings set to fail the run.
	var vetted vet.Report

	out, status = p.world(t, "vet", "--enforce", "--json")
	require.Equal(t, 0, status, "world vet --enforce:\n%s", out)
	decodeOnly(t, out, &vetted)
	assert.Contains(t, vetted.Packages, "mygame/shards/game/game")
	assert.NotEmpty(t, vetted.Targets, "the assembly scan did not run")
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
	p := scaffold(t, "demo", "arena")

	assert.Contains(t, readFile(t, filepath.Join(p.dir, "shards", "game", "game", "wire.gen.go")), `"arena/pkg/bridge"`)

	// --- world gen --check: each shard's lock and codecs are current.
	for _, shard := range []string{"game", "chat"} {
		out, status := p.world(t, "gen", "--check", "./shards/"+shard+"/...")
		require.Equal(t, 0, status, "world gen --check on the %s shard of the fresh project:\n%s", shard, out)
		assert.Contains(t, out, "3 generated files are up to date")
	}

	// --- world vet: both shards, and the packages they share.
	var vetted vet.Report

	out, status := p.world(t, "vet", "--enforce", "--json")
	require.Equal(t, 0, status, "world vet --enforce:\n%s", out)
	decodeOnly(t, out, &vetted)
	assert.Contains(t, vetted.Packages, "arena/shards/game/game")
	assert.Contains(t, vetted.Packages, "arena/shards/chat/chat")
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

	shard := p.startShard(ctx, t, "game",
		"NATS_URL=nats://127.0.0.1:1", "CARDINAL_JOURNAL_DIR="+journal, "CARDINAL_DEBUG=true")
	last := waitForTick(ctx, t, shardv2.New(shard.url, shardv2.Management{URL: shard.management}), 100)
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

	out, status = p.world(t, "replay", "./shards/game", "--journal", journal, "--json")
	require.Equal(t, 3, status, "world replay ./shards/game of a journal world.toml's project wrote:\n%s", out)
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

	p := scaffold(t, "basic", "mygame")

	for _, generated := range []string{"cardinal.lock", "wire.gen.go", "game.proto"} {
		assert.FileExists(t, filepath.Join(p.dir, "shards", "game", "game", generated))
	}

	return p
}

// scaffold scaffolds a template, named as `world setup --template` names it, into a project
// directory of the given name, the way `world create` does: it clones the template out of a
// repository at a release tag and instantiates it. The repository is a local one that holds
// this checkout's copy of the template where World Engine's holds it, so nothing is fetched.
// The project's go.mod then replaces World Engine with this checkout.
func scaffold(t *testing.T, template, project string) *devProject {
	t.Helper()

	engine, err := filepath.Abs(shardtest.RepoRoot(t))
	require.NoError(t, err)

	tmpl, err := worldscaffold.GetTemplateByName(template)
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
	require.NoError(t, worldscaffold.InstantiateTemplate(t.Context(), source, devLoopRelease, dir, tmpl.Subdir))

	// What instantiation promises: a module named after the directory that requires World Engine
	// at the release and pins its CLI, the template's imports rewritten to it, and the project's
	// name in world.toml.
	goMod := readFile(t, filepath.Join(dir, "go.mod"))
	assert.Contains(t, goMod, "module "+project+"\n")
	assert.Contains(t, goMod, "require github.com/argus-labs/world-engine "+devLoopRelease+"\n")
	assert.Contains(t, goMod, "tool github.com/argus-labs/world-engine/cli/cmd/world\n")
	assert.Contains(t, readFile(t, filepath.Join(dir, "shards", "game", "main.go")), `"`+project+`/shards/game/game"`)
	assert.Contains(t, readFile(t, filepath.Join(dir, "world.toml")), `project = "`+project+`"`)
	assert.Empty(t, filesMentioning(t, dir, "pkg/template/"), "imports of the template were left behind")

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
		"CARDINAL_", "OTEL_", "SENTRY_", "POSTHOG_", "LOG_", "GOFLAGS=", "GOPROXY=", "GOSUMDB=", "GOWORK=",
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
		"CARDINAL_TICK_RATE="+strconv.Itoa(devLoopTickRate),
		"CARDINAL_SNAPSHOT_RATE=100",
		"CARDINAL_SNAPSHOT_KEEP=-1",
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
	shard := p.startShard(ctx, t, "game", "CARDINAL_JOURNAL_DIR="+dir, "CARDINAL_DEBUG=true")
	url, management := shard.url, shard.management

	require.NotEqual(t, url, management, "the shard serves its debug service where players reach it")

	client := shardv2.New(url, shardv2.Management{URL: management})

	// The first snapshot is behind the command, so the replay crosses one before it reaches it.
	waitForTick(ctx, t, client, 120)

	// The debugger, through the CLI: paused, the shard runs exactly the ticks it is stepped.
	out, status := p.world(t, "debug", "pause", "--url", management)
	require.Equal(t, 0, status, "world debug pause:\n%s", out)

	pausedAt, paused, err := client.Status(ctx)
	require.NoError(t, err)
	require.True(t, paused, "world debug pause left the shard running")

	out, status = p.world(t, "debug", "step", "--ticks", "5", "--url", management)
	require.Equal(t, 0, status, "world debug step:\n%s", out)

	steppedTo, paused, err := client.Status(ctx)
	require.NoError(t, err)
	require.True(t, paused, "world debug step left the shard running")
	require.Equal(t, pausedAt+5, steppedTo)

	out, status = p.world(t, "debug", "resume", "--url", management)
	require.Equal(t, 0, status, "world debug resume:\n%s", out)

	// One command of a player, which the journal logs as an input.
	desc, err := client.Describe(ctx)
	require.NoError(t, err)

	attack := fmt.Sprintf(`{"Target": %q, "Damage": 30}`, attacked)

	_, reply, err := client.SendCommand(ctx, desc, "dev-loop", "game.AttackPlayer", []byte(attack),
		shardv2.AsPlayer("dev-loop"))
	require.NoError(t, err)
	require.True(t, reply.OK(), "the attack was not taken: %s %s", reply.CodeName(), reply.Message)
	require.Greater(t, reply.Tick, steppedTo)

	last := waitForTick(ctx, t, client, reply.Tick+200)

	shard.stop(ctx, t)

	return reply.Tick, last
}

// shardProcess is a shard of the project, serving: the go command and the binary it runs.
type shardProcess struct {
	// url is the base URL of the shard's services, and management its management listener's.
	url, management string

	cmd     *exec.Cmd
	output  *shardOutput
	exited  chan error
	stopped bool
}

// startShard runs a shard of the project, named as `world replay` takes it, and built the way
// `world replay` builds it: with `go run`, and for a shard ID of world.toml under the project,
// shard ID and tick rate `world start` serves it with. A replay of its journal then runs the
// binary that wrote it, under its configuration, and verifies every tick: the journal records
// which binary and configuration wrote each tick (`go build` links another binary).
//
// The shard listens on 127.0.0.1:0 and its management listener on a port of its own, with more
// variables in its environment, and startShard returns when the shard says that it serves. The
// test's end kills a shard that was not stopped.
func (p *devProject) startShard(ctx context.Context, t *testing.T, shard string, env ...string) *shardProcess {
	t.Helper()

	target, err := shardbin.Resolve(p.dir, shard)
	require.NoError(t, err)

	// The go command and the binary it runs are a process group of their own, which a signal to
	// the group reaches whole: the go command leaves SIGINT to the binary, and exits once the
	// binary has stopped.
	s := &shardProcess{
		cmd:    exec.Command("go", "run", target.Package), // #nosec G204 -- a package of the project
		output: &shardOutput{serving: make(chan servedAt, 1)},
		exited: make(chan error, 1),
	}

	s.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.cmd.WaitDelay = 10 * time.Second
	s.cmd.Dir = p.dir
	// The management listener's default, 127.0.0.1:5001, is one per machine.
	listen := []string{"CARDINAL_LISTEN=127.0.0.1:0", "CARDINAL_MANAGEMENT_LISTEN=127.0.0.1:0"}
	s.cmd.Env = p.envWith(slices.Concat(listen, target.Env, env)...)
	s.cmd.Stdout, s.cmd.Stderr = s.output, s.output

	require.NoError(t, s.cmd.Start())

	go func() { s.exited <- s.cmd.Wait() }()

	t.Cleanup(func() {
		if !s.stopped {
			// The group: the binary would outlive the go command, and keep the journal locked.
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)

			<-s.exited
		}
	})

	select {
	case at := <-s.output.serving:
		s.url, s.management = "http://"+at.address, "http://"+at.management
	case err := <-s.exited:
		s.stopped = true

		require.FailNowf(t, "the shard exited before it served", "%v\n%s", err, s.output.String())
	case <-ctx.Done():
		require.FailNowf(t, "the shard did not say that it serves", "%s", s.output.String())
	}

	return s
}

// stop stops the shard with SIGINT, as Ctrl-C does, and cleanly: it syncs its journal, takes a
// last snapshot and frees the journal directory. The go command waits for it, and exits with
// status 1 after an interrupt whatever the binary's own: that is the "exit status" line the go
// command prints for a binary that failed, which a clean stop leaves out.
func (s *shardProcess) stop(ctx context.Context, t *testing.T) {
	t.Helper()

	require.NoError(t, syscall.Kill(-s.cmd.Process.Pid, syscall.SIGINT))

	select {
	case err := <-s.exited:
		s.stopped = true

		var exit *exec.ExitError
		require.True(t, err == nil || errors.As(err, &exit), "the go command did not run: %v", err)
	case <-ctx.Done():
		require.FailNowf(t, "the shard did not stop", "%s", s.output.String())
	}

	assert.Contains(t, s.output.String(), "the shard stopped cleanly")
	assert.NotContains(t, s.output.String(), "exit status", "the shard's binary failed")
}

// waitForTick waits until the shard has committed the tick, and returns the tick it is at.
func waitForTick(ctx context.Context, t *testing.T, client *shardv2.Client, tick uint64) uint64 {
	t.Helper()

	for {
		at, paused, err := client.Status(ctx)
		require.NoError(t, err)

		if at >= tick {
			return at
		}

		require.False(t, paused, "the shard is paused at tick %d and will not reach tick %d", at, tick)

		// Polled, not slept through: the loop ends on the shard's own tick, or with ctx.
		time.Sleep(5 * time.Millisecond)
	}
}

// shardOutput is what a shard process writes, read as it comes for the addresses it serves on.
type shardOutput struct {
	mu sync.Mutex
	// all is everything written, for a failure's report, and line the line being written.
	all, line bytes.Buffer
	// serving receives the addresses from the host's "the shard is serving" log line, once.
	serving chan servedAt
	found   bool
}

// servedAt is where a shard serves: the address players reach, and its management listener.
type servedAt struct {
	address, management string
}

func (o *shardOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.all.Write(p)

	for _, b := range p {
		if b != '\n' {
			o.line.WriteByte(b)

			continue
		}

		// The host logs JSON lines.
		var entry struct {
			Message    string `json:"message"`
			Address    string `json:"address"`
			Management string `json:"management_address"`
		}

		if !o.found && json.Unmarshal(o.line.Bytes(), &entry) == nil && entry.Message == "the shard is serving" {
			o.found = true
			o.serving <- servedAt{address: entry.Address, management: entry.Management}
		}

		o.line.Reset()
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
