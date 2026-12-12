package wire_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/examples/rampage/combat"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// The referee module gives the combat simulation what the combat example does not have: a reset
// of the run, an Init system, state that outlives a reset, and queues that hold items from one
// tick to the next. A snapshot has to carry all of it.

// MatchOver is the host's word that the match has ended.
type MatchOver struct{}

// MatchesPlayed counts the runs the shard has hosted. It outlives a reset.
type MatchesPlayed struct {
	Count uint32
}

// RoundClock is what the Init system writes when a run starts.
type RoundClock struct {
	Started world.TickNum
	Tickets uint32
}

// Ticket is work the referee hands to a later tick.
type Ticket struct {
	Due    world.TickNum
	Weight float64
}

// LedgerLine records a finished match. Its queue outlives a reset.
type LedgerLine struct {
	Match   uint32
	EndedAt world.TickNum
}

// Whistle starts a run.
type Whistle struct {
	Clock   world.WriteSingleton[RoundClock]
	Tickets world.Push[Ticket]
}

// Run implements the Init system.
func (s Whistle) Run(tick world.Tick) {
	s.Clock.Set(RoundClock{Started: tick.Number})
	s.Tickets.Push(Ticket{Due: tick.Number, Weight: -0.5})
}

// Referee queues a ticket every tick, and ends the run when the host says the match is over.
type Referee struct {
	Over    world.Recv[MatchOver]
	Reset   world.Reset
	Played  world.WriteSingleton[MatchesPlayed]
	Tickets world.Push[Ticket]
	Ledger  world.Push[LedgerLine]
}

// Run implements the system.
func (s Referee) Run(tick world.Tick) {
	s.Tickets.Push(Ticket{Due: tick.Number + refereeBatch, Weight: float64(tick.Number) / refereeBatch})

	if s.Over.Len() == 0 {
		return
	}

	played := s.Played.Mut()
	played.Count++

	s.Ledger.Push(LedgerLine{Match: played.Count, EndedAt: tick.Number})
	s.Reset.Request()
}

// Clerk takes the tickets in batches and the ledger rarely, so that between most ticks both
// queues hold items.
type Clerk struct {
	Tickets world.Drain[Ticket]
	Ledger  world.Drain[LedgerLine]
	Clock   world.WriteSingleton[RoundClock]
}

const (
	refereeBatch = 4
	ledgerEvery  = 97
)

// Run implements the system.
func (s Clerk) Run(tick world.Tick) {
	if tick.Number%refereeBatch == 0 {
		for range s.Tickets.All() {
			s.Clock.Mut().Tickets++
		}
	}

	if tick.Number%ledgerEvery == 0 {
		for range s.Ledger.All() {
		}
	}
}

func refereeModule() world.ModuleDef {
	return world.Module("referee",
		world.Signal[MatchOver](world.External),
		world.Singleton[MatchesPlayed](world.PerShard),
		world.Singleton[RoundClock](),
		world.Queue[Ticket](),
		world.Queue[LedgerLine](world.PerShard),
		world.Init[Whistle](),
		world.System[Referee](),
		world.System[Clerk](),
	)
}

// newRefereedShard returns a combat shard that also has the referee.
func newRefereedShard(t testing.TB) *combatShard {
	t.Helper()

	return newCombatShard(t, refereeModule())
}

// refereedCatalog binds a combat shard with the referee to the checked-in combat lock, extended
// with the referee's types the way `world gen` extends a lock: combat's types keep their numbers
// and so their generated codecs, and the referee's types are coded by reflection. A host that
// adds a module without generated code runs like this.
func refereedCatalog(t testing.TB) *wire.Catalog {
	t.Helper()

	shard := newRefereedShard(t).shard

	lock, err := wire.ParseLock(combat.WireLock())
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	extended, findings := lock.Update(schema)
	require.False(t, wire.Breaking(findings), "%v", findings)

	catalog, err := wire.Bind(shard.Schema(), extended, combat.WireCodecs()...)
	require.NoError(t, err)

	for i := range catalog.Entries() {
		entry := &catalog.Entries()[i]
		_, inCombat := lock.Type(entry.Name)
		require.Equal(t, inCombat, entry.Codec.Generated(), entry.Name)
	}

	return catalog
}
