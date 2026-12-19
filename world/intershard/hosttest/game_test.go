package hosttest_test

import (
	"fmt"
	"strconv"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/intershard"
	"github.com/argus-labs/world-engine/world/session"
	"github.com/argus-labs/world-engine/world/wire"
)

// -------------------------------------------------------------------------------------------------
// The game: mail between two shards
// -------------------------------------------------------------------------------------------------

const (
	projectName = "test"
	eastName    = "east"
	westName    = "west"
	mailModule  = "mail"
)

// East and West are the messages. The east shard posts East and takes West, the west shard the
// reverse, because a shard cannot declare one type as both an outbox and a command. N numbers a
// shard's messages from 1, Nonce is what the sender drew for the message, and Life is the life of
// the sender's snapshot directory as the test counts it: a test that wipes a directory starts the
// shard again with the next number, since the new directory numbers its messages from 1 again.
type East struct {
	Life  uint32
	N     uint64
	Nonce uint64
}

type West struct {
	Life  uint32
	N     uint64
	Nonce uint64
}

// letter is what East and West both are.
type letter struct {
	Life  uint32
	N     uint64
	Nonce uint64
}

// Send is a player's command: post Count more messages to the other shard in this tick.
type Send struct {
	Count uint32
}

// Rate is the test's order to the game, admitted by the probe: from this tick on, post between
// Min and Max messages a tick. It is state once it has run, so a restart keeps it.
type Rate struct {
	Min uint32
	Max uint32
}

// Probe is the input the probe admits in every tick. N counts the ticks it was admitted in, and
// Salt is a number the process drew when it started: what a shard posts depends on it, so a tick
// that a crash took back and another process runs again posts something else under the same IDs.
// A message of the lost tick that had left the shard would then show in the receiver's tally.
type Probe struct {
	N    uint64
	Salt uint64
}

// Tally is one side of a correspondence: how many messages, a hash over them in order, and
// whether any came out of turn.
type Tally struct {
	Count uint64
	Hash  uint64
	// Last is the N of the last message, Bad how many messages did not have the N after the last,
	// and FirstBad the N of the first of those.
	Last     uint64
	Bad      uint64
	FirstBad uint64
}

func (t *Tally) add(n, nonce uint64) {
	if n != t.Last+1 {
		t.Bad++

		if t.FirstBad == 0 {
			t.FirstBad = n
		}
	}

	t.Last = n
	t.Count++
	t.Hash = (t.Hash*0x9E3779B97F4A7C15+n)*0xBF58476D1CE4E5B9 ^ nonce
}

// Ledger is what a shard has posted and what it has applied. It is state: a tick that a crash
// takes back takes its entries back too.
type Ledger struct {
	// Min and Max are the last Rate.
	Min uint32
	Max uint32
	// Sent tallies the messages posted to the other shard.
	Sent Tally
	// Got tallies the messages applied, by sender and life: "<project>.<shard>#<life>".
	Got map[string]Tally
	// Probes tallies the probe's inputs. One that was not the next is counted in Bad.
	Probes Tally
	// Commands counts the players' commands.
	Commands uint64
	// First is the tick that posted the shard's first message: the tick of that message's ID.
	First uint64
	// Refused counts the messages PostDurable refused: the outbox limits the game configures (see
	// limitOutbox) did not admit them, and they were not posted.
	Refused uint64
}

// gotKey is the key of Ledger.Got for the messages of one life of the shard at addr.
func gotKey(addr string, life uint32) string {
	return addr + "#" + strconv.FormatUint(uint64(life), 10)
}

// mix scrambles a number.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	x *= 0x94D049BB133111EB

	return x ^ x>>31
}

// side is the configuration of a shard's mail game.
type side struct {
	Peer world.Address
	Life uint32
}

// mailGame is one shard's v3 world.Game, parameterized by outbound and inbound message types.
type mailGame[Out, In East | West] struct {
	cfg side

	isc     *intershard.State
	signals session.Signals

	rates  world.Input[Rate]
	probes world.Input[Probe]
	sends  world.Command[Send]
	in     world.Command[In]
	out    world.Outbox[Out]
	ledger world.Var[Ledger]
}

