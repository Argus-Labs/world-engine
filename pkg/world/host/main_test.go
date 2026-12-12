package host_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/internal/testgame/combat"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/host"
	"github.com/argus-labs/world-engine/pkg/world/journal"
	"github.com/argus-labs/world-engine/pkg/world/transport"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// update rewrites the golden files instead of comparing against them:
//
//	go test ./pkg/world/host -run TestMainScheduleJSON -update
//

var update = flag.Bool("update", false, "rewrite the golden files")

// mainResult is what one run of Main printed and returned.
type mainResult struct {
	code   int
	stdout string
	stderr string
}

func runMain(opts host.Options, mods []world.ModuleDef, args ...string) mainResult {
	var stdout, stderr bytes.Buffer

	code := host.RunMain(args, &stdout, &stderr, opts, mods...)

	return mainResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// combatOnly is the combat example as it ships: what `schedule` and `version` are shown on.
func combatOnly() ([]world.ModuleDef, host.Options) {
	mods := []world.ModuleDef{combat.Module()}

	return mods, host.Options{Lock: combat.WireLock(), Codecs: combat.WireCodecs()}
}

// TestMainVersion: `version` prints the protocol epoch and the schema hash of the build, one
// key=value a line, and nothing else.
func TestMainVersion(t *testing.T) {
	t.Parallel()

	mods, opts := combatOnly()

	shard, err := world.NewShard(world.ShardOptions{}, mods...)
	require.NoError(t, err)

	catalog, err := wire.BindText(shard.Schema(), opts.Lock, opts.Codecs...)
	require.NoError(t, err)

	hash := catalog.SchemaHash()

	// The simulation version is the SHA-256 of the executable and of the journal's config hash.
	exe, err := os.ReadFile("/proc/self/exe")
	require.NoError(t, err)

	exeHash, config := sha256.Sum256(exe), journal.ConfigHash(shard, opts.ModuleConfig)
	derived := sha256.Sum256(slices.Concat([]byte("world simulation version\x00"), exeHash[:], config[:]))

	got := runMain(opts, mods, "version")
	require.Equal(t, host.ExitOK, got.code, got.stderr)
	assert.Equal(t, fmt.Sprintf("protocol_epoch=%d\nschema_hash=%s\nsim_version=%s\n",
		catalog.Epoch(), hex.EncodeToString(hash[:]), hex.EncodeToString(derived[:])), got.stdout)
	assert.Empty(t, got.stderr)

	// One set in the options is the version.
	pinned := opts
	pinned.SimVersion = sha256.Sum256([]byte("pinned"))

	got = runMain(pinned, mods, "version")
	require.Equal(t, host.ExitOK, got.code, got.stderr)
	assert.Contains(t, got.stdout, "\nsim_version="+hex.EncodeToString(pinned.SimVersion[:])+"\n")

	// A build whose lock is stale has no version to speak of.
	stale := opts
	stale.Lock = lockFor(t, game(1, host.DebugModule()))

	got = runMain(stale, mods, "version")
	assert.Equal(t, host.ExitUsage, got.code)
	assert.Empty(t, got.stdout)
	assert.Contains(t, got.stderr, "does not match its wire lock")
}

// TestMainScheduleJSON: `schedule --json` on the combat example is the golden file.
func TestMainScheduleJSON(t *testing.T) {
	t.Parallel()

	mods, opts := combatOnly()

	got := runMain(opts, mods, "schedule", "--json")
	require.Equal(t, host.ExitOK, got.code, got.stderr)
	assert.Empty(t, got.stderr)

	golden := filepath.Join("testdata", "schedule_combat.golden.json")

	if *update {
		require.NoError(t, os.WriteFile(golden, []byte(got.stdout), 0o600))
	}

	want, err := os.ReadFile(golden)
	require.NoError(t, err, "run the test with -update to write the golden file")
	assert.Equal(t, string(want), got.stdout,
		"the schedule of the combat example changed: if that is meant, run the test with -update")

	// The same schedule, twice: the output is stable.
	assert.Equal(t, got.stdout, runMain(opts, mods, "schedule", "--json").stdout)
}

// TestMainScheduleText: `schedule` prints one line per system, in run order.
func TestMainScheduleText(t *testing.T) {
	t.Parallel()

	mods, opts := combatOnly()

	shard, err := world.NewShard(world.ShardOptions{}, mods...)
	require.NoError(t, err)

	got := runMain(opts, mods, "schedule")
	require.Equal(t, host.ExitOK, got.code, got.stderr)

	lines := strings.Split(strings.TrimSuffix(got.stdout, "\n"), "\n")
	schedule := shard.Schedule()
	require.Len(t, lines, len(shard.InitSchedule())+len(schedule))

	for i, sys := range schedule {
		line := lines[len(shard.InitSchedule())+i]
		assert.True(t, strings.HasPrefix(line, fmt.Sprintf("tick %3d ", i)), line)
		assert.Contains(t, line, " "+sys.Name)
	}
}

// TestMainScheduleNamesDurableCommands: the schedule says which of a system's commands the game
// declared durable, in the JSON and in the text, and says nothing of it for a system that has
// none.
func TestMainScheduleNamesDurableCommands(t *testing.T) {
	t.Parallel()

	mods := game(1, vaultModule(world.Durable()))
	opts := host.Options{Lock: lockFor(t, mods)}

	got := runMain(opts, mods, "schedule", "--json")
	require.Equal(t, host.ExitOK, got.code, got.stderr)

	var schedule struct {
		Systems []map[string]json.RawMessage `json:"systems"`
	}
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &schedule))

	marked := map[string][]string{}

	for _, sys := range schedule.Systems {
		var name string
		require.NoError(t, json.Unmarshal(sys["name"], &name))

		if field, ok := sys["durable"]; ok {
			var durable []string
			require.NoError(t, json.Unmarshal(field, &durable))

			marked[name] = durable
		}
	}

	assert.Equal(t, map[string][]string{"vault.VaultSystem": {"vault.Deposit"}}, marked)

	text := runMain(opts, mods, "schedule")
	require.Equal(t, host.ExitOK, text.code, text.stderr)
	assert.Contains(
		t,
		text.stdout,
		" vault.VaultSystem writes=vault.Vault commands=vault.Deposit durable=vault.Deposit\n",
	)
	assert.Equal(t, 1, strings.Count(text.stdout, "durable="), text.stdout)
}

