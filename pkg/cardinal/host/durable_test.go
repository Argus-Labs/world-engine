package host_test

import (
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// The tests of this file are about what a game gets for declaring a command durable: its sender
// is never answered from a tick that a restart takes back. Everything else a session is sent, the
// state of that tick and the replies to the other commands of it, goes out before the journal has
// the tick, and a restart can take it back.

// -------------------------------------------------------------------------------------------------
// A module with a durable command
// -------------------------------------------------------------------------------------------------

// Deposit is the command these tests declare durable. A negative slip is rejected.
type Deposit struct {
	// Slip names the deposit: the vault counts how often each slip was paid in.
	Slip int64
}

// Vault counts the deposits that ran, by slip: a deposit that ran twice shows here. Every client
// sees it.
type Vault struct {
	Runs cardinal.Map[int64, uint32]
}

// VaultSystem pays the deposits in.
type VaultSystem struct {
	Deposits cardinal.Cmds[Deposit]
	Vault    cardinal.WriteSingleton[Vault]

	// Refusal, when set, is what a negative slip is rejected with instead of "no such slip": a
	// build that answers otherwise and computes the same state.
	Refusal string
}

// Run implements the system.
func (s VaultSystem) Run(cardinal.Tick) {
	s.Deposits.Each(func(cmd cardinal.Cmd[Deposit]) error {
		if cmd.Body.Slip < 0 {
			if s.Refusal != "" {
				return cardinal.Reject(s.Refusal)
			}

			return cardinal.Reject("no such slip")
		}

		vault := s.Vault.Mut()
		runs, _ := vault.Runs.Get(cmd.Body.Slip)
		vault.Runs.Set(cmd.Body.Slip, runs+1)

		return nil
	})
}

// vaultModule is the module of the Deposit command, declared with the options a test gives:
// cardinal.Durable(), or nothing.
func vaultModule(opts ...cardinal.Option) cardinal.ModuleDef {
	return vaultModuleWith(VaultSystem{}, opts...)
}

// vaultModuleWith is vaultModule with a system configured as the test says.
func vaultModuleWith(sys VaultSystem, opts ...cardinal.Option) cardinal.ModuleDef {
	return cardinal.Module("vault",
		cardinal.Singleton[Vault](cardinal.Public),
		cardinal.Command[Deposit](opts...),
		cardinal.System(sys),
	)
}

// deposited returns how often the deposits with the slips ran, as the host's shard holds it.
func deposited(t *testing.T, r *running, slips ...int64) []uint32 {
	t.Helper()

	debug, closeDebug := debugClient(r)
	defer closeDebug()

	codec, err := wire.CodecFor[Vault](r.host.Catalog())
	require.NoError(t, err)

	var vault Vault

	for _, singleton := range state(t, debug, &cardinalv2.GetStateRequest{}).GetSingletons() {
		if singleton.GetName() == "vault.Vault" {
			require.NoError(t, codec.Decode(singleton.GetPayload(), &vault))
		}
	}

	out := make([]uint32, 0, len(slips))

	for _, slip := range slips {
		runs, _ := vault.Runs.Get(slip)
		out = append(out, runs)
	}

	return out
}

// deposit sends the durable command under a number.
func (c *caller) deposit(seq uint64, slip int64) {
	c.t.Helper()

	codec, err := wire.CodecFor[Deposit](c.catalog)
	require.NoError(c.t, err)
	require.NoError(c.t, c.sess.Send(seq, c.depositID, codec.Append(nil, &Deposit{Slip: slip})))
}

// answered reports whether the open session has had a reply to a command.
func (c *caller) answered(seq uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.replies[seq]) > 0
}

// now returns the tick the client's state is of.
func (c *caller) now() cardinal.TickNum {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.tick
}

// vault returns how often a deposit ran, as the client's state says.
func (c *caller) vault(slip int64) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()

	vault, _ := replica.GetSingleton[Vault](c.mirror)
	runs, _ := vault.Runs.Get(slip)

	return runs
}

// -------------------------------------------------------------------------------------------------
// A journal whose disk a test can stop
// -------------------------------------------------------------------------------------------------