func newMailGame[Out, In East | West](
	reg *world.Registry, cfg side, outName, inName string,
) *mailGame[Out, In] {
	return &mailGame[Out, In]{
		cfg:     cfg,
		isc:     intershard.NewState(reg),
		signals: session.NewSignals(reg),
		rates:   world.NewInput[Rate](reg, mailModule+".Rate", world.From(world.Host)),
		probes:  world.NewInput[Probe](reg, mailModule+".Probe", world.From(world.Host)),
		sends:   world.NewCommand[Send](reg, mailModule+".Send"),
		in:      world.NewCommand[In](reg, mailModule+"."+inName, world.From(world.Shards)),
		out:     world.NewOutbox[Out](reg, mailModule+"."+outName),
		ledger:  world.NewVar[Ledger](reg, mailModule+".Ledger", world.PerWorld),
	}
}

// Update advances the mail game by one tick: processes inter-shard bookkeeping, applies the test's
// orders and inbound letters, handles player commands, and posts outbound durable letters.
func (g *mailGame[Out, In]) Update(ctx *world.Context) {
	g.isc.Process(ctx)

	for range g.signals.Connected.All(ctx) {
	}

	for range g.signals.Disconnected.All(ctx) {
	}

	ledger := g.ledger.Mut()

	for rate := range g.rates.All(ctx) {
		ledger.Min, ledger.Max = rate.Body.Min, rate.Body.Max
	}

	var salt uint64

	for probe := range g.probes.All(ctx) {
		salt = probe.Body.Salt
		ledger.Probes.add(probe.Body.N, 0)
	}

	for cmd := range g.in.All(ctx) {
		from, ok := cmd.Sender.Address()
		if !ok {
			cmd.Reject("mail comes from shards")

			continue
		}

		got := letter(cmd.Body)
		key := gotKey(string(from), got.Life)

		if ledger.Got == nil {
			ledger.Got = make(map[string]Tally)
		}

		tally := ledger.Got[key]
		tally.add(got.N, got.Nonce)
		ledger.Got[key] = tally
	}

	count := uint64(ledger.Min)
	if ledger.Max > ledger.Min {
		count += mix(uint64(ctx.Tick)^salt) % uint64(ledger.Max-ledger.Min+1)
	}

	for cmd := range g.sends.All(ctx) {
		ledger.Commands++
		count += uint64(cmd.Body.Count)
	}

	if count > 0 && ledger.First == 0 {
		ledger.First = uint64(ctx.Tick)
	}

	for range count {
		n := ledger.Sent.Last + 1
		nonce := mix(n*0x9E3779B97F4A7C15 ^ salt)

		if err := g.out.PostDurable(ctx, g.cfg.Peer, Out(letter{Life: g.cfg.Life, N: n, Nonce: nonce})); err != nil {
			ledger.Refused++

			continue
		}

		ledger.Sent.add(n, nonce)
	}
}

// game says which of the two shards a process is.
type game struct {
	// west makes the shard the one that posts West and takes East.
	west bool
	// life is the life of the shard's snapshot directory, from 1.
	life uint32
}

func (g game) name() string {
	if g.west {
		return westName
	}

	return eastName
}

// address is the shard's address, and peer the other shard's.
func (g game) address() world.Address {
	return world.ShardAddress(projectName, g.name())
}

func (g game) peer() world.Address {
	return game{west: !g.west}.address()
}

// factory returns the v3 world.Factory for this shard.
func (g game) factory() world.Factory {
	cfg := side{Peer: g.peer(), Life: g.life}

	if g.west {
		return func(reg *world.Registry) world.Game {
			return newMailGame[West, East](reg, cfg, "West", "East")
		}
	}

	return func(reg *world.Registry) world.Game {
		return newMailGame[East, West](reg, cfg, "East", "West")
	}
}

// readLedger reads the shard's mail.Ledger var from its live StateView. Must only be called on the
// tick loop's goroutine (between ticks).
func readLedger(shard *world.World) (Ledger, bool) {
	view := shard.View()
	for i := range view.Vars() {
		v := view.Var(i)
		if v.Entry().Name == mailModule+".Ledger" {
			return *(*Ledger)(v.Ptr()), true
		}
	}

	return Ledger{}, false
}

// wireOf returns a reflected wire catalog for factory. The catalog is built from a scratch world
// and passed to server.Options.Catalog and intershard.Options.Catalog so hosttest exercises the
// real wire encoding without needing generated codecs.
func wireOf(factory world.Factory) (*wire.Catalog, error) {
	shard, err := world.New(factory, world.Options{})
	if err != nil {
		return nil, fmt.Errorf("build the game: %w", err)
	}

	defer func() { _ = shard.Close() }()

	catalog, err := wire.ReflectCatalog(shard.Schema())
	if err != nil {
		return nil, fmt.Errorf("reflect the game's catalog: %w", err)
	}

	return catalog, nil
}
