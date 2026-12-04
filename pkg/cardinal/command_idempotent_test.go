package cardinal_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// idemCast is a retry-safe player command.
type idemCast struct {
	cardinal.Idempotent

	Ability string
}

func (idemCast) Name() string { return "idem_cast" }

// idemShardOnly is a retry-safe command only shards may send, so a player's copy is rejected.
type idemShardOnly struct {
	cardinal.Idempotent
}

func (idemShardOnly) Name() string { return "idem_shard_only" }

type idemRun struct {
	sender string
	id     uint64
}

// newIdemWorld returns a world that records every idemCast and idemShardOnly its system runs.
func newIdemWorld(t *testing.T) (*cardinaltest.TestWorld, *[]idemRun) {
	t.Helper()

	var runs []idemRun

	w := cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
		cast := w.RegisterCommand[idemCast]()
		shardOnly := w.RegisterCommand[idemShardOnly](cardinal.FromShards)

		w.AddSystem(func(_ *cardinal.World) {
			for c := range cast.All() {
				runs = append(runs, idemRun{sender: c.Sender(), id: c.Payload.CommandID})
			}

			for c := range shardOnly.All() {
				runs = append(runs, idemRun{sender: c.Sender(), id: c.Payload.CommandID})
			}
		})
	})

	return w, &runs
}

func castID(id uint64) idemCast {
	return idemCast{CommandID: id, Ability: "fireball"}
}

func shardOnlyID(id uint64) idemShardOnly {
	return idemShardOnly{CommandID: id}
}

func rejectedFor(player cardinal.PlayerID, id uint64) cardinaltest.Sent[cardinal.CommandRejected] {
	return cardinaltest.Sent[cardinal.CommandRejected]{
		Recipient: player,
		Payload: cardinal.CommandRejected{
			Command: "idem_shard_only", Reason: cardinal.ShardOnly, CommandID: id,
		},
	}
}

// A retry of an admitted command, in a later tick or the same one, never runs the handler again.
func TestIdempotent_RepeatOfAdmittedRunsOnce(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)

	w.SendCommand("alice", castID(7))
	w.Tick()
	require.Len(t, *runs, 1)

	w.SendCommand("alice", castID(7)) // The client's send failed as far as it knows, so it retries.
	w.Tick()
	assert.Len(t, *runs, 1, "a repeat of an admitted command is dropped")
	assert.Empty(t, w.Events[cardinal.CommandRejected](), "and dropped silently")

	w.SendCommand("alice", castID(8))
	w.SendCommand("alice", castID(8)) // The first copy and the repeat in one tick.
	w.Tick()
	assert.Len(t, *runs, 2, "a new ID runs once, even when it arrives twice in one tick")
}

// A retry of a rejected command is rejected again with the first verdict, so a lost rejection is
// repeated and the command never runs.
func TestIdempotent_RepeatOfRejectedIsRejectedAgain(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)

	w.SendCommand("bob", shardOnlyID(9))
	w.Tick()
	assert.Equal(t, []cardinaltest.Sent[cardinal.CommandRejected]{rejectedFor("bob", 9)},
		w.Events[cardinal.CommandRejected]())

	w.SendCommand("bob", shardOnlyID(9))
	w.SendCommand("bob", shardOnlyID(9))
	w.Tick()
	assert.Empty(t, *runs)
	assert.Equal(t,
		[]cardinaltest.Sent[cardinal.CommandRejected]{rejectedFor("bob", 9), rejectedFor("bob", 9)},
		w.Events[cardinal.CommandRejected](), "each copy gets the first rejection again")
}

// Two players' commands with the same ID are judged apart.
func TestIdempotent_IDsArePerPlayer(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)

	w.SendCommand("alice", castID(5))
	w.SendCommand("bob", castID(5))
	w.Tick()
	assert.Equal(t, []idemRun{{"alice", 5}, {"bob", 5}}, *runs, "bob's 5 is not alice's repeat")
}