// TestMainRefusesWhatItDoesNotKnow: a mode or a flag Main does not know is a usage error, and
// prints nothing on stdout.
func TestMainRefusesWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()

	mods, opts := combatOnly()

	for _, args := range [][]string{
		{"serve"},
		{"schedule", "--yaml"},
		{"schedule", "extra"},
		{"version", "extra"},
		{"replay"},
		{"replay", "--journal", filepath.Join(t.TempDir(), "missing")},
	} {
		got := runMain(opts, mods, args...)
		assert.Equal(t, host.ExitUsage, got.code, "%v", args)
		assert.Empty(t, got.stdout, "%v", args)
		assert.NotEmpty(t, got.stderr, "%v", args)
	}

	got := runMain(opts, mods, "help")
	assert.Equal(t, host.ExitOK, got.code)
	assert.Contains(t, got.stdout, "replay --journal")

	// No lock registered: every mode says so.
	got = runMain(host.Options{}, mods, "version")
	assert.Equal(t, host.ExitUsage, got.code)
	assert.Contains(t, got.stderr, "host.Wire")
}

// -------------------------------------------------------------------------------------------------
// replay
// -------------------------------------------------------------------------------------------------

// record runs a host on dir with players that hit their heroes until the shard has run ticks
// ticks, and stops it. It returns the modules and options the journal was written under: the
// test game's, with the transport and extra.
func record(
	t *testing.T, dir string, ticks world.TickNum, extra ...world.ModuleDef,
) ([]world.ModuleDef, host.Options) {
	t.Helper()

	const players = 3

	mods := game(players, append([]world.ModuleDef{transport.Module()}, extra...)...)
	opts := options(t, dir, mods)
	opts.SnapshotEvery = 64
	opts.KeepSnapshots = -1

	r := serve(t, opts, mods)

	links := make([]*stream, players)
	crowd := make([]*player, players)

	for i := range crowd {
		crowd[i] = newPlayer(t, i, r.url, r.host.Catalog())

		l, err := crowd[i].open(nil)
		require.NoError(t, err)

		links[i] = l
	}

	// Until the shard has run the ticks, and the first player's hits are in them: on a busy
	// machine a client's first command can arrive after the ticks have gone by.
	const enough = 20

	for links[0].tick() < ticks || crowd[0].answered() < enough {
		require.True(t, links[0].open(), "the session ended")

		for i, p := range crowd {
			if p.room() {
				p.hit(links[i])
			}
		}

		time.Sleep(time.Millisecond)
	}

	require.NoError(t, r.stop())

	for i, p := range crowd {
		<-links[i].done
		p.closeIdle()
	}

	return mods, opts
}

var (
	replayOK = regexp.MustCompile(
		`^replay ok journal=\S+ from=(\d+) to=(\d+) ticks=(\d+) verified=(\d+) reconstructed=0 unverified=0 ` +
			`digest=([0-9a-f]{16})\n$`,
	)
	replayUnverified = regexp.MustCompile(
		`^replay unverified journal=\S+ from=(\d+) to=(\d+) ticks=(\d+) verified=(\d+) reconstructed=(\d+) ` +
			`unverified=(\d+) digest=([0-9a-f]{16})\n$`,
	)
	replayDiverged = regexp.MustCompile(
		`^replay diverged journal=\S+ from=(\d+) to=(\d+) ticks=(\d+) verified=(\d+) reconstructed=(\d+) ` +
			`unverified=(\d+) first_divergence=(\d+)\n$`)
	openTailLine   = regexp.MustCompile(`^open tail tick=(\d+) reason="(.+)"$`)
	divergenceLine = regexp.MustCompile(`^divergence tick=(\d+) want=([0-9a-f]{16}) got=([0-9a-f]{16}) reason="(.*)"$`)
	digestLine     = regexp.MustCompile(`^tick=(\d+) digest=([0-9a-f]{16})$`)
)

func number(t *testing.T, s string) uint64 {
	t.Helper()

	n, err := strconv.ParseUint(s, 10, 64)
	require.NoError(t, err)

	return n
}

// digests parses the lines `replay --digests` prints before its summary.
func digests(t *testing.T, stdout string) (map[uint64]string, []string) {
	t.Helper()

	out := map[uint64]string{}

	var rest []string

	for line := range strings.SplitSeq(strings.TrimSuffix(stdout, "\n"), "\n") {
		if m := digestLine.FindStringSubmatch(line); m != nil {
			out[number(t, m[1])] = m[2]
		} else {
			rest = append(rest, line)
		}
	}

	return out, rest
}

