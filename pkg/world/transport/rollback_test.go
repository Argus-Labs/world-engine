package transport_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/argus-labs/world-engine/pkg/world/transport"
)

func TestLostAckLeavesAHoleInTheSequenceSpace(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)

	first := before.open("alice", before.fresh()).join()
	first.put(1, 5)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 1 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)

	// The journal has everything up to here, and nothing after.
	section, snapshot := before.snapshot(mem)
	kept := len(before.logged)

	first.put(2, 6)

	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 2 })
	first.awaitTick(before.tick())
	requireReply(t, first, 2, codeOK)

	after := before.restart(section, snapshot, kept, nil)

	// The space is in the journal, with command 1: the client is told the token it held, and its
	// baseline is of a tick below the one its state was of.
	second := after.open("alice", first.again()).join()
	assert.Equal(t, first.token(), second.token())
	assert.Less(t, second.tickNow(), first.tickNow(), "the restart took a tick back that the client had seen")

	// It sends again what it has no reply to, and then its next command. It does not send 2.
	second.put(3, 7)
	second.put(4, 8)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 2 })
	assert.Zero(t, after.srv.Stats().Duplicate, "the shard remembers neither number: both are new to its history")

	ran := after.tick()
	second.awaitTick(ran)
	requireReply(t, second, 4, codeOK)
	requireReply(t, second, 3, codeOK)

	// In the history the shard has now, each of the two ran once, and the command whose reply was
	// lost with its tick did not run: the client was told that it had.
	assert.Equal(t, []uint32{0, 1, 1}, after.runs(6, 7, 8))

	// The numbers below the hole are still known: command 1 is a repeat, and does not run.
	second.put(1, 5)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Replayed == 1 })
	second.awaitTick(after.tick())
	requireReply(t, second, 1, codeOK)
	assert.Equal(t, []uint32{0}, after.runs(5), "it ran in the process before, and not again")
}

func TestLostAckInASequenceSpaceTheJournalNeverSaw(t *testing.T) {
	t.Parallel()

	mem := transport.NewMemory(0)
	before := journaled(t, 77, mem, new(numbers), nil)
	before.tick()

	section, snapshot := before.snapshot(mem)
	kept := len(before.logged)

	first := before.open("alice", before.fresh()).join()
	first.put(1, 5)
	first.put(2, 6)
	awaitStats(t, before, func(s transport.Stats) bool { return s.Admitted == 2 })
	first.awaitTick(before.tick())
	requireReply(t, first, 1, codeOK)
	requireReply(t, first, 2, codeOK)

	after := before.restart(section, snapshot, kept, nil)

	second := after.open("alice", first.again()).join()
	assert.NotEqual(t, first.token(), second.token(), "the journal has no command of the space: it is gone")

	// The client gives up command 2 and counts from 1. A client that went on counting instead
	// would be served as well: number 3 is as new to the space as number 1.
	second.put(1, 8)
	second.put(2, 9)
	second.put(3, 10)
	awaitStats(t, after, func(s transport.Stats) bool { return s.Admitted == 3 })
	assert.Zero(t, after.srv.Stats().Duplicate)

	ran := after.tick()
	second.awaitTick(ran)
	requireReply(t, second, 1, codeOK)
	requireReply(t, second, 3, codeOK)
	requireReply(t, second, 2, codeOK)

	assert.Equal(t, []uint32{0, 0, 1, 1, 1}, after.runs(5, 6, 8, 9, 10))
}