// gate is a journal storage whose writes, or whose syncs, wait while a test holds them: a disk
// that has stopped answering, at the call the test picks.
type gate struct {
	journal.Storage

	appends, syncs stop
}

// stop is one kind of call of a gate: while the test holds it, the call waits.
type stop struct {
	mu sync.Mutex

	// waiting counts the calls at the stop.
	waiting atomic.Int32
}

func (g *gate) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	g.appends.pass()

	return g.Storage.AppendSegment(ctx, id, data)
}

func (g *gate) SyncSegment(ctx context.Context, id uint64) error {
	g.syncs.pass()

	return g.Storage.SyncSegment(ctx, id)
}

// pass returns once the test does not hold the stop.
func (s *stop) pass() {
	s.waiting.Add(1)
	defer s.waiting.Add(-1)

	s.mu.Lock()
	s.mu.Unlock() //nolint:staticcheck // an empty critical section: wait while the test holds the gate
}

// reached waits until the journal's writer is at the stop the test holds. The writer appends a
// tick's record and then syncs it, so at the syncs the record is written.
func (s *stop) reached(t *testing.T) {
	t.Helper()

	require.Eventually(t, func() bool { return s.waiting.Load() > 0 },
		30*time.Second, time.Millisecond, "the journal's writer is not at the stop")
}

// shut stops the journal's writer at its next call of one kind, and returns what lets it go on.
// The test's end lets it go on too: a host cannot stop while its journal waits.
func (g *gate) shut(t *testing.T, calls *stop) func() {
	t.Helper()

	var once sync.Once

	calls.mu.Lock()

	open := func() { once.Do(calls.mu.Unlock) }
	t.Cleanup(open)

	return open
}

// startGated is startStepped for a host whose journal has a gate on its storage.
func startGated(t *testing.T, mods []cardinal.ModuleDef) (*stepped, *gate) {
	t.Helper()

	g := &gate{}
	dir := t.TempDir()

	opts := crashOptions(t, dir, mods)
	opts.WrapStorage = func(inner journal.Storage) journal.Storage {
		g.Storage = inner

		return g
	}

	s := steppedWith(t, dir, mods, opts)

	require.Zero(t, s.now(), "the host ticked before the test stepped it")

	return s, g
}

// taken waits until the host's session service has taken commands for a tick: the next step runs
// them.
func (s *stepped) taken(commands uint64) {
	s.t.Helper()

	require.Eventually(s.t, func() bool { return s.host.SessionStats().Admitted == commands },
		30*time.Second, time.Millisecond, "the shard has not taken %d commands", commands)
}

// -------------------------------------------------------------------------------------------------
// The tests
// -------------------------------------------------------------------------------------------------

