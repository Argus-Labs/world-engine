package fullstack_test

import (
	"fmt"
	"os/exec"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
)

// record serves a new journal in dir, has clients play the shard until a session has seen the
// tick, and stops the shard cleanly. It returns the players, each with the session it ended on.
func record(t *testing.T, s setup, dir string, clients int, ticks cardinal.TickNum) ([]*player, []played) {
	t.Helper()

	_, catalog := s.build(t)

	srv, start := serve(t, s, dir)
	require.True(t, start.fresh)

	f := &field{catalog: catalog, orders: newOrders(t, catalog), chaos: s.chaos}
	f.url.Store(&start.url)
	f.until.Store(uint64(ticks))

	players := make([]*player, clients)
	results := make([]played, clients)

	var wg sync.WaitGroup

	for i := range players {
		p := newPlayer(t, f, i)
		players[i] = p

		t.Cleanup(p.closeIdle)

		wg.Go(func() { results[i] = p.play(behaviour(i % 3)) })
	}

	wg.Wait()

	if t.Failed() {
		t.FailNow()
	}

	srv.stop()

	for i := range results {
		_ = results[i].final.ended()
	}

	return players, results
}

// measured is how a build's replay of a journal compared with the replay of this process.
type measured struct {
	build string
	// equal is set when the build replayed every tick to the digest this process got.
	equal bool
	// diverged is the first tick whose digest differs, when equal is not set.
	diverged cardinal.TickNum
	ticks    int
	summary  string
}

func (m measured) String() string {
	if m.equal {
		return fmt.Sprintf("%-8s equal: %d ticks, every digest the same", m.build, m.ticks)
	}

	return fmt.Sprintf("%-8s DIVERGES at tick %d (%s)", m.build, m.diverged, m.summary)
}

// measureReplay runs `shard replay --digests` with a build of the binary and compares what it
// prints with the replay of this process, tick by tick.
func measureReplay(t *testing.T, b build, s setup, dir string, want *replayed) measured {
	t.Helper()

	got := runShard(t, b, s.env(dir), "replay", "--journal", dir, "--digests")
	require.NotEqual(t, host.ExitUsage, got.code, "the replay could not run\nstdout: %.2000s\nstderr: %s",
		got.stdout, got.stderr)

	out := parseReplay(t, got.stdout)
	m := measured{build: b.name, ticks: len(out.digests)}

	// The first tick the two replays differ on. Another build than the one that wrote the journal
	// does not check the journal's digests, which are not its own to compare: it runs every tick
	// and counts it unverified, and this comparison is the check. A tick it did not print is a tick
	// it did not reach.
	for tick := want.first; tick <= want.last; tick++ {
		if digest, ok := out.digests[tick]; !ok || digest != want.digests[tick] {
			m.diverged = tick
			m.summary = fmt.Sprintf("this process %016x, the build %016x", want.digests[tick], digest)

			return m
		}
	}

	require.True(t, out.ok, "every digest is the same and the replay failed\nstdout: %.2000s\nstderr: %s",
		got.stdout, got.stderr)
	require.Equal(t, uint64(1), out.from)
	require.Equal(t, uint64(want.last), out.to)

	m.equal = true

	return m
}

// TestReplayMatrix records one journal of a full-stack run and replays it with three builds of
// the shard binary: the one that recorded it, one built for a newer amd64 level, whose compiler
// may fuse a multiplication and an addition into one instruction, and one built for arm64 and run
// under an emulator.
//
// The first must give the digests of the replay in this process. The other two are measured: the
// test logs whether they are equal, or the first tick at which they are not, and does not fail on
// it. A game is not required to be bit-equal across architectures; what the determinism vet
// reports of a package (see the README) says where it would not be.
//
// The arm64 replay needs qemu-aarch64-static or qemu-aarch64 on the path, and is left out without
// one.
func TestReplayMatrix(t *testing.T) {
	const clients = 16

	ticks := cardinal.TickNum(envInt(t, "FULLSTACK_MATRIX_TICKS", 1500))
	s := setup{
		tickRate: envInt(t, "FULLSTACK_TICK_RATE", 100),
		seats:    clients, mobs: 200, runTicks: 600, chaos: true, snapshotRate: 250,
	}

	dir := t.TempDir()

	record(t, s, dir, clients, ticks)

	want := replayJournal(t, s, dir, nil)
	require.GreaterOrEqual(t, want.last, ticks)

	// (a) The binary that recorded it. With the race detector on, it is that build.
	t.Logf("(a) same binary: %s", requireSameReplay(t, native(), s, dir, want))

	// (b) amd64 v3.
	v3 := measureReplay(t, build{name: "amd64v3", env: []string{"GOARCH=amd64", "GOAMD64=v3"}}, s, dir, want)
	t.Logf("(b) %s", v3)

	// (c) arm64, emulated.
	runner := ""

	for _, name := range []string{"qemu-aarch64-static", "qemu-aarch64"} {
		if path, err := exec.LookPath(name); err == nil {
			runner = path

			break
		}
	}

	if runner == "" {
		t.Log("(c) arm64: not run, no qemu-aarch64 on the path")

		return
	}

	arm := measureReplay(t, build{
		name: "arm64", env: []string{"GOARCH=arm64", "CGO_ENABLED=0"}, runner: runner,
	}, s, dir, want)
	t.Logf("(c) %s under %s", arm, runner)
}
