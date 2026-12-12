package hosttest_test

import (
	"fmt"
	"strconv"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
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
// the sender's journal as the test counts it: a test that wipes a journal starts the shard again
// with the next number, since the new journal numbers its messages from 1 again.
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

// Probe is the signal the probe admits in every tick. N counts the ticks it was admitted in, and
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
	Got cardinal.Map[string, Tally]
	// Probes tallies the probe's signals. One that was not the next is counted in Bad.
	Probes Tally
	// Commands counts the players' commands.
	Commands uint64
	// First is the tick that posted the shard's first message: the tick of that message's ID.
	First uint64
	// Refused counts the messages Post.To refused: the outbox limits the game configures (see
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

// side is the configuration of a shard's mail system.
type side struct {
	Peer cardinal.Address
	Life uint32
}

// handles are the handles of a mail system, whichever way it faces.
type handles[Out, In East | West] struct {
	rates  cardinal.Recv[Rate]
	probes cardinal.Recv[Probe]
	sends  cardinal.Cmds[Send]
	in     cardinal.Cmds[In]
	out    cardinal.Post[Out]
	ledger cardinal.WriteSingleton[Ledger]
}

// deliver is one tick of a mail system: it takes the test's orders, applies what the other shard
// sent, and posts.
func deliver[Out, In East | West](tick cardinal.Tick, cfg side, h handles[Out, In]) {
	ledger := h.ledger.Mut()

	for rate := range h.rates.All() {
		ledger.Min, ledger.Max = rate.Min, rate.Max
	}

	var salt uint64

	for probe := range h.probes.All() {
		salt = probe.Salt
		ledger.Probes.add(probe.N, 0)
	}

	h.in.Each(func(cmd cardinal.Cmd[In]) error {
		from, ok := cmd.Sender.Shard()
		if !ok {
			return cardinal.Reject("mail comes from shards")
		}

		got := letter(cmd.Body)
		key := gotKey(from, got.Life)

		tally, _ := ledger.Got.Get(key)
		tally.add(got.N, got.Nonce)
		ledger.Got.Set(key, tally)

		return nil
	})

	count := uint64(ledger.Min)
	if ledger.Max > ledger.Min {
		count += mix(uint64(tick.Number)^salt) % uint64(ledger.Max-ledger.Min+1)
	}

	h.sends.Each(func(cmd cardinal.Cmd[Send]) error {
		ledger.Commands++
		count += uint64(cmd.Body.Count)

		return nil
	})

	if count > 0 && ledger.First == 0 {
		ledger.First = uint64(tick.Number)
	}

	for range count {
		n := ledger.Sent.Last + 1
		nonce := mix(n*0x9E3779B97F4A7C15 ^ salt)

		if err := h.out.To(cfg.Peer, Out(letter{Life: cfg.Life, N: n, Nonce: nonce})); err != nil {
			ledger.Refused++

			continue
		}

		ledger.Sent.add(n, nonce)
	}
}

// eastMail is the mail system of the shard that posts East and takes West.
type eastMail struct {
	Rates  cardinal.Recv[Rate]
	Probes cardinal.Recv[Probe]
	Sends  cardinal.Cmds[Send]
	In     cardinal.Cmds[West]
	Out    cardinal.Post[East]
	Ledger cardinal.WriteSingleton[Ledger]

	Side side
}

func (s eastMail) Run(tick cardinal.Tick) {
	deliver(tick, s.Side, handles[East, West]{
		rates: s.Rates, probes: s.Probes, sends: s.Sends, in: s.In, out: s.Out, ledger: s.Ledger,
	})
}

// westMail is the mail system of the shard that posts West and takes East.
type westMail struct {
	Rates  cardinal.Recv[Rate]
	Probes cardinal.Recv[Probe]
	Sends  cardinal.Cmds[Send]
	In     cardinal.Cmds[East]
	Out    cardinal.Post[West]
	Ledger cardinal.WriteSingleton[Ledger]

	Side side
}

func (s westMail) Run(tick cardinal.Tick) {
	deliver(tick, s.Side, handles[West, East]{
		rates: s.Rates, probes: s.Probes, sends: s.Sends, in: s.In, out: s.Out, ledger: s.Ledger,
	})
}

// game says which of the two shards a process is.
type game struct {
	// west makes the shard the one that posts West and takes East.
	west bool
	// life is the life of the shard's journal, from 1.
	life uint32
}

func (g game) name() string {
	if g.west {
		return westName
	}

	return eastName
}

// address is the shard's address, and peer the other shard's.
func (g game) address() cardinal.Address {
	return cardinal.ShardAddress(projectName, g.name())
}

func (g game) peer() cardinal.Address {
	return game{west: !g.west}.address()
}

// modules returns the shard's manifest: the mail module, and the two framework modules a shard
// with sessions and a link has.
func (g game) modules() []cardinal.ModuleDef {
	parts := []cardinal.Part{
		cardinal.Singleton[Ledger](cardinal.PerShard),
		cardinal.Command[Send](),
		cardinal.Signal[Rate](cardinal.External),
		cardinal.Signal[Probe](cardinal.External),
	}

	cfg := side{Peer: g.peer(), Life: g.life}

	if g.west {
		parts = append(parts,
			cardinal.Outbox[West](),
			cardinal.Command[East](cardinal.From(cardinal.Shards)),
			cardinal.System(westMail{Side: cfg}),
		)
	} else {
		parts = append(parts,
			cardinal.Outbox[East](),
			cardinal.Command[West](cardinal.From(cardinal.Shards)),
			cardinal.System(eastMail{Side: cfg}),
		)
	}

	return []cardinal.ModuleDef{cardinal.Module(mailModule, parts...), isc.Module(), transport.Module()}
}

// wireOf returns the text of a game's wire lock and the catalog bound to it. The lock is built in
// code, from the schema of every module in the manifest, the framework's among them: isc.Inbox
// and isc.Arrived, and the three session signals.
//
// The catalog is bound to a shard built here and thrown away. A link looks its codecs up by Go
// type, so it serves the shard the host builds from the same modules.
func wireOf(mods []cardinal.ModuleDef) (string, *wire.Catalog, error) {
	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
	if err != nil {
		return "", nil, fmt.Errorf("build the game: %w", err)
	}

	schema, err := wire.Reflect(shard.Schema())
	if err != nil {
		return "", nil, fmt.Errorf("reflect the game: %w", err)
	}

	text := string(wire.NewLock(schema).Format())

	catalog, err := wire.BindText(shard.Schema(), text)
	if err != nil {
		return "", nil, fmt.Errorf("bind the game's lock: %w", err)
	}

	return text, catalog, nil
}