// TestKillBetweenTheFrameAndTheSync: a process is killed after a tick's frames went out and
// before the journal had the tick. The client holds the state of that tick and the reply to its
// command that is not durable. It holds no reply to its durable command. After the restart it
// sends the durable command again, and the command has run once in the ticks the shard keeps.
//
// The journal's writer stands at one of the two calls a tick's record takes. Before the write,
// the directory the next process finds has no record of the tick: the shard comes back a tick
// lower than its client's state, the durable command runs then, and the other command, which was
// acknowledged, is in no tick. After the write and before the sync, a kill of the process alone
// leaves the record where it is: the tick is there after all, and the durable command is answered
// from the shard's memory without running again. In neither is the client told anything of the
// durable command by the process that died.
func TestKillBetweenTheFrameAndTheSync(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// stops picks the call the journal's writer stops at.
		stops func(*gate) *stop
		// written says that the directory the process leaves has the tick's record.
		written bool
	}{
		{name: "the record was never written", stops: func(g *gate) *stop { return &g.appends }},
		{
			name:    "the record was written and not synced",
			stops:   func(g *gate) *stop { return &g.syncs },
			written: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const slip = 7

			mods := game(2, transport.Module(), host.DebugModule(), vaultModule(cardinal.Durable()))
			first, disk := startGated(t, mods)
			catalog := first.host.Catalog()

			alice := newCaller(t, 0, catalog).connect(first.url)
			token, _ := alice.said()

			// A tick the journal keeps. A hit of alice's ran in it: her sequence space is in the
			// journal.
			alice.hit(1)
			first.taken(1)

			kept := first.step(1)

			require.Equal(t, codeOK, alice.reply(1).Code)
			first.durable(kept)

			// The disk stops answering. A deposit, which is durable, and a hit, which is not, run
			// in the next tick.
			stopped := tc.stops(disk)
			disk.shut(t, stopped)

			alice.deposit(2, slip)
			alice.hit(3)
			first.taken(3)

			lost := first.step(1)

			// The tick's frame is with the client at once: the state the two commands made, and
			// the reply to the hit.
			alice.at(lost)
			require.Equal(t, codeOK, alice.reply(3).Code)
			require.Equal(t, uint32(1), alice.vault(slip), "the client sees what its deposit did")
			require.Equal(t, int64(heroHP)-2, health(t, first.running, 0))

			// The reply to the deposit waits for the journal, which does not have the tick.
			stats := first.host.SessionStats()
			require.Equal(t, uint64(1), stats.RepliesHeld, "%+v", stats)
			require.Zero(t, stats.RepliesReleased, "%+v", stats)
			require.False(t, alice.answered(2), "a durable command was answered from a tick the journal does not have")

			// The process is killed while its writer waits for the disk.
			stopped.reached(t)

			second := steppedOn(t, first.left(), mods)
			recovery := second.host.Recovery()

			if tc.written {
				require.Equal(t, lost, recovery.Tick, "the record was in the file")
			} else {
				require.Equal(t, kept, recovery.Tick, "the tick is gone")
			}

			// The client comes back with what it held: its state of the tick, its sequence space,
			// and a deposit with no reply.
			before := alice.epoch()

			alice.close()
			require.False(t, alice.answered(2), "the stream ended with a reply to the durable command")
			alice.connect(second.url)

			again, same := alice.said()
			require.NotEqual(t, before, alice.epoch(), "a restart is a new stream epoch")
			require.Equal(t, token, again, "the sequence space is the one the client was in")
			require.True(t, same)

			// Its baseline is the state the journal kept.
			require.Equal(t, recovery.Tick, alice.now())

			alice.deposit(2, slip)

			if tc.written {
				// The tick is there, and with it the reply the deposit was given. The client gets it
				// now, from memory, and the deposit does not run again. Nothing was lost.
				reply := alice.reply(2)
				require.Equal(t, codeOK, reply.Code)
				require.Equal(t, lost, reply.Tick, "the tick that first answered the command")

				requireNotRun(t, second.running, 1)
				assert.Equal(t, []uint32{1}, deposited(t, second.running, slip), "the deposit ran once")
				assert.Equal(t, int64(heroHP)-2, health(t, second.running, 0), "both hits are in the journal")

				return
			}

			// The state the client was sent went back: the baseline is of a lower tick, and has
			// neither the deposit nor the second hit.
			require.Less(t, alice.now(), lost)
			require.Zero(t, alice.vault(slip))
			require.Equal(t, []uint32{0}, deposited(t, second.running, slip))
			require.Equal(t, int64(heroHP)-1, health(t, second.running, 0))

			// The deposit runs now, for the first time in a tick the shard keeps, and is answered
			// once that tick is in the journal.
			second.taken(1)

			ran := second.step(1)
			reply := alice.reply(2)

			require.Equal(t, codeOK, reply.Code)
			require.Equal(t, ran, reply.Tick)
			assert.Equal(t, []uint32{1}, deposited(t, second.running, slip), "the deposit ran once")

			// The hit was acknowledged from the tick that is gone: a lost acknowledgement. The
			// client has its answer and does not send number 3 again, so the hit is in no tick.
			// Its next command is number 4, which the shard takes: its memory of the space ends at
			// 2, and it remembers numbers, not a count.
			assert.Equal(t, int64(heroHP)-1, health(t, second.running, 0), "the acknowledged hit is in no tick")

			alice.hit(4)
			second.taken(2)
			second.step(1)

			require.Equal(t, codeOK, alice.reply(4).Code)
			assert.Equal(t, int64(heroHP)-2, health(t, second.running, 0))
			assert.Equal(t, []uint32{1}, deposited(t, second.running, slip))

			stats = second.host.SessionStats()
			assert.Zero(t, stats.Duplicate, "%+v", stats)
		})
	}
}

