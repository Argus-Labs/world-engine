package isc_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/isc"
)

// The tests in this file are section 1.1 of DESIGN.md: the order in which a receiver's systems
// see a sender's messages. Marks move in posting order; effects follow it per command type only.

// Credit and Spend are two command types a bank takes from other shards.
type (
	Credit struct{ Units int64 }
	Spend  struct{ Units int64 }
)

// Balance is the bank's one account.
type Balance struct{ Units int64 }

// Bank applies credits and spends, each type in a loop of its own, spends first. That is a
// schedule a game may well have: the order of the loops is the game's, not the sender's.
type Bank struct {
	Funds   world.WriteSingleton[Balance]
	Credits world.Cmds[Credit]
	Spends  world.Cmds[Spend]
}

func (b Bank) Run(world.Tick) {
	b.Spends.Each(func(cmd world.Cmd[Spend]) error {
		funds := b.Funds.Mut()
		if funds.Units < cmd.Body.Units {
			return world.Reject("not enough funds")
		}

		funds.Units -= cmd.Body.Units

		return nil
	})
	b.Credits.Each(func(cmd world.Cmd[Credit]) error {
		b.Funds.Mut().Units += cmd.Body.Units

		return nil
	})
}

// Operation kinds of a BankOp.
const (
	opCredit uint8 = iota + 1
	opSpend
)

// BankOp is the ordered operation envelope: every operation that depends on another goes as one
// command type, so they share one queue and the receiver's one loop takes them in posting order.
// Ref is the sender's own number for the operation, so that an answer can name it.
type BankOp struct {
	Kind  uint8
	Units int64
	Ref   uint64
}

// Refused is the bank's answer to an operation it did not carry out, posted back to the sender.
type Refused struct {
	Ref    uint64
	Reason string
}

// OrderedBank applies BankOps in one loop. It answers a spend it cannot cover with a Refused
// posted to the sender, and returns nil: the refusal is the bank's business answer, delivered
// like any other message. RejectToo makes it return Reject as well, which takes the answer back.
type OrderedBank struct {
	Funds   world.WriteSingleton[Balance]
	Ops     world.Cmds[BankOp]
	Answers world.Post[Refused]

	RejectToo bool
}

func (b OrderedBank) Run(world.Tick) {
	b.Ops.Each(func(cmd world.Cmd[BankOp]) error {
		funds := b.Funds.Mut()

		switch cmd.Body.Kind {
		case opCredit:
			funds.Units += cmd.Body.Units
		case opSpend:
			if funds.Units >= cmd.Body.Units {
				funds.Units -= cmd.Body.Units

				return nil
			}

			addr, ok := cmd.Sender.Address()
			if !ok {
				return world.Reject("a spend from something that is not a shard")
			}

			b.Answers.To(addr, Refused{Ref: cmd.Body.Ref, Reason: "not enough funds"})

			if b.RejectToo {
				return world.Reject("not enough funds")
			}
		}

		return nil
	})
}

// bankSender is the shard the bank's tests deliver from, and bankHistory its history.
const (
	bankSender  = "world.east"
	bankHistory = 7
)

// delivered returns the inputs a link admits for one message: its command and its signal.
func delivered(seq uint32, body any) []world.Input {
	return []world.Input{
		{Sender: world.ShardIdentity(bankSender), Seq: uint64(seq), Body: body},
		{
			Sender: world.HostIdentity, Seq: uint64(seq),
			Body: &isc.Arrived{Sender: bankSender, History: bankHistory, Tick: 1, Seq: seq},
		},
	}
}

func balanceOf(t *testing.T, shard *world.World) int64 {
	t.Helper()

	balance, ok := world.GetSingleton[Balance](shard)
	require.True(t, ok)

	return balance.Units
}