// TestMainReplay: `replay` runs a journal's ticks again and says they reproduce; with --digests
// it prints each tick's digest; a range can be asked for; and a journal a host is serving is not
// replayed.
func TestMainReplay(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mods, opts := record(t, dir, 200)

	whole := runMain(opts, mods, "replay", "--journal", dir)
	require.Equal(t, host.ExitOK, whole.code, whole.stderr)
	assert.Empty(t, whole.stderr)

	m := replayOK.FindStringSubmatch(whole.stdout)
	require.NotNil(t, m, "stdout: %q", whole.stdout)

	from, to, ticks := number(t, m[1]), number(t, m[2]), number(t, m[3])
	assert.Equal(t, uint64(1), from, "every snapshot is kept, so the whole history replays")
	assert.GreaterOrEqual(t, to, uint64(200))
	assert.Equal(t, to-from+1, ticks)
	assert.Equal(t, ticks, number(t, m[4]), "a journal stopped cleanly is verified to its last tick")

	// The same, as JSON.
	asJSON := runMain(opts, mods, "replay", "--journal", dir, "--json")
	require.Equal(t, host.ExitOK, asJSON.code, asJSON.stderr)
	assert.JSONEq(t, fmt.Sprintf(`{"result":"ok","journal":%q,"from":%d,"to":%d,"ticks":%d,`+
		`"verified":%d,"reconstructed":0,"unverified":0,"digest":%q}`, dir, from, to, ticks, ticks, m[5]),
		asJSON.stdout)

	// Another build's replay runs every tick, checks none, and says so.
	another := opts
	another.SimVersion = sha256.Sum256([]byte("another build"))

	unchecked := runMain(another, mods, "replay", "--journal", dir)
	require.Equal(t, host.ExitUnverified, unchecked.code, unchecked.stderr)

	u := replayUnverified.FindStringSubmatch(unchecked.stdout)
	require.NotNil(t, u, "stdout: %q", unchecked.stdout)
	assert.Equal(t, []string{"0", "0", strconv.FormatUint(ticks, 10)}, u[4:7], "verified, reconstructed, unverified")
	assert.Equal(t, m[5], u[7], "the same digest, unchecked")

	allowed := runMain(another, mods, "replay", "--journal", dir, "--allow-unverified")
	require.Equal(t, host.ExitOK, allowed.code, allowed.stderr)
	assert.Equal(t, unchecked.stdout, allowed.stdout)

	// With the digests: one line per tick, then the same summary.
	listed := runMain(opts, mods, "replay", "--journal", dir, "--digests")
	require.Equal(t, host.ExitOK, listed.code, listed.stderr)

	perTick, rest := digests(t, listed.stdout)
	require.Len(t, perTick, int(ticks))
	require.Equal(t, []string{strings.TrimSuffix(whole.stdout, "\n")}, rest)
	assert.Equal(t, m[5], perTick[to], "the summary's digest is the last tick's")

	both := runMain(opts, mods, "replay", "--journal", dir, "--digests", "--json")
	assert.Equal(t, host.ExitUsage, both.code)

	// A range of its own.
	part := runMain(opts, mods, "replay", "--journal", dir, "--from", "70", "--to", "130", "--digests")
	require.Equal(t, host.ExitOK, part.code, part.stderr)

	partial, rest := digests(t, part.stdout)
	require.Len(t, partial, 61)
	require.Len(t, rest, 1)

	for tick, digest := range partial {
		assert.Equal(t, perTick[tick], digest, "tick %d", tick)
	}

	// A range the journal does not hold is an error, not an answer.
	beyond := runMain(opts, mods, "replay", "--journal", dir, "--to", strconv.FormatUint(to+10, 10))
	assert.Equal(t, host.ExitUsage, beyond.code)
	assert.Empty(t, beyond.stdout)
	assert.Contains(t, beyond.stderr, "ends before")

	// Under another tick rate the journal is not this build's.
	other := opts
	other.TickRate = testTickRate + 1

	mismatch := runMain(other, mods, "replay", "--journal", dir)
	assert.Equal(t, host.ExitUsage, mismatch.code)
	assert.Empty(t, mismatch.stdout)

	// Under another module configuration the journal's records are another build's too: they are
	// replayed without the digest check and counted as unverified, never as verified.
	changed := opts
	changed.ModuleConfig = []byte("another configuration")

	reconfigured := runMain(changed, mods, "replay", "--journal", dir)
	require.Equal(t, host.ExitUnverified, reconfigured.code, reconfigured.stderr)

	r := replayUnverified.FindStringSubmatch(reconfigured.stdout)
	require.NotNil(t, r, "stdout: %q", reconfigured.stdout)
	assert.Equal(t, []string{"0", "0", strconv.FormatUint(ticks, 10)}, r[4:7], "verified, reconstructed, unverified")

	// A journal a host is serving is refused, and left alone.
	live, err := host.New(opts, mods...)
	require.NoError(t, err)

	busy := runMain(opts, mods, "replay", "--journal", dir)
	assert.Equal(t, host.ExitUsage, busy.code)
	assert.Empty(t, busy.stdout)
	assert.Contains(t, busy.stderr, "in use")
	require.NoError(t, live.Close())
}