// TestKillLosesASequenceSpaceTheJournalNeverSaw: a client's every command ran in ticks that a
// kill took back, so its sequence space is in no tick the journal has. It was acknowledged for
// the command that is not durable, and holds no reply to the durable one.
//
// After the restart the shard does not know the client's token. It tells the client another: the
// client's commands with no reply fail, none of them is in a tick that is still there, and it
// counts from 1. What it lost beyond that is the acknowledgement. Nothing of the space ran, so
// nothing can run twice.
func TestKillLosesASequenceSpaceTheJournalNeverSaw(t *testing.T) {
	t.Parallel()

	const slip = 9

	mods := game(2, transport.Module(), host.DebugModule(), vaultModule(cardinal.Durable()))
	first, disk := startGated(t, mods)

	alice := newCaller(t, 0, first.host.Catalog()).connect(first.url)
	token, _ := alice.said()

	first.durable(first.step(2))
	disk.shut(t, &disk.appends)

	alice.hit(1)
	alice.deposit(2, slip)
	first.taken(2)

	lost := first.step(1)

	alice.at(lost)
	require.Equal(t, codeOK, alice.reply(1).Code)
	require.Equal(t, uint32(1), alice.vault(slip))
	require.False(t, alice.answered(2), "a durable command was answered from a tick the journal does not have")

	second := steppedOn(t, first.left(), mods)
	require.Equal(t, lost-1, second.host.Recovery().Tick)

	alice.close()
	require.False(t, alice.answered(2))
	alice.connect(second.url)

	// The space is gone with its ticks. A client that held a reply to a durable command could not
	// be here: that reply is sent when the journal has the tick, and with the tick the space.
	again, same := alice.said()
	require.False(t, same, "the journal never saw the client's sequence space")
	require.NotEqual(t, token, again)

	require.Equal(t, int64(heroHP), health(t, second.running, 0), "the acknowledged hit is in no tick")
	require.Equal(t, []uint32{0}, deposited(t, second.running, slip))

	// The client counts from 1 in the space it was told. The deposit is a new command there, and
	// runs once.
	alice.deposit(1, slip)
	second.taken(1)

	ran := second.step(1)
	reply := alice.reply(1)

	require.Equal(t, codeOK, reply.Code)
	require.Equal(t, ran, reply.Tick)

	alice.hit(2)
	second.taken(2)
	second.step(1)

	require.Equal(t, codeOK, alice.reply(2).Code)
	assert.Equal(t, []uint32{1}, deposited(t, second.running, slip), "the deposit ran once")
	assert.Equal(t, int64(heroHP)-1, health(t, second.running, 0))
}

// TestDurableCommandOfAnAbortedTickIsAnsweredInternalOnceTheJournalHasTheTick: a tick that
// aborts answers every command it was handed with INTERNAL, and the journal holds that outcome
// like any other: the command does not run again. So the INTERNAL of a durable command waits for
// the journal as an OK would, while the one of a command that is not durable is in the tick's
// frame. After a restart the durable command's repeat is answered INTERNAL from memory, in a
// reply batch.
func TestDurableCommandOfAnAbortedTickIsAnsweredInternalOnceTheJournalHasTheTick(t *testing.T) {
	t.Parallel()

	const slip = 5

	mods := game(2, transport.Module(), host.DebugModule(), troubleModule(), vaultModule(cardinal.Durable()))
	first, disk := startGated(t, mods)

	alice := newCaller(t, 0, first.host.Catalog()).connect(first.url)
	token, _ := alice.said()

	first.durable(first.step(2))

	open := disk.shut(t, &disk.syncs)

	alice.deposit(1, slip)
	alice.boom(3)
	first.taken(2)

	aborted := first.step(1)

	// The frame of the tick, with the reply to the command that made it abort.
	alice.at(aborted)

	culprit := alice.reply(3)
	require.Equal(t, codeInternal, culprit.Code)
	require.Zero(t, culprit.Tick, "a reply of a frame")

	stats := first.host.SessionStats()
	require.Equal(t, uint64(1), stats.RepliesHeld, "%+v", stats)
	require.False(t, alice.answered(1), "a durable command was answered before the journal had its tick")

	// The disk answers: the journal has the tick, and the deposit its reply.
	open()

	bystander := alice.reply(1)
	require.Equal(t, codeInternal, bystander.Code)
	require.Equal(t, aborted, bystander.Tick)
	require.Equal(t, []uint32{0}, deposited(t, first.running, slip), "the deposit did not run: its tick aborted")

	first.durable(aborted)

	second := first.killed()

	alice.close()
	alice.connect(second.url)

	again, same := alice.said()
	require.Equal(t, token, again)
	require.True(t, same)

	alice.deposit(1, slip)
	alice.boom(3)

	assert.Equal(t, bystander, alice.reply(1), "the reply the command was first given")
	assert.Equal(t, culprit, alice.reply(3), "the reply the command was first given")

	requireNotRun(t, second, 2)
	assert.Equal(t, []uint32{0}, deposited(t, second, slip), "the deposit never ran")
}

