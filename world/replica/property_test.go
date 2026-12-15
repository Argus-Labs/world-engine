package replica_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
	"github.com/argus-labs/world-engine/world/replica/replicatest"
)

// TestMirrorEqualsVisibleState is the mirror property. Random commands run against a shard with
// Public, Owner and Private tables, parents and children, SyncEvery tables and resets, while
// sessions connect, disconnect, reconnect and are sent fresh baselines at random. After every tick
// every client's mirror, fed only the bytes the builder produced, equals the reference visible
// state of its viewer; for a SyncEvery table it equals it on flush ticks and for urgent rows, and
// never holds a value the server did not have. Each client also received exactly the events and
// replies it is entitled to.
func TestMirrorEqualsVisibleState(t *testing.T) {
	t.Parallel()

	seeds, ticks := 300, 150
	if testing.Short() {
		seeds = 40
	}

	for seed := range seeds {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			t.Parallel()

			p := newProperty(t, uint64(seed))
			for range ticks {
				p.churn()
				p.requireGroupRecords()
				p.tick()
				p.requireGroupRecords()
			}
		})
	}
}

var (
	// players may connect. senders also holds a player who never connects. owners also holds the
	// groups, which connected players hear now and then, and the empty identity, which is last.
	players = []world.Identity{"p:a", "p:b", "p:c", "p:d"}
	senders = append(slices.Clone(players), "p:z")
	owners  = append(slices.Clone(senders), red, blue, "g:none", "")
)

type property struct {
	*testWorld

	rng     *rand.Rand
	clients []*client
	history *syncHistory
	// dead holds entities that were destroyed, for ops that name an entity that is gone.
	dead []world.Entity
}

func newProperty(t *testing.T, seed uint64) *property {
	t.Helper()

	// A small part size makes most baselines span several messages. Half the seeds have groups.
	w := newWorld(t, replica.WithBaselineBytes(96))
	if seed%2 == 1 {
		w = newHashGroupWorld(t, seed, replica.WithBaselineBytes(96))
	}

	return &property{testWorld: w, rng: rand.New(rand.NewPCG(seed, 0x5eed)), history: newSyncHistory(w)}
}

// churn changes who is connected, between ticks.
func (p *property) churn() {
	p.t.Helper()

	switch roll := p.rng.IntN(20); {
	case roll < 5 && len(p.clients) < 6:
		p.join(players[p.rng.IntN(len(players))])
	case roll < 8 && len(p.clients) > 0:
		p.leave(p.rng.IntN(len(p.clients)))
	case roll < 10 && len(p.clients) > 0:
		// Reconnect: the same identity, at the same boundary, as a new session.
		i := p.rng.IntN(len(p.clients))
		identity := p.clients[i].identity
		p.leave(i)
		p.join(identity)
	case roll < 11 && len(p.clients) > 0:
		// A fresh baseline for a session that stays connected.
		c := p.clients[p.rng.IntN(len(p.clients))]
		p.baseline(c)
		p.history.check(c, nil)
	case roll < 12:
		// Everyone leaves; the builder forgets the shard until the next session.
		for len(p.clients) > 0 {
			p.leave(0)
		}
	case roll < 13 && len(p.clients) > 0:
		// The builder reads the shard and every player's groups again.
		p.builder.Resync()

		for _, c := range p.clients {
			p.baseline(c)
			p.history.check(c, nil)
		}
	}
}

// requireGroupRecords checks that the builder keeps a record for each group a connected player
// hears, and for no other.
func (p *property) requireGroupRecords() {
	p.t.Helper()

	heard := make(map[world.Identity]struct{})

	for _, c := range p.clients {
		for _, g := range p.heard(c.identity) {
			if _, ok := g.Group(); ok {
				heard[g] = struct{}{}
			}
		}
	}

	require.Len(p.t, heard, replica.GroupRecords(p.builder))
}

func (p *property) join(identity world.Identity) {
	p.t.Helper()

	var interest *hashInterest
	if p.rng.IntN(5) < 2 {
		interest = &hashInterest{shard: p.shard, salt: p.rng.Uint64()}
	}

	c := p.connect(identity, interest)
	p.clients = append(p.clients, c)
	p.history.check(c, nil)
}