// TestMainReplayReportsTheFirstDivergingTick: with one input of the log changed, behind a
// checksum that still holds, `replay` reports the first tick whose outcome is not the logged one,
// and fails.
func TestMainReplayReportsTheFirstDivergingTick(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mods, opts := record(t, dir, 200)

	clean := runMain(opts, mods, "replay", "--journal", dir, "--digests")
	require.Equal(t, host.ExitOK, clean.code, clean.stderr)

	want, _ := digests(t, clean.stdout)

	corruptOneInput(t, dir)

	got := runMain(opts, mods, "replay", "--journal", dir, "--digests")
	require.Equal(t, host.ExitFailed, got.code, "stdout: %s\nstderr: %s", got.stdout, got.stderr)
	assert.Empty(t, got.stderr)

	replayed, rest := digests(t, got.stdout)
	require.Len(t, rest, 2, "one line for the divergence and one summary: %q", rest)
	t.Log(rest[0])
	t.Log(rest[1])

	line := divergenceLine.FindStringSubmatch(rest[0])
	require.NotNil(t, line, "divergence line: %q", rest[0])

	summary := replayDiverged.FindStringSubmatch(rest[1] + "\n")
	require.NotNil(t, summary, "summary line: %q", rest[1])

	tick := number(t, line[1])
	assert.Equal(t, tick, number(t, summary[7]))
	assert.Equal(t, tick-1, number(t, summary[3]), "the ticks before the divergence reproduced")
	assert.Equal(t, tick-1, number(t, summary[4]), "and were verified")
	assert.NotEqual(t, line[2], line[3], "the digests differ")
	assert.NotEmpty(t, line[4])

	// It is the first: every tick before it reproduces the clean run, and it does not.
	require.Len(t, replayed, int(tick))
	require.Greater(t, tick, uint64(64), "the changed input is past the first snapshot interval")

	for at := uint64(1); at < tick; at++ {
		require.Equal(t, want[at], replayed[at], "tick %d, before the divergence", at)
	}

	assert.NotEqual(t, want[tick], replayed[tick], "the diverging tick")
	assert.Equal(t, line[2], want[tick], "the digest the log wants is the clean run's")
	assert.Equal(t, line[3], replayed[tick])
}

// TestMainReplayReportsAnOpenTail: a journal whose last tick has no outcome in it, which a shard
// killed in a tick leaves, replays to that tick and cannot check it. The replay says so, in a
// line of its own and in the counts, and does not exit with ExitOK unless told to allow it. Before
// the review's fix it printed "replay ok" for a tick it had not checked.
func TestMainReplayReportsAnOpenTail(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mods, opts := record(t, dir, 100)
	tail := openTheTail(t, dir)

	got := runMain(opts, mods, "replay", "--journal", dir)
	require.Equal(t, host.ExitUnverified, got.code, "stdout: %s\nstderr: %s", got.stdout, got.stderr)
	assert.Empty(t, got.stderr)

	lines := strings.Split(strings.TrimSuffix(got.stdout, "\n"), "\n")
	require.Len(t, lines, 2, "the open tail and the summary: %q", lines)

	open := openTailLine.FindStringSubmatch(lines[0])
	require.NotNil(t, open, "open tail line: %q", lines[0])
	assert.Equal(t, tail, number(t, open[1]))

	summary := replayUnverified.FindStringSubmatch(lines[1] + "\n")
	require.NotNil(t, summary, "summary line: %q", lines[1])
	assert.Equal(t, tail, number(t, summary[2]), "the range ends at the open tail")
	assert.Equal(t, number(t, summary[3])-1, number(t, summary[4]), "every tick but the last verified")
	assert.Equal(t, "1", summary[5], "the last one reconstructed")
	assert.Equal(t, "0", summary[6])

	allowed := runMain(opts, mods, "replay", "--journal", dir, "--allow-unverified")
	require.Equal(t, host.ExitOK, allowed.code, allowed.stderr)
	assert.Equal(t, got.stdout, allowed.stdout)

	var result struct {
		Result        string `json:"result"`
		Reconstructed int    `json:"reconstructed"`
		OpenTail      struct {
			Tick   uint64 `json:"tick"`
			Reason string `json:"reason"`
		} `json:"open_tail"`
	}

	asJSON := runMain(opts, mods, "replay", "--journal", dir, "--json")
	require.Equal(t, host.ExitUnverified, asJSON.code, asJSON.stderr)
	require.NoError(t, json.Unmarshal([]byte(asJSON.stdout), &result), asJSON.stdout)
	assert.Equal(t, "unverified", result.Result)
	assert.Equal(t, 1, result.Reconstructed)
	assert.Equal(t, tail, result.OpenTail.Tick)
	assert.Equal(t, open[2], result.OpenTail.Reason)

	// A range that ends before the tail is verified to its end.
	before := runMain(opts, mods, "replay", "--journal", dir, "--to", strconv.FormatUint(tail-1, 10))
	require.Equal(t, host.ExitOK, before.code, before.stdout)
	require.NotNil(t, replayOK.FindStringSubmatch(before.stdout), before.stdout)
}

// Trap is a system that panics in tick At, and in no tick when At is zero. Builds of a game
// with Trap at different ticks have the same schedule and so the same simulation version: one
// replays the other's journal as its own.
type Trap struct {
	At world.TickNum
}

// Run implements the system.
func (s Trap) Run(t world.Tick) {
	if t.Number == s.At {
		panic("trapped")
	}
}

func trapModule(at world.TickNum) world.ModuleDef {
	return world.Module("trap", world.System(Trap{At: at}))
}

