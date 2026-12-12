package isc

import (
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// ModuleName is the name of the module [Module] returns. It prefixes the wire names of the
// module's types: "isc.Inbox", "isc.Arrived".
const ModuleName = "isc"

// Mark is the ID of the last message a shard has taken from one sender.
type Mark struct {
	Tick uint64
	Seq  uint32
}

func markOf(id cardinal.OutboxID) Mark {
	return Mark{Tick: uint64(id.Tick), Seq: id.Seq}
}

// ID returns the mark as an outbox ID.
func (m Mark) ID() cardinal.OutboxID {
	return cardinal.OutboxID{Tick: cardinal.TickNum(m.Tick), Seq: m.Seq}
}

// Inbox is the record of what a shard has taken from other shards. It is state: it commits in
// the tick that applies a message, it is in every snapshot and in the digest, and a replay
// rebuilds it. That is what makes a message that is delivered twice apply once.
//
// It belongs to the shard and not to the run: a reset leaves it alone, as it leaves the outboxes.
type Inbox struct {
	// Marks holds, for each sender and each life of that sender's journal, the ID of the last
	// message taken from it. The key is "<project>.<shard>/<history>". A sender's messages are
	// taken in the order it posted them, so every ID at or below the mark has been taken and
	// every ID above it has not.
	Marks cardinal.Map[string, Mark]
	// Owed holds the dead letters the shard owes: messages it took in a tick that panicked, whose
	// marks moved and whose commands never ran. Each is recorded in that tick, beside the mark,
	// and stays until a tick admits [Buried] for it, which the link does only once the broker has
	// the dead letter. The key is the message's broker ID, "<project>.<shard>/<history>/<tick>/<seq>".
	Owed cardinal.Map[string, Debt]
}

// Debt is a dead letter a shard owes for a message it took.
type Debt struct {
	// Reason is the dead letter's [DeadReason].
	Reason string
	// Tick is the tick of this shard that took the message.
	Tick uint64
}

// Arrived is the signal a [Link] admits for every message it takes from another shard, in the
// same tick as the message's command: the message with this ID from this sender is taken now.
// Only the host can send it.
type Arrived struct {
	// Sender is the address of the shard that posted the message, "<project>.<shard>".
	Sender string
	// History names the life of the sender's journal that the ID belongs to.
	History uint64
	// Tick and Seq are the message's outbox ID.
	Tick uint64
	Seq  uint32
	// Command is set when the message's command is an input of the same tick. It is not set for
	// a message the link has already dead-lettered, which moves the mark alone.
	Command bool
}

// Batch is the command a [Link] admits once in every tick in which it admits commands from other
// shards. It carries nothing. Because it is a command, a tick that the journal runs again without
// its commands after a panic loses it together with theirs, while the [Arrived] signals stay: so
// the module's system knows, in that very tick, that the commands of the messages it is taking
// did not run, and records the dead letters it owes for them in [Inbox]. Only the host can send it.
type Batch struct{}

// Outbound is the record of the destinations a [Link] has stopped publishing to because the
// broker refuses their oldest message for good: a message larger than the broker takes, for
// one. It is state, per shard like [Inbox], so the refusal outlives the process that met it and
// is in every snapshot. The messages stay in the outbox, in order: nothing behind the refused one
// goes before it. An operator resolves it with [Link.Retry], once the broker takes the message,
// or [Link.Drop].
type Outbound struct {
	// Parked holds, for each parked destination's address, the message the broker refused.
	Parked cardinal.Map[string, Parked]
}

// Parked is a message the broker refused for good, and what it said.
type Parked struct {
	// Tick and Seq are the message's outbox ID.
	Tick uint64
	Seq  uint32
	// Reason is the broker's answer.
	Reason string
}

// Parking is the signal a [Link] admits when it parks a destination, and when a parked
// destination flows again. Only the host can send it.
type Parking struct {
	// To is the destination's address.
	To string
	// Tick, Seq and Reason are those of [Parked]. They are zero when Resumed is set.
	Tick   uint64
	Seq    uint32
	Reason string
	// Resumed says that the destination's messages flow again, and the record goes.
	Resumed bool
}

// Buried is the signal a [Link] admits once the broker has accepted the dead letter of a message
// that [Inbox] says is owed: the module's system then forgets the debt. Only the host can send it.
type Buried struct {
	// Sender, History, Tick and Seq name the message as [Arrived] does.
	Sender  string
	History uint64
	Tick    uint64
	Seq     uint32
}

// markKey names one sender in one life of its journal.
type markKey struct {
	sender  string
	history uint64
}

func (k markKey) String() string {
	// Built in place, so that a key costs the one allocation of the string itself.
	const digits = 20

	var room [96]byte

	b := room[:0]
	if len(k.sender)+1+digits > len(room) {
		b = make([]byte, 0, len(k.sender)+1+digits)
	}

	b = append(b, k.sender...)
	b = append(b, '/')
	b = strconv.AppendUint(b, k.history, 10)

	return string(b)
}

// parseMarkKey reads a key of Inbox.Marks.
func parseMarkKey(s string) (markKey, bool) {
	at := strings.LastIndexByte(s, '/')
	if at <= 0 {
		return markKey{}, false
	}

	history, err := strconv.ParseUint(s[at+1:], 10, 64)
	if err != nil {
		return markKey{}, false
	}

	return markKey{sender: s[:at], history: history}, true
}

// owedKey returns the key of Inbox.Owed for a message: its broker ID.
func owedKey(key markKey, id cardinal.OutboxID) string {
	return key.String() + "/" + id.String()
}

// parseOwedKey reads a key of Inbox.Owed.
func parseOwedKey(s string) (markKey, cardinal.OutboxID, bool) {
	seqAt := strings.LastIndexByte(s, '/')
	if seqAt <= 0 {
		return markKey{}, cardinal.OutboxID{}, false
	}

	tickAt := strings.LastIndexByte(s[:seqAt], '/')
	if tickAt <= 0 {
		return markKey{}, cardinal.OutboxID{}, false
	}

	id, err := cardinal.ParseOutboxID(s[tickAt+1:])
	if err != nil {
		return markKey{}, cardinal.OutboxID{}, false
	}

	key, ok := parseMarkKey(s[:tickAt])

	return key, id, ok
}

// arrivals raises the marks of Inbox to the IDs the tick's Arrived signals name, records the
// dead letters a tick that lost its commands owes, and forgets those the Buried signals name. It
// also keeps Outbound.
type arrivals struct {
	Arrived  cardinal.Recv[Arrived]
	Buried   cardinal.Recv[Buried]
	Batches  cardinal.Cmds[Batch]
	Inbox    cardinal.WriteSingleton[Inbox]
	Parkings cardinal.Recv[Parking]
	Outbound cardinal.WriteSingleton[Outbound]
}

// Run implements the system. A mark is only ever raised, so the order the signals come in and a
// signal that names an ID already taken change nothing.
func (s arrivals) Run(tick cardinal.Tick) {
	// The link admits a Batch in every tick in which it admits a command. A tick that has Arrived
	// signals with commands and no Batch is one the journal runs again without its commands.
	lost := s.Batches.Len() == 0
	if !lost {
		s.Batches.Each(func(cardinal.Cmd[Batch]) error { return nil })
	}

	if s.Parkings.Len() > 0 {
		s.park()
	}

	if s.Buried.Len() > 0 {
		s.forget()
	}

	if s.Arrived.Len() > 0 {
		s.arrive(tick, lost)
	}
}

// park keeps Outbound, in the order the link met the Parkings: a destination can be parked again
// after it resumed.
func (s arrivals) park() {
	outbound := s.Outbound.Mut()

	for parking := range s.Parkings.All() {
		if parking.Resumed {
			outbound.Parked.Delete(parking.To)
		} else {
			outbound.Parked.Set(parking.To, Parked{Tick: parking.Tick, Seq: parking.Seq, Reason: parking.Reason})
		}
	}
}

// forget drops the debts the Buried signals name.
func (s arrivals) forget() {
	inbox := s.Inbox.Mut()

	for buried := range s.Buried.All() {
		key := markKey{sender: buried.Sender, history: buried.History}
		inbox.Owed.Delete(owedKey(key, cardinal.OutboxID{Tick: cardinal.TickNum(buried.Tick), Seq: buried.Seq}))
	}
}

// arrive raises the marks, and records a debt for every message whose command the tick lost.
func (s arrivals) arrive(tick cardinal.Tick, lost bool) {
	var (
		inbox = s.Inbox.Mut()
		key   markKey
		name  string
		mark  Mark
		dirty bool
		have  bool
	)

	// Consecutive signals from one sender, which is how a link sends them, cost one lookup and
	// one write between them.
	flush := func() {
		if dirty {
			inbox.Marks.Set(name, mark)
		}
	}

	for arrived := range s.Arrived.All() {
		if !have || arrived.Sender != key.sender || arrived.History != key.history {
			flush()

			key = markKey{sender: arrived.Sender, history: arrived.History}
			name = key.String()
			mark, _ = inbox.Marks.Get(name)
			dirty, have = false, true
		}

		id := cardinal.OutboxID{Tick: cardinal.TickNum(arrived.Tick), Seq: arrived.Seq}
		if id.Compare(mark.ID()) > 0 {
			mark, dirty = markOf(id), true
		}

		if arrived.Command && lost {
			inbox.Owed.Set(owedKey(key, id), Debt{Reason: string(DeadAborted), Tick: uint64(tick.Number)})
		}
	}

	flush()
}

// ModuleOption configures [Module].
type ModuleOption func(*moduleConfig)

type moduleConfig struct {
	stage cardinal.StageName
}

// InStage puts the module's one system in the named stage. A shard that declares stages needs
// it: every system of such a shard has a stage. Any stage will do, since the system reads only
// the host's signal and writes only the module's own singleton.
func InStage(name cardinal.StageName) ModuleOption {
	return func(cfg *moduleConfig) { cfg.stage = name }
}

// Module returns the module every shard that uses a [Link] adds to its manifest. It holds the
// record of what the shard has taken from other shards and of the dead letters it owes
// ([Inbox]), the record of the destinations the broker refuses ([Outbound]), the inputs the link
// feeds them with ([Arrived], [Batch], [Buried], [Parking]) and the system that keeps them.
// [Link.Recovered] fails on a shard without it.
func Module(opts ...ModuleOption) cardinal.ModuleDef {
	var cfg moduleConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	system := cardinal.System[arrivals]()
	if cfg.stage != "" {
		system = cardinal.Stage(cfg.stage, system)
	}

	return cardinal.Module(ModuleName,
		cardinal.Singleton[Inbox](cardinal.PerShard),
		cardinal.Singleton[Outbound](cardinal.PerShard),
		cardinal.Signal[Arrived](cardinal.External),
		cardinal.Signal[Buried](cardinal.External),
		cardinal.Signal[Parking](cardinal.External),
		cardinal.Command[Batch](cardinal.From(cardinal.Host)),
		system,
	)
}