// TestDurableMarkIsNotInTheJournal: declaring a command durable changes what the shard does with
// the reply, and nothing that is stored or sent. The game with the mark and the game without it
// have one lock and one schema hash, a journal one of them wrote is the other's to replay and to
// start from, snapshot and all, and what it remembers of the senders' numbers answers the
// repeats under either: in a reply batch where the command is durable, in a frame where it is
// not.
func TestDurableMarkIsNotInTheJournal(t *testing.T) {
	t.Parallel()

	marked := game(2, transport.Module(), host.DebugModule(), vaultModule(cardinal.Durable()))
	plain := game(2, transport.Module(), host.DebugModule(), vaultModule())

	require.Equal(t, lockFor(t, plain), lockFor(t, marked), "the mark is not in the lock")

	cases := []struct {
		name         string
		wrote, reads []cardinal.ModuleDef
		// batched says that the reading game declares the command durable.
		batched bool
	}{
		{name: "written with the mark, read without it", wrote: marked, reads: plain},
		{name: "written without the mark, read with it", wrote: plain, reads: marked, batched: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			first := startStepped(t, tc.wrote)

			alice := newCaller(t, 0, first.host.Catalog()).connect(first.url)
			token, _ := alice.said()

			// One deposit before the snapshot, and one after it.
			alice.deposit(1, 11)
			first.taken(1)

			early := first.step(1)

			require.Equal(t, codeOK, alice.reply(1).Code)

			first.stepTo(crashSnapshotEvery)
			first.snapshotOf(crashSnapshotEvery)

			alice.deposit(2, -1)
			first.taken(2)

			late := first.step(1)

			require.Equal(t, codeRejected, alice.reply(2).Code)
			first.durable(late)

			// The other game replays the journal: every tick's digest is what the journal says.
			replayDir := first.left()
			replayed := runMain(crashOptions(t, replayDir, tc.reads), tc.reads, "replay", "--journal", replayDir)
			require.Equal(t, host.ExitOK, replayed.code, "%s%s", replayed.stdout, replayed.stderr)

			// And starts from it.
			dir := first.left()
			other := serve(t, crashOptions(t, dir, tc.reads), tc.reads)

			recovery := other.host.Recovery()
			require.Equal(t, cardinal.TickNum(crashSnapshotEvery), recovery.Snapshot)
			require.Equal(t, late, recovery.Tick)
			require.Equal(t, first.host.History(), other.host.History())
			require.Equal(t, first.host.Catalog().SchemaHash(), other.host.Catalog().SchemaHash())

			alice.close()
			alice.connect(other.url)

			again, same := alice.said()
			require.Equal(t, token, again)
			require.True(t, same)

			// The repeats are answered with what the first game gave them, and do not run.
			alice.deposit(1, 11)
			alice.deposit(2, -1)

			one, two := alice.reply(1), alice.reply(2)

			assert.Equal(t, codeOK, one.Code)
			assert.Equal(t, codeRejected, two.Code)

			if tc.batched {
				assert.Equal(t, early, one.Tick, "a reply batch names the tick that answered")
				assert.Equal(t, late, two.Tick, "a reply batch names the tick that answered")
			} else {
				assert.Zero(t, one.Tick, "a reply of a frame")
				assert.Zero(t, two.Tick, "a reply of a frame")
			}

			requireNotRun(t, other, 2)
			assert.Equal(t, []uint32{1}, deposited(t, other, 11), "the deposit ran once")

			// The client goes on in its sequence space.
			alice.deposit(3, 13)
			assert.Equal(t, codeOK, alice.reply(3).Code)
			assert.Equal(t, []uint32{1, 1}, deposited(t, other, 11, 13))
		})
	}
}

