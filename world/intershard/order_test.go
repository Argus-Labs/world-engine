package intershard_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
)

// The tests in this file are section 1.1 of DESIGN.md: the order in which a receiver's Update
// sees a sender's messages. Marks move in posting order; effects follow it per command type only.

// Credit and Spend are two command types a bank takes from other shards.
type (
	Credit struct{ Units int64 }
	Spend  struct{ Units int64 }
)

// Balance is the bank's one account.
type Balance struct{ Units int64 }

// bankGame applies credits and spends, each type in a loop of its own, spends first. That is a
// schedule a game may well have: the order of the loops is the game's, not the sender's.
type bankGame struct {
	isc     *intershard.State
	funds   world.Var[Balance]
	credits world.Command[Credit]
	spends  world.Command[Spend]
}

func (b *bankGame) Update(ctx *world.Context) {
	b.isc.Process(ctx)

	for cmd := range b.spends.All(ctx) {
		funds := b.funds.Mut()
		if funds.Units < cmd.Body.Units {
			cmd.Reject("not enough funds")

			continue
		}

		funds.Units -= cmd.Body.Units
	}

	for cmd := range b.credits.All(ctx) {
		b.funds.Mut().Units += cmd.Body.Units
	}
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

// orderedBankGame applies BankOps in one loop. It answers a spend it cannot cover with a Refused
// posted to the sender, without rejecting: the refusal is the bank's business answer, delivered
// like any other message.
type orderedBankGame struct {
	isc     *intershard.State
	funds   world.Var[Balance]
	ops     world.Command[BankOp]
	answers world.Outbox[Refused]
}

func (b *orderedBankGame) Update(ctx *world.Context) {
	if b.isc != nil {
		b.isc.Process(ctx)
	}

	applyBankOps(ctx, b.funds, b.ops, b.answers)
}

func applyBankOps(
	ctx *world.Context, fundsVar world.Var[Balance], ops world.Command[BankOp], answers world.Outbox[Refused],
) {
	for cmd := range ops.All(ctx) {
		funds := fundsVar.Mut()

		switch cmd.Body.Kind {
		case opCredit:
			funds.Units += cmd.Body.Units
		case opSpend:
			if funds.Units >= cmd.Body.Units {
				funds.Units -= cmd.Body.Units

				continue
			}

			addr, ok := cmd.Sender.Address()
			if !ok {
				cmd.Reject("a spend from something that is not a shard")

				continue
			}

			_ = answers.PostDurable(ctx, addr, Refused{Ref: cmd.Body.Ref, Reason: "not enough funds"})
		}
	}
}

// bankSender is the shard the bank's tests deliver from, and bankHistory its history.
const (
	bankSender  = "world.east"
	bankHistory = 7
)

// delivered returns the inputs a link admits for one message: its command and its signal.
func delivered(seq uint32, body any) []world.InputItem {
	return []world.InputItem{
		{Sender: world.Address(bankSender).Identity(), Seq: uint64(seq), Body: body, Durable: true},
		{
			Sender: world.HostIdentity, Seq: uint64(seq),
			Body: &intershard.Arrived{
				Sender: bankSender, History: bankHistory, Epoch: 1, Tick: 1, Seq: seq, Command: true,
			},
			Durable: true,
		},
	}
}

func balanceOf(t *testing.T, sim *world.World) int64 {
	t.Helper()

	return readVar[Balance](t, sim, "bank.Balance").Units
}

// TestEffectOrderAcrossTypesFollowsTheSchedule pins down what the link does not promise: a
// sender posts a credit and then a spend, as two command types. Taken in two ticks, the spend
// succeeds. Taken in one tick, the receiver's Update runs spends before credits and the spend
// is rejected. Which happens depends on how the deliveries fall into ticks, which nobody chooses.
func TestEffectOrderAcrossTypesFollowsTheSchedule(t *testing.T) {
	t.Parallel()

	newBank := func(t *testing.T) *world.World {
		t.Helper()

		sim, err := world.New(func(reg *world.Registry) world.Game {
			return &bankGame{
				isc:     intershard.NewState(reg),
				funds:   world.NewVar[Balance](reg, "bank.Balance"),
				credits: world.NewCommand[Credit](reg, "bank.Credit", world.From(world.Shards)),
				spends:  world.NewCommand[Spend](reg, "bank.Spend", world.From(world.Shards)),
			}
		})
		require.NoError(t, err)

		return sim
	}

	credit, spend := delivered(0, &Credit{Units: 1}), delivered(1, &Spend{Units: 1})

	t.Run("two ticks", func(t *testing.T) {
		t.Parallel()

		sim := newBank(t)

		res, err := sim.Tick(credit...)
		require.NoError(t, err)
		require.True(t, res.Replies[0].OK())

		res, err = sim.Tick(spend...)
		require.NoError(t, err)
		require.True(t, res.Replies[0].OK(), "%+v", res.Replies[0])
		require.Zero(t, balanceOf(t, sim))
	})

	t.Run("one tick", func(t *testing.T) {
		t.Parallel()

		sim := newBank(t)

		res, err := sim.Tick(append(append([]world.InputItem{}, credit...), spend...)...)
		require.NoError(t, err)
		require.True(t, res.Replies[0].OK(), "the credit")
		require.Equal(t, world.CodeRejected, res.Replies[2].Code, "the spend ran before the credit")
		require.Equal(t, int64(1), balanceOf(t, sim))

		// The marks moved in posting order all the same: both messages are taken.
		require.Equal(t, map[string]intershard.Mark{"world.east/7": {Epoch: 1, Tick: 1, Seq: 1}}, marksOf(t, sim))
	})
}

// TestOneCommandTypeKeepsDependentOperationsInOrder is the same sequence as an ordered operation
// envelope: the credit and the spend are both BankOps. In one tick the spend succeeds, because one
// type is one queue and one loop, and a queue keeps a sender's messages in posting order.
//
// A spend the bank cannot cover is answered with a Refused posted to the sender.
func TestOneCommandTypeKeepsDependentOperationsInOrder(t *testing.T) {
	t.Parallel()

	sim, err := world.New(func(reg *world.Registry) world.Game {
		return &orderedBankGame{
			isc:     intershard.NewState(reg),
			funds:   world.NewVar[Balance](reg, "bank.Balance"),
			ops:     world.NewCommand[BankOp](reg, "bank.BankOp", world.From(world.Shards)),
			answers: world.NewOutbox[Refused](reg, "bank.Refused"),
		}
	})
	require.NoError(t, err)
	sim.SetStreamEpoch(1)

	var in []world.InputItem

	in = append(in, delivered(0, &BankOp{Kind: opCredit, Units: 1, Ref: 1})...)
	in = append(in, delivered(1, &BankOp{Kind: opSpend, Units: 1, Ref: 2})...)
	in = append(in, delivered(2, &BankOp{Kind: opSpend, Units: 1, Ref: 3})...)

	res, err := sim.Tick(in...)
	require.NoError(t, err)

	for i, reply := range res.Replies {
		require.True(t, reply.OK(), "input %d: %+v", i, reply)
	}

	require.Zero(t, balanceOf(t, sim), "the credit, then the first spend")

	// The second spend is refused, and the sender hears of it through its own inbox.
	require.Equal(t, []world.Posted[Refused]{{
		ID: world.OutboxID{Epoch: 1, Tick: 1}, To: bankSender, Body: Refused{Ref: 3, Reason: "not enough funds"},
	}}, world.PostedOf[Refused](res.Changes))
}

// Transfer is a player's command to the paying shard: post a credit and then two spends of one
// unit each to the bank, in one tick.
type Transfer struct {
	To string
}

// Heard is what the paying shard has been told by the bank.
type Heard struct {
	Refused uint64
	LastRef uint64
}

func setupPayer(reg *world.Registry) func(*world.Context) {
	transfers := world.NewCommand[Transfer](reg, "bank.Transfer")
	ops := world.NewOutbox[BankOp](reg, "bank.BankOp")
	answers := world.NewCommand[Refused](reg, "bank.Refused", world.From(world.Shards))
	heardVar := world.NewVar[Heard](reg, "bank.Heard", world.PerWorld)

	return func(ctx *world.Context) {
		for cmd := range transfers.All(ctx) {
			to := world.Address(cmd.Body.To)
			_ = ops.PostDurable(ctx, to, BankOp{Kind: opCredit, Units: 1, Ref: 1})
			_ = ops.PostDurable(ctx, to, BankOp{Kind: opSpend, Units: 1, Ref: 2})
			_ = ops.PostDurable(ctx, to, BankOp{Kind: opSpend, Units: 1, Ref: 3})
		}

		for cmd := range answers.All(ctx) {
			heard := heardVar.Mut()
			heard.Refused++
			heard.LastRef = cmd.Body.Ref
		}
	}
}

func setupOrderedBank(reg *world.Registry) func(*world.Context) {
	funds := world.NewVar[Balance](reg, "bank.Balance", world.PerWorld)
	ops := world.NewCommand[BankOp](reg, "bank.BankOp", world.From(world.Shards))
	answers := world.NewOutbox[Refused](reg, "bank.Refused")

	return func(ctx *world.Context) {
		applyBankOps(ctx, funds, ops, answers)
	}
}

// TestDependentOperationsInOneTickThroughTheBroker runs the envelope between two real links: the
// payer posts a credit and two spends in one tick, the bank takes all three in one tick and
// covers the first spend, and its answer to the second reaches the payer.
func TestDependentOperationsInOneTickThroughTheBroker(t *testing.T) {
	t.Parallel()

	b := startBroker(t)

	payer := newNode(t, b, "world.east", mail{setup: setupPayer}).start()
	bank := newNode(t, b, "world.west", mail{west: true, setup: setupOrderedBank}).start()

	await(t, func() bool { return bank.link.Stats().Sessions > 0 }, "the bank's first session")

	payer.step(world.InputItem{Sender: world.PlayerIdentity("p"), Body: Transfer{To: string(bank.addr)}})

	// The bank is not ticked until its reader holds all three: they are then one tick's inputs.
	pump(t, func() bool { return bank.link.Stats().Queued == 3 }, "the three operations to reach the bank", payer)

	res := bank.step()
	require.Len(t, res.Replies, 6, "three commands and their three Arrived inputs, in one tick")

	for i, reply := range res.Replies {
		require.True(t, reply.OK(), "input %d: %+v", i, reply)
	}

	require.Zero(t, readVar[Balance](t, bank.shard, "bank.Balance").Units)

	pump(t, func() bool {
		return readVar[Heard](t, payer.shard, "bank.Heard").Refused == 1
	}, "the bank's answer to reach the payer", payer, bank)

	require.Equal(t, Heard{Refused: 1, LastRef: 3}, readVar[Heard](t, payer.shard, "bank.Heard"))
}