// TestMainReplayOfAnOpenTailThatAborts: a journal whose last tick has no outcome in it, replayed
// by a build in which that tick aborts, reproduces every tick before it, and the abort is not a
// divergence: the journal says nothing the replay contradicts. The open tail line names the abort,
// the range ends at the tick before it, the tick is counted in none of the counts, and the replay
// exits with ExitUnverified: the last tick of the journal was not checked. Before the fix the
// replay reported a divergence and exited with ExitFailed.
func TestMainReplayOfAnOpenTailThatAborts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mods, opts := record(t, dir, 100, trapModule(0))
	tail := openTheTail(t, dir)

	trapped := append(slices.Clone(mods[:len(mods)-1]), trapModule(world.TickNum(tail)))

	// The ticks before the tail, verified, and the digest of the last of them.
	before := runMain(opts, mods, "replay", "--journal", dir, "--to", strconv.FormatUint(tail-1, 10))
	require.Equal(t, host.ExitOK, before.code, before.stdout)

	clean := replayOK.FindStringSubmatch(before.stdout)
	require.NotNil(t, clean, before.stdout)

	got := runMain(opts, trapped, "replay", "--journal", dir)
	require.Equal(t, host.ExitUnverified, got.code, "stdout: %s\nstderr: %s", got.stdout, got.stderr)
	assert.Empty(t, got.stderr)

	lines := strings.Split(strings.TrimSuffix(got.stdout, "\n"), "\n")
	require.Len(t, lines, 2, "the open tail and the summary: %q", lines)

	open := openTailLine.FindStringSubmatch(lines[0])
	require.NotNil(t, open, "open tail line: %q", lines[0])
	assert.Equal(t, tail, number(t, open[1]))
	assert.Contains(t, open[2], "trapped", "the reason names the abort")

	summary := replayUnverified.FindStringSubmatch(lines[1] + "\n")
	require.NotNil(t, summary, "summary line: %q", lines[1])
	assert.Equal(t, tail-1, number(t, summary[2]), "the range ends at the tick before the tail")
	assert.Equal(t, tail-1, number(t, summary[3]), "every tick before the tail reproduced")
	assert.Equal(t, []string{strconv.FormatUint(tail-1, 10), "0", "0"}, summary[4:7],
		"verified, reconstructed, unverified: the tail is in none")
	assert.Equal(t, clean[5], summary[7], "the digest is the last reproduced tick's")

	allowed := runMain(opts, trapped, "replay", "--journal", dir, "--allow-unverified")
	require.Equal(t, host.ExitOK, allowed.code, allowed.stderr)
	assert.Equal(t, got.stdout, allowed.stdout)

	var result struct {
		Result        string `json:"result"`
		To            uint64 `json:"to"`
		Ticks         uint64 `json:"ticks"`
		Reconstructed int    `json:"reconstructed"`
		OpenTail      struct {
			Tick   uint64 `json:"tick"`
			Reason string `json:"reason"`
		} `json:"open_tail"`
		Divergence *struct{} `json:"divergence"`
	}

	asJSON := runMain(opts, trapped, "replay", "--journal", dir, "--json")
	require.Equal(t, host.ExitUnverified, asJSON.code, asJSON.stderr)
	require.NoError(t, json.Unmarshal([]byte(asJSON.stdout), &result), asJSON.stdout)
	assert.Equal(t, "unverified", result.Result)
	assert.Equal(t, tail-1, result.To)
	assert.Equal(t, tail-1, result.Ticks)
	assert.Zero(t, result.Reconstructed)
	assert.Equal(t, tail, result.OpenTail.Tick)
	assert.Equal(t, open[2], result.OpenTail.Reason)
	assert.Nil(t, result.Divergence)

	// A range of the tail alone reproduces no tick, and is no more verified.
	alone := runMain(opts, trapped, "replay", "--journal", dir, "--from", strconv.FormatUint(tail, 10))
	require.Equal(t, host.ExitUnverified, alone.code, "stdout: %s\nstderr: %s", alone.stdout, alone.stderr)
	assert.Equal(t, lines[0]+"\nreplay unverified journal="+dir+" ticks=0\n", alone.stdout)
}

// openTheTail leaves the journal in dir as a shard killed in its last tick would have left it:
// that tick's record is the last thing in the log, with neither its commit record nor the clean
// stop's snapshot marker after it, and the clean stop's snapshot is gone. It returns the tick.
func openTheTail(t *testing.T, dir string) uint64 {
	t.Helper()

	const (
		header     = 8 // A frame is a 4-byte length, a 4-byte CRC-32C of the payload, and the payload.
		kindRecord = 2 // The first byte of a record's payload.
	)

	segments, err := filepath.Glob(filepath.Join(dir, "*.seg"))
	require.NoError(t, err)
	require.NotEmpty(t, segments)

	path := segments[len(segments)-1]

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	end, tick := -1, uint64(0)

	for at := 0; at+header <= len(data); {
		n := int(binary.LittleEndian.Uint32(data[at:]))
		payload := data[at+header : at+header+n]

		if payload[0] == kindRecord {
			end = at + header + n
			tick, _ = binary.Uvarint(payload[1:])
		}

		at += header + n
	}

	require.Positive(t, end, "the last segment holds no record")
	require.Less(t, end, len(data), "the record is not the last frame")
	require.NoError(t, os.WriteFile(path, data[:end], 0o600))
	require.NoError(t, os.Remove(filepath.Join(dir, fmt.Sprintf("%020d.snap", tick))))

	return tick
}