// TestEffectOrderAcrossTypesFollowsTheSchedule pins down what the link does not promise: a
// sender posts a credit and then a spend, as two command types. Taken in two ticks, the spend
// succeeds. Taken in one tick, the receiver's schedule runs spends before credits and the spend
// is rejected. Which happens depends on how the deliveries fall into ticks, which nobody chooses.
func TestEffectOrderAcrossTypesFollowsTheSchedule(t *testing.T) {
	t.Parallel()

	newBank := func(t *testing.T) *world.World {
		t.Helper()

		shard, err := world.NewWithOptions(world.Options{}, isc.Module(), world.Module("bank",
			world.Singleton[Balance](),
			world.Command[Credit](world.From(world.Shards)),
			world.Command[Spend](world.From(world.Shards)),
			world.System[Bank](),
		))
		require.NoError(t, err)

		return shard
	}

	credit, spend := delivered(0, &Credit{Units: 1}), delivered(1, &Spend{Units: 1})

	t.Run("two ticks", func(t *testing.T) {
		t.Parallel()

		shard := newBank(t)

		res, err := shard.Tick(world.TickInput{Inputs: credit})
		require.NoError(t, err)
		require.True(t, res.Replies[0].OK())

		res, err = shard.Tick(world.TickInput{Inputs: spend})
		require.NoError(t, err)
		require.True(t, res.Replies[0].OK(), "%+v", res.Replies[0])
		require.Zero(t, balanceOf(t, shard))
	})

	t.Run("one tick", func(t *testing.T) {
		t.Parallel()

		shard := newBank(t)

		res, err := shard.Tick(world.TickInput{Inputs: append(append([]world.Input{}, credit...), spend...)})
		require.NoError(t, err)
		require.True(t, res.Replies[0].OK(), "the credit")
		require.Equal(t, world.CodeRejected, res.Replies[2].Code, "the spend ran before the credit")
		require.Equal(t, int64(1), balanceOf(t, shard))

		// The marks moved in posting order all the same: both messages are taken.
		require.Equal(t, map[string]isc.Mark{"world.east/7": {Tick: 1, Seq: 1}}, marksOf(t, shard))
	})
}

// TestOneCommandTypeKeepsDependentOperationsInOrder is the same sequence as an ordered operation
// envelope: the credit and the spend are both BankOps. In one tick the spend succeeds, because one
// type is one queue and one loop, and a queue keeps a sender's messages in posting order.
//
// A spend the bank cannot cover is answered with a Refused posted to the sender. The answer is a
// message of its own: returning Reject after posting it takes the post back with everything else
// the command did.
func TestOneCommandTypeKeepsDependentOperationsInOrder(t *testing.T) {
	t.Parallel()

	newBank := func(t *testing.T, bank OrderedBank) *world.World {
		t.Helper()

		shard, err := world.NewWithOptions(world.Options{}, isc.Module(), world.Module("bank",
			world.Singleton[Balance](),
			world.Command[BankOp](world.From(world.Shards)),
			world.Outbox[Refused](),
			world.System(bank),
		))
		require.NoError(t, err)

		return shard
	}

	inputs := func() []world.Input {
		var in []world.Input

		in = append(in, delivered(0, &BankOp{Kind: opCredit, Units: 1, Ref: 1})...)
		in = append(in, delivered(1, &BankOp{Kind: opSpend, Units: 1, Ref: 2})...)

		return append(in, delivered(2, &BankOp{Kind: opSpend, Units: 1, Ref: 3})...)
	}

	t.Run("in order", func(t *testing.T) {
		t.Parallel()

		shard := newBank(t, OrderedBank{})

		res, err := shard.Tick(world.TickInput{Inputs: inputs()})
		require.NoError(t, err)

		for i, reply := range res.Replies {
			require.True(t, reply.OK(), "input %d: %+v", i, reply)
		}

		require.Zero(t, balanceOf(t, shard), "the credit, then the first spend")

		// The second spend is refused, and the sender hears of it through its own inbox.
		require.Equal(t, []world.Posted[Refused]{{
			ID: world.OutboxID{Tick: 1}, To: bankSender, Body: Refused{Ref: 3, Reason: "not enough funds"},
		}}, world.PostedOf[Refused](res.Changes))
	})

	t.Run("a rejection takes the answer back", func(t *testing.T) {
		t.Parallel()

		shard := newBank(t, OrderedBank{RejectToo: true})

		res, err := shard.Tick(world.TickInput{Inputs: inputs()})
		require.NoError(t, err)
		require.Equal(t, world.CodeRejected, res.Replies[4].Code)
		require.Empty(t, world.PostedOf[Refused](res.Changes), "Reject undid the post")
		require.Empty(t, world.OutboxOf[Refused](shard))
	})
}