// TestRepeatAfterACrashIsAnsweredWhatTheJournalRecords is the review's F1 with an actual
// reconnect. A client's durable command is rejected, the client is told so, and the process is
// killed. The binary that comes back answers that command otherwise, with the same state: no
// digest tells it from the one that logged the tick. The client comes back and sends the command
// again, and is answered from the sequence memory the recovery rebuilt.
//
// It used to be told the new binary's answer, which no tick of the shard ever gave it. The
// journal's commit record holds the reply the client was given, and:
//
//   - pinned to the logged version (CARDINAL_SIM_VERSION) under another configuration, the binary
//     replays the history as another build's, unchecked, and its memory has the logged answer:
//     the client is told again what it was told, from the tick that told it;
//   - pinned under the logged configuration, the binary is the logging build as far as any check
//     goes, and its answer diverges from the log: it does not start.
func TestRepeatAfterACrashIsAnsweredWhatTheJournalRecords(t *testing.T) {
	t.Parallel()

	version := sha256.Sum256([]byte("the build that logged the history"))
	pinned := func(config string) func(*host.Options) {
		return func(opts *host.Options) {
			opts.SimVersion = version
			opts.ModuleConfig = []byte(config)
		}
	}

	mods := game(2, transport.Module(), host.DebugModule(), vaultModule(cardinal.Durable()))
	first := startStepped(t, mods, pinned("logged"))

	alice := newCaller(t, 0, first.host.Catalog()).connect(first.url)
	token, _ := alice.said()

	alice.deposit(1, -1)
	first.taken(1)

	ran := first.step(1)
	told := alice.reply(1)

	require.Equal(t, codeRejected, told.Code)
	require.Equal(t, "no such slip", told.Message)
	require.Equal(t, ran, told.Tick)

	// Killed: the client holds its reply, so the journal has the tick.
	logged, again := first.left(), first.left()

	otherwise := game(2, transport.Module(), host.DebugModule(),
		vaultModuleWith(VaultSystem{Refusal: "the vault is closed"}, cardinal.Durable()))

	// Under the logged configuration the other binary passes for the logging one, until its answer.
	h, err := host.New(crashOptions(t, again, otherwise, pinned("logged")), otherwise...)
	if h != nil {
		require.NoError(t, h.Close(), "a host that should not have started")
	}

	var diverged *journal.DivergenceError

	if assert.ErrorAs(t, err, &diverged) {
		assert.Equal(t, ran, diverged.Tick)
	}

	// Under another configuration it starts, and counts what it replayed as unverified.
	second := steppedOn(t, logged, otherwise, pinned("another"))
	recovery := second.host.Recovery()

	require.Equal(t, ran, recovery.Tick)
	assert.Equal(t, recovery.Replayed, recovery.Unverified, "%+v", recovery)

	alice.close()
	alice.connect(second.url)

	kept, same := alice.said()
	require.Equal(t, token, kept)
	require.True(t, same, "the journal kept the client's sequence space")

	alice.deposit(1, -1)

	repeated := alice.reply(1)
	assert.Equal(t, codeRejected, repeated.Code)
	assert.Equal(t, "no such slip", repeated.Message, "the answer the client was first given")
	assert.Equal(t, ran, repeated.Tick, "from the tick that gave it")
	assert.Equal(t, uint64(1), second.host.SessionStats().Replayed, "answered from memory, not run again")
}