// corruptOneInput changes one command in the journal's log: a hit on Hero0 becomes a hit on
// Hero1, which its sender does not own, so the shard rejects it and the hero keeps a hit point
// the logged run took. The frame's checksum is recomputed, so the journal reads the frame as
// whole: only a replay can tell.
func corruptOneInput(t *testing.T, dir string) {
	t.Helper()

	segments, err := filepath.Glob(filepath.Join(dir, "*.seg"))
	require.NoError(t, err)
	require.NotEmpty(t, segments)

	target, replacement := []byte(heroName(0)), []byte(heroName(1))
	castagnoli := crc32.MakeTable(crc32.Castagnoli)

	const header = 8 // A frame is a 4-byte length, a 4-byte CRC-32C of the payload, and the payload.

	// Every frame that holds a hit on the hero, past the first snapshot interval. A new segment
	// starts after every snapshot, the first one included: the empty storage's snapshot of tick 0
	// leaves the first segment with no record, and the second holds ticks 1 to 64. So the frames
	// past the interval are those of the third segment on.
	type hit struct {
		path string
		// frame is where the frame starts in its file, and name where the hero's name starts in
		// the frame's payload.
		frame, name int
	}

	var hits []hit

	require.Greater(t, len(segments), 2, "the run ended before its second snapshot")

	for _, path := range segments[2:] {
		data, err := os.ReadFile(path)
		require.NoError(t, err)

		for at := 0; at+header <= len(data); {
			n := int(binary.LittleEndian.Uint32(data[at:]))
			require.LessOrEqual(t, at+header+n, len(data), "a frame runs past the end of %s", path)

			payload := data[at+header : at+header+n]
			require.Equal(t, binary.LittleEndian.Uint32(data[at+4:]), crc32.Checksum(payload, castagnoli),
				"the test does not read the journal's frames right")

			if i := bytes.Index(payload, target); i >= 0 {
				hits = append(hits, hit{path: path, frame: at, name: i})
			}

			at += header + n
		}
	}

	require.NotEmpty(t, hits, "no frame of the journal past its second segment holds a hit on %s", heroName(0))

	// One from the middle of them, so that many ticks reproduce before the one that does not. On
	// a busy machine the hits may all be late in the run, so it is not taken by its place in the
	// log.
	chosen := hits[len(hits)/2]

	data, err := os.ReadFile(chosen.path)
	require.NoError(t, err)

	n := int(binary.LittleEndian.Uint32(data[chosen.frame:]))
	payload := data[chosen.frame+header : chosen.frame+header+n]

	copy(payload[chosen.name:], replacement)
	binary.LittleEndian.PutUint32(data[chosen.frame+4:], crc32.Checksum(payload, castagnoli))
	require.NoError(t, os.WriteFile(chosen.path, data, 0o600))
}

// -------------------------------------------------------------------------------------------------
// The registry
// -------------------------------------------------------------------------------------------------

// TestWireAndConfigureReachFromEnv: what a game registers before Main is in the options FromEnv
// returns, on top of what the environment says. Not parallel: it sets the environment and the
// process-wide registry.
func TestWireAndConfigureReachFromEnv(t *testing.T) {
	t.Cleanup(host.ResetRegistry)

	dir := t.TempDir()

	t.Setenv("WORLD_PROJECT", "example")
	t.Setenv("WORLD_SHARD_ID", "eu-1")
	t.Setenv("WORLD_TICK_RATE", "30")
	t.Setenv("WORLD_GENESIS", "2031-02-03T04:05:06Z")
	t.Setenv("WORLD_JOURNAL_DIR", dir)
	t.Setenv("WORLD_SNAPSHOT_RATE", "90")
	t.Setenv("WORLD_JOURNAL_SYNC", "none")
	t.Setenv("WORLD_UNSYNCED_EFFECTS", "true")
	t.Setenv("WORLD_DEBUG", "true")
	t.Setenv("WORLD_MANAGEMENT_LISTEN", "127.0.0.1:0") // No test binds the default.
	t.Setenv("WORLD_MANAGEMENT_TOKEN", "operator-token")
	t.Setenv("WORLD_DEBUG_STATE_LIMIT", "4096")
	t.Setenv("WORLD_COMMAND_RATE", "7.5")
	t.Setenv("WORLD_LAG_LIMIT", "3s")

	mods, wired := combatOnly()

	host.Wire(wired.Lock, wired.Codecs...)
	host.Configure(func(o *host.Options) { o.Listen = "127.0.0.1:0" })
	host.Configure(func(o *host.Options) { o.Project += "!" })

	opts := host.FromEnv()

	assert.Equal(t, "example!", opts.Project)
	assert.Equal(t, "eu-1", opts.ShardID)
	assert.Equal(t, 30, opts.TickRate)
	assert.Equal(t, time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC), opts.Genesis.UTC())
	assert.Equal(t, "127.0.0.1:0", opts.Listen)
	assert.Equal(t, dir, opts.JournalDir)
	assert.Equal(t, uint64(90), opts.SnapshotEvery)
	assert.Equal(t, journal.SyncNone, opts.Sync)
	assert.True(t, opts.UnsyncedEffects)
	assert.True(t, opts.Debug)
	assert.Equal(t, "127.0.0.1:0", opts.ManagementListen)
	assert.Equal(t, "operator-token", opts.ManagementToken)
	assert.Equal(t, 4096, opts.DebugStateLimit)
	assert.Equal(t, transport.AuthModeDev, opts.AuthMode)
	assert.InDelta(t, 7.5, opts.Sessions.CommandRate, 0)
	assert.Equal(t, 3*time.Second, opts.Sessions.LagLimit)
	assert.Equal(t, wired.Lock, opts.Lock)
	assert.Len(t, opts.Codecs, len(wired.Codecs))

	// The options boot a shard as they are.
	h, err := host.New(opts, mods...)
	require.NoError(t, err)
	assert.NotNil(t, h.ManagementAddr())
	require.NoError(t, h.Close())

	// The same registry serves the modes of Main: FromEnv is what Main reads.
	got := runMain(host.FromEnv(), mods, "version")
	assert.Equal(t, host.ExitOK, got.code, got.stderr)

	// What does not parse is reported when the options are used, not when they are read.
	t.Setenv("WORLD_GENESIS", "yesterday")
	t.Setenv("WORLD_JOURNAL_SYNC", "sometimes")

	_, err = host.New(host.FromEnv(), mods...)
	require.ErrorContains(t, err, "WORLD_GENESIS")
	require.ErrorContains(t, err, "WORLD_JOURNAL_SYNC")

	got = runMain(host.FromEnv(), mods, "version")
	assert.Equal(t, host.ExitUsage, got.code)
	assert.Contains(t, got.stderr, "WORLD_GENESIS")

	t.Setenv("WORLD_TICK_RATE", "fast")

	_, err = host.New(host.FromEnv(), mods...)
	require.ErrorContains(t, err, "WORLD_TICK_RATE")
}