// Transfer is a player's command to the paying shard: post a credit and then two spends of one
// unit each to the bank, in one tick.
type Transfer struct {
	To string
}

// Payer posts the three operations of every Transfer, and keeps the answers it gets back.
type Payer struct {
	Transfers world.Cmds[Transfer]
	Ops       world.Post[BankOp]
	Answers   world.Cmds[Refused]
	Heard     world.WriteSingleton[Heard]
}

// Heard is what the paying shard has been told by the bank.
type Heard struct {
	Refused uint64
	LastRef uint64
}

func (p Payer) Run(world.Tick) {
	p.Transfers.Each(func(cmd world.Cmd[Transfer]) error {
		to := world.Address(cmd.Body.To)
		p.Ops.To(to, BankOp{Kind: opCredit, Units: 1, Ref: 1})
		p.Ops.To(to, BankOp{Kind: opSpend, Units: 1, Ref: 2})
		p.Ops.To(to, BankOp{Kind: opSpend, Units: 1, Ref: 3})

		return nil
	})
	p.Answers.Each(func(cmd world.Cmd[Refused]) error {
		heard := p.Heard.Mut()
		heard.Refused++
		heard.LastRef = cmd.Body.Ref

		return nil
	})
}

// TestDependentOperationsInOneTickThroughTheBroker runs the envelope between two real links: the
// payer posts a credit and two spends in one tick, the bank takes all three in one tick and
// covers the first spend, and its answer to the second reaches the payer.
func TestDependentOperationsInOneTickThroughTheBroker(t *testing.T) {
	t.Parallel()

	b := startBroker(t)

	payer := newNode(t, b, "world.east", mail{extra: []world.Part{
		world.Command[Transfer](), world.Outbox[BankOp](),
		world.Command[Refused](world.From(world.Shards)), world.Singleton[Heard](world.PerWorld),
		world.System[Payer](),
	}}).start()
	bank := newNode(t, b, "world.west", mail{west: true, extra: []world.Part{
		world.Singleton[Balance](world.PerWorld), world.Command[BankOp](world.From(world.Shards)),
		world.Outbox[Refused](), world.System[OrderedBank](),
	}}).start()

	await(t, func() bool { return bank.link.Stats().Sessions > 0 }, "the bank's first session")

	payer.step(world.Input{Sender: world.PlayerIdentity("p"), Body: Transfer{To: string(bank.addr)}})

	// The bank is not ticked until its reader holds all three: they are then one tick's inputs.
	pump(t, func() bool { return bank.link.Stats().Queued == 3 }, "the three operations to reach the bank", payer)

	res := bank.step()
	require.Len(t, res.Replies, 7, "three commands and their signals, and the Batch, in one tick")

	for i, reply := range res.Replies {
		require.True(t, reply.OK(), "input %d: %+v", i, reply)
	}

	balance, ok := world.GetSingleton[Balance](bank.shard)
	require.True(t, ok)
	require.Zero(t, balance.Units)

	pump(t, func() bool {
		heard, _ := world.GetSingleton[Heard](payer.shard)

		return heard.Refused == 1
	}, "the bank's answer to reach the payer", payer, bank)

	heard, _ := world.GetSingleton[Heard](payer.shard)
	require.Equal(t, Heard{Refused: 1, LastRef: 3}, heard)
}