// IDs are remembered per command type: a client that numbers each command type from 1 has every
// command judged, and a rejection is replayed only for the command type it was given to.
func TestIdempotent_IDsArePerCommandType(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)

	w.SendCommand("alice", shardOnlyID(1))
	w.Tick()
	require.Equal(t, []cardinaltest.Sent[cardinal.CommandRejected]{rejectedFor("alice", 1)},
		w.Events[cardinal.CommandRejected]())

	w.SendCommand("alice", castID(1))
	w.Tick()
	assert.Equal(t, []idemRun{{"alice", 1}}, *runs, "cast 1 is not a repeat of the rejected shard-only 1")
	assert.Empty(t, w.Events[cardinal.CommandRejected](), "no rejection is replayed under cast's name")

	w.SendCommand("alice", shardOnlyID(2))
	w.SendCommand("alice", castID(2)) // Registered first, so judged first within the tick.
	w.Tick()
	assert.Equal(t, []idemRun{{"alice", 1}, {"alice", 2}}, *runs)
	assert.Equal(t, []cardinaltest.Sent[cardinal.CommandRejected]{rejectedFor("alice", 2)},
		w.Events[cardinal.CommandRejected](), "shard-only 2 is judged, not dropped as cast 2's repeat")
}

// An ID is remembered for 30 s of the tick's server time, then judged afresh. The test world's
// step at height h runs at Unix(h).
func TestIdempotent_IDsAreForgottenAfter30Seconds(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)

	w.Tick()
	judgedAt := w.TickHeight() + 1
	w.SendCommand("alice", castID(20))
	w.Tick()
	require.Len(t, *runs, 1)

	for w.TickHeight()+1 < judgedAt+29 {
		w.Tick()
	}

	w.SendCommand("alice", castID(20))
	w.Tick() // 29 s after the first copy.
	assert.Len(t, *runs, 1, "still remembered at 29 s")

	w.SendCommand("alice", castID(20))
	w.Tick() // 30 s after.
	assert.Len(t, *runs, 2, "judged afresh at 30 s")
}

// Past 256 IDs a player's oldest is forgotten first.
func TestIdempotent_KeepsThePlayersNewest256(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)

	for id := range uint64(257) {
		w.SendCommand("alice", castID(id+1))
	}

	w.Tick()
	require.Len(t, *runs, 257)

	w.SendCommand("alice", castID(2)) // The oldest of the newest 256.
	w.Tick()
	assert.Len(t, *runs, 257, "ID 2 is still remembered")

	w.SendCommand("alice", castID(1))
	w.Tick()
	assert.Len(t, *runs, 258, "ID 1 was dropped to keep 256")
}

// ID 0 means no ID: every copy is judged and may run.
func TestIdempotent_ZeroIsNeverDeduplicated(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)

	w.SendCommand("alice", castID(0))
	w.SendCommand("alice", castID(0))
	w.Tick()
	w.SendCommand("alice", castID(0))
	w.Tick()
	assert.Len(t, *runs, 3)
}

// Commands from other shards are not deduplicated: the memory is per player.
func TestIdempotent_ShardCommandsAreNotDeduplicated(t *testing.T) {
	t.Parallel()
	w, runs := newIdemWorld(t)
	other := cardinal.OtherWorld{Project: "demo", ShardID: "lobby"}

	w.SendShardCommand(other, shardOnlyID(3))
	w.SendShardCommand(other, shardOnlyID(3))
	w.Tick()
	assert.Len(t, *runs, 2)
}

// idemPtrCast embeds Idempotent through a pointer, which a payload without CommandID decodes as nil.
type idemPtrCast struct {
	*cardinal.Idempotent

	Ability string
}

func (idemPtrCast) Name() string { return "idem_ptr_cast" }

// IdemPtrInner is embedded by value in idemPtrOuter, which itself embeds it through a pointer.
type IdemPtrInner struct {
	cardinal.Idempotent
}

type idemPtrOuter struct {
	*IdemPtrInner
}

func (idemPtrOuter) Name() string { return "idem_ptr_outer" }

// Registration refuses Idempotent embedded through a pointer at any depth: a client payload with no
// CommandID would decode the pointer as nil and crash the tick when Cardinal reads the ID.
func TestIdempotent_PointerEmbeddingIsRejectedAtRegistration(t *testing.T) {
	t.Parallel()

	for name, register := range map[string]func(w *cardinal.World){
		"direct": func(w *cardinal.World) { w.RegisterCommand[idemPtrCast]() },
		"nested": func(w *cardinal.World) { w.RegisterCommand[idemPtrOuter]() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var recovered any

			func() {
				defer func() { recovered = recover() }()

				cardinaltest.NewTestWorld(t, register)
			}()

			require.NotNil(t, recovered, "registration must refuse a pointer-embedded Idempotent")
			assert.Contains(t, fmt.Sprint(recovered), "embed Idempotent by value")
		})
	}
}