// TestArgusModeNeedsItsURLAndGameID: a shard told to authenticate with Argus does not start
// without the provider's URL and the game the tokens must be for, as the first Cardinal's
// TestNewWorld_ArgusAuthGameID has it. Not parallel: it sets the environment and the registry.
func TestArgusModeNeedsItsURLAndGameID(t *testing.T) {
	t.Cleanup(host.ResetRegistry)

	mods, wired := combatOnly()

	host.Wire(wired.Lock, wired.Codecs...)
	host.Configure(func(o *host.Options) { o.Listen = "127.0.0.1:0" })

	t.Setenv("WORLD_JOURNAL_DIR", t.TempDir())
	t.Setenv("WORLD_AUTH_MODE", "ARGUS")

	_, err := host.New(host.FromEnv(), mods...)
	require.ErrorContains(t, err, "argus auth URL cannot be empty")

	t.Setenv("WORLD_ARGUS_AUTH_URL", "https://auth.example")

	_, err = host.New(host.FromEnv(), mods...)
	require.ErrorContains(t, err, "argus auth game ID")

	t.Setenv("WORLD_AUTH_MODE", "NONE")

	_, err = host.New(host.FromEnv(), mods...)
	require.ErrorContains(t, err, "WORLD_AUTH_MODE")
}

// clearHostEnv unsets, for the rest of the test, every variable the host reads under either name,
// so that what the test's process inherits does not decide what it finds.
func clearHostEnv(t *testing.T) {
	t.Helper()

	for _, key := range host.EnvKeys() {
		for _, name := range []string{key, "CARDINAL_" + strings.TrimPrefix(key, "WORLD_")} {
			t.Setenv(name, "")
			require.NoError(t, os.Unsetenv(name))
		}
	}
}

// requireRefused fails unless New refuses the options with an error containing want. A host that
// New returns all the same is closed, so that its journal lock and its listeners do not outlive
// the case.
func requireRefused(t *testing.T, opts host.Options, mods []world.ModuleDef, want string) {
	t.Helper()

	h, err := host.New(opts, mods...)
	if h != nil {
		require.NoError(t, h.Close())
	}

	require.ErrorContains(t, err, want)
}

// envLookup looks variables up in env, as [os.LookupEnv] does in the process's environment.
func envLookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := env[name]

		return v, ok
	}
}

// TestRenamedEnv: each CARDINAL_* variable the host reads as WORLD_* is refused when it is set and
// its new name is not, or is set to another value; both names with one value pass. Every variable
// the host reads is checked, under a lookup of the test's own.
func TestRenamedEnv(t *testing.T) {
	t.Parallel()

	keys := host.EnvKeys()
	require.Len(t, keys, 27, "the variables of the package documentation's Environment section")

	for _, key := range keys {
		require.True(t, strings.HasPrefix(key, "WORLD_"), key)

		old := "CARDINAL_" + strings.TrimPrefix(key, "WORLD_")

		require.NoError(t, host.RenamedEnv(envLookup(nil)), key)
		require.NoError(t, host.RenamedEnv(envLookup(map[string]string{key: "1"})), key)
		require.NoError(t, host.RenamedEnv(envLookup(map[string]string{key: "1", old: "1"})), key)
		require.ErrorContains(t, host.RenamedEnv(envLookup(map[string]string{old: "1"})),
			old+" is set and "+key+" is not", key)
		require.ErrorContains(t, host.RenamedEnv(envLookup(map[string]string{old: "1", key: "2"})),
			old+" and "+key+" are set to different values", key)
		require.ErrorContains(t, host.RenamedEnv(envLookup(map[string]string{old: "1", key: ""})),
			old+" and "+key+" are set to different values", key)
	}

	// Read only by the first Cardinal: there is no WORLD_ name to miss.
	require.NoError(t, host.RenamedEnv(envLookup(map[string]string{
		"CARDINAL_MODE": "LEADER", "CARDINAL_SNAPSHOT_STORAGE_TYPE": "NATS",
	})))
}