func (p *property) leave(i int) {
	p.t.Helper()

	require.NoError(p.t, p.builder.Disconnect(p.clients[i].id))
	p.clients = slices.Delete(p.clients, i, i+1)
}

// tick runs one tick of random commands and checks every client against it.
func (p *property) tick() {
	p.t.Helper()

	var inputs []world.Input

	for range p.rng.IntN(4) {
		in := p.do(senders[p.rng.IntN(len(senders))], p.script()...)
		if p.rng.IntN(7) == 0 {
			body, _ := in.Body.(Do)
			body.Reject = true
			in.Body = body
		}

		inputs = append(inputs, in)
	}

	rootsBefore := p.roots()
	result := p.testWorld.tick(inputs...)

	p.dead = append(p.dead, result.Changes.Destroyed...)

	// With nobody connected a host may skip Build; the builder must cope with both.
	if len(p.clients) > 0 || p.rng.IntN(2) == 0 {
		frames, err := p.builder.Build(result)
		require.NoError(p.t, err)
		p.deliver(frames, p.clients...)
	}

	p.history.record()

	urgent := map[replicatest.Key]struct{}{}

	for _, ch := range result.Changes.Tables {
		entry, _ := p.catalog.ByType(ch.Entry.Type)
		for _, e := range ch.Urgent {
			urgent[replicatest.Key{Type: entry.ID, Entity: e}] = struct{}{}
		}
	}

	rootsAfter := p.roots()

	for _, c := range p.clients {
		after := replica.AllEntities()
		if c.interest != nil {
			after = c.interest.compute()
		}

		p.history.check(c, urgent)
		require.Equal(p.t, expectEvents(result, c, &after, rootsBefore, rootsAfter, p.heard(c.identity)),
			gotEvents(c.mirror),
			"events of client %s at tick %d", c.identity, result.Tick)
		require.Equal(p.t, wantReplies(result, c.identity), c.mirror.Replies(),
			"replies of client %s at tick %d", c.identity, result.Tick)
		require.Equal(p.t, result.Changes.Reset, c.mirror.WasReset())

		c.before = after
		if result.Changes.Reset {
			c.before = replica.EntitySet{}
		}
	}
}

// script returns the ops of one random command.
func (p *property) script() []Op {
	alive := p.alive()

	var (
		ops  []Op
		regs uint8
	)

	for range 1 + p.rng.IntN(6) {
		op := Op{Kind: p.kind(), N: p.rng.Int64N(5), Who: string(owners[p.rng.IntN(len(owners))])}

		switch roll := p.rng.IntN(20); {
		case roll < 3 && regs > 0:
			op.Reg = 1 + uint8(p.rng.IntN(int(regs)))
		case roll < 4 && len(p.dead) > 0:
			op.Entity = p.dead[p.rng.IntN(len(p.dead))]
		case len(alive) > 0:
			op.Entity = alive[p.rng.IntN(len(alive))]
		}

		if (op.Kind == opSpawn || op.Kind == opSpawnChild) && regs < registers {
			regs++
			op.Out = regs
		}

		ops = append(ops, op)
	}

	if p.rng.IntN(12) == 0 {
		// An entity that lives inside one tick: no ChangeSet lists it, an event about it still
		// goes out.
		ops = append(ops,
			Op{Kind: opSpawn, Out: registers, Who: "p:a"},
			Op{Kind: opSetPub, Reg: registers, N: 9},
			Op{Kind: opSeen, Reg: registers, N: 9},
			Op{Kind: opDestroy, Reg: registers},
		)
	}

	return ops
}

// kind picks an op kind: writes and events mostly, a destroy now and then, a reset rarely.
func (p *property) kind() uint8 {
	switch roll := p.rng.IntN(200); {
	case roll == 0:
		return opReset
	case roll < 12:
		return opDestroy
	case roll < 40:
		return opSpawn + uint8(p.rng.IntN(2))
	default:
		return opSetPub + uint8(p.rng.IntN(int(opReset-opSetPub)))
	}
}