// TestHostRefusesTheOldEnvNames: a CARDINAL_* variable set without the WORLD_* variable the host
// reads in its place stops the host, named under both names, so a deployment not yet renamed does
// not start on defaults. Both names set to one value, as world start sets them, pass, and so do
// the variables only the first Cardinal reads. Not parallel: it sets the environment and the
// registry.
func TestHostRefusesTheOldEnvNames(t *testing.T) {
	t.Cleanup(host.ResetRegistry)
	clearHostEnv(t)

	mods, wired := combatOnly()

	host.Wire(wired.Lock, wired.Codecs...)
	host.Configure(func(o *host.Options) {
		o.Listen = "127.0.0.1:0"
		o.ManagementListen = "127.0.0.1:0" // No test binds the default.
	})

	t.Setenv("WORLD_JOURNAL_DIR", t.TempDir())

	for _, key := range host.EnvKeys() {
		name := strings.TrimPrefix(key, "WORLD_")
		if name == "JOURNAL_DIR" {
			continue // set for every case: covered by TestRenamedEnv
		}

		t.Run(name, func(t *testing.T) {
			t.Setenv("CARDINAL_"+name, "1")

			requireRefused(t, host.FromEnv(), mods, "CARDINAL_"+name+" is set and WORLD_"+name+" is not")

			got := runMain(host.FromEnv(), mods, "version")
			assert.Equal(t, host.ExitUsage, got.code)
			assert.Contains(t, got.stderr, "CARDINAL_"+name)
		})
	}

	t.Run("every one is named, beside what does not parse", func(t *testing.T) {
		t.Setenv("CARDINAL_PROJECT", "example")
		t.Setenv("CARDINAL_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_TICK_RATE", "fast")

		_, err := host.New(host.FromEnv(), mods...)
		require.ErrorContains(t, err, "CARDINAL_PROJECT is set and WORLD_PROJECT is not")
		require.ErrorContains(t, err, "CARDINAL_AUTH_MODE is set and WORLD_AUTH_MODE is not")
		require.ErrorContains(t, err, "WORLD_TICK_RATE")
	})

	t.Run("both names", func(t *testing.T) {
		for name, value := range map[string]string{
			"SHARD_ID":           "eu-1",
			"PROJECT":            "example",
			"TICK_RATE":          "30",
			"AUTH_MODE":          "DEV",
			"ARGUS_AUTH_URL":     "https://auth.example",
			"ARGUS_AUTH_GAME_ID": "example",
			"DEBUG":              "true",
		} {
			t.Setenv("CARDINAL_"+name, value)
			t.Setenv("WORLD_"+name, value)
		}

		// Read only by the first Cardinal: there is no WORLD_ name to miss.
		t.Setenv("CARDINAL_MODE", "PRODUCTION")
		t.Setenv("CARDINAL_SNAPSHOT_STORAGE_TYPE", "NATS")

		h, err := host.New(host.FromEnv(), mods...)
		require.NoError(t, err)
		require.NoError(t, h.Close())
	})
}

// TestHostAuthModeIsNeverAGuess: an auth mode left blank is refused rather than read as DEV, an
// old and a new name that disagree are refused, and DEV chosen only by default serves on a
// loopback address alone. Not parallel: it sets the environment and the registry.
func TestHostAuthModeIsNeverAGuess(t *testing.T) {
	t.Cleanup(host.ResetRegistry)
	clearHostEnv(t)

	mods, wired := combatOnly()

	host.Wire(wired.Lock, wired.Codecs...)

	listen := "127.0.0.1:0"

	host.Configure(func(o *host.Options) {
		o.Listen = listen
		o.ManagementListen = "127.0.0.1:0" // No test binds the default.
	})

	t.Setenv("WORLD_JOURNAL_DIR", t.TempDir())

	t.Run("absent, on loopback: DEV", func(t *testing.T) {
		h, err := host.New(host.FromEnv(), mods...)
		require.NoError(t, err)
		require.NoError(t, h.Close())
	})

	t.Run("blank", func(t *testing.T) {
		t.Setenv("WORLD_AUTH_MODE", "")

		requireRefused(t, host.FromEnv(), mods, "WORLD_AUTH_MODE is set and empty")
	})

	t.Run("blank beside the old name", func(t *testing.T) {
		t.Setenv("CARDINAL_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_AUTH_MODE", "")

		requireRefused(t, host.FromEnv(), mods, "CARDINAL_AUTH_MODE and WORLD_AUTH_MODE are set to different values")
	})

	t.Run("the pair disagrees", func(t *testing.T) {
		t.Setenv("CARDINAL_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_AUTH_MODE", "DEV")

		requireRefused(t, host.FromEnv(), mods, "CARDINAL_AUTH_MODE and WORLD_AUTH_MODE are set to different values")
	})

	t.Run("the new name alone", func(t *testing.T) {
		t.Setenv("WORLD_AUTH_MODE", "ARGUS")
		t.Setenv("WORLD_ARGUS_AUTH_URL", "https://auth.example")
		t.Setenv("WORLD_ARGUS_AUTH_GAME_ID", "example")

		opts := host.FromEnv()
		assert.Equal(t, transport.AuthModeArgus, opts.AuthMode)
	})

	// Off the loopback interface the options are checked without binding anything.
	listen = "0.0.0.0:0"

	t.Run("absent, on every interface", func(t *testing.T) {
		_, err := host.Normalized(host.FromEnv())
		require.ErrorContains(t, err, "set WORLD_AUTH_MODE=DEV to serve on it that way")

		requireRefused(t, host.FromEnv(), mods, "set WORLD_AUTH_MODE=DEV to serve on it that way")
	})

	t.Run("absent, on the default address", func(t *testing.T) {
		opts := host.FromEnv()
		opts.Listen = ""

		_, err := host.Normalized(opts)
		require.ErrorContains(t, err, host.DefaultListen+" is not a loopback address")
	})

	t.Run("DEV said, on every interface", func(t *testing.T) {
		t.Setenv("WORLD_AUTH_MODE", "DEV")

		got, err := host.Normalized(host.FromEnv())
		require.NoError(t, err)
		assert.Equal(t, transport.AuthModeDev, got.AuthMode)
	})
}
