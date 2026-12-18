package intershard

import (
	"reflect"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/world"
)

// Wire names of the state registered by [NewState].
const (
	inboxVarName     = "isc.Inbox"
	outboundVarName  = "isc.Outbound"
	arrivedInputName = "isc.Arrived"
	buriedInputName  = "isc.Buried"
	parkingInputName = "isc.Parking"
)

// Mark is the ID of the last durable message a shard has taken from one sender.
type Mark struct {
	Epoch uint64
	Tick  uint64
	Seq   uint32
}

func markOf(id world.OutboxID) Mark {
	return Mark{Epoch: id.Epoch, Tick: uint64(id.Tick), Seq: id.Seq}
}

// ID returns the mark as an outbox ID.
func (m Mark) ID() world.OutboxID {
	return world.OutboxID{Epoch: m.Epoch, Tick: world.TickNum(m.Tick), Seq: m.Seq}
}

// Inbox is the record of what a shard has taken from other shards. It is state: it commits in
// the tick that applies a durable message and is in every snapshot. That is what makes a durable
// message delivered twice apply once.
//
// It belongs to the shard and not to the run: a reset leaves it alone, as it leaves the outboxes.
type Inbox struct {
	// Marks holds, for each sender and each life of that sender's storage, the ID of the last
	// durable message taken from it. The key is "<project>.<shard>/<history>". A sender's durable
	// messages are taken in the order it posted them, so every ID at or below the mark has been
	// taken and every ID above it has not.
	Marks map[string]Mark
	// Owed holds any dead letters the shard owes: messages whose marks moved before their dead
	// letter reached the broker. Each stays until a tick admits [Buried] for it, which the link
	// does only once the broker has the dead letter. The key is the message's broker ID,
	// "<project>.<shard>/<history>/<epoch>/<tick>/<seq>".
	Owed map[string]Debt
}

// Debt is a dead letter a shard owes for a message it took.
type Debt struct {
	// Reason is the dead letter's [DeadReason].
	Reason string
	// Tick is the tick of this shard that took the message.
	Tick uint64
}

// Arrived is the input a [Link] admits for every durable message it takes from another shard,
// in the same tick as the message's command or input: the message with this ID from this sender
// is taken now. Only the host can send it.
type Arrived struct {
	// Sender is the address of the shard that posted the message, "<project>.<shard>".
	Sender string
	// History names the life of the sender's storage that the ID belongs to.
	History uint64
	// Epoch, Tick and Seq are the message's outbox ID.
	Epoch uint64
	Tick  uint64
	Seq   uint32
	// Command is set when the message's command or input is an input of the same tick. It is not
	// set for a message the link has already dead-lettered (including poisoned messages), which
	// moves the mark alone.
	Command bool
}

// Outbound is the record of the destinations a [Link] has stopped publishing to because the
// broker refuses their oldest durable message for good: a message larger than the broker takes,
// for one. It is state, per shard like [Inbox], so the refusal outlives the process that met it
// and is in every snapshot. The messages stay in the outbox, in order: nothing behind the refused
// one goes before it. An operator resolves it with [Link.Retry], once the broker takes the
// message, or [Link.Drop].
type Outbound struct {
	// Parked holds, for each parked destination's address, the message the broker refused.
	Parked map[string]Parked
}

// Parked is a message the broker refused for good, and what it said.
type Parked struct {
	// Epoch, Tick and Seq are the message's outbox ID.
	Epoch uint64
	Tick  uint64
	Seq   uint32
	// Reason is the broker's answer.
	Reason string
}

// ID returns the refused message's outbox ID.
func (p Parked) ID() world.OutboxID {
	return world.OutboxID{Epoch: p.Epoch, Tick: world.TickNum(p.Tick), Seq: p.Seq}
}

// Parking is the input a [Link] admits when it parks a destination, and when a parked
// destination flows again. Only the host can send it.
type Parking struct {
	// To is the destination's address.
	To string
	// Epoch, Tick, Seq and Reason are those of [Parked]. They are zero when Resumed is set.
	Epoch  uint64
	Tick   uint64
	Seq    uint32
	Reason string
	// Resumed says that the destination's messages flow again, and the record goes.
	Resumed bool
}

// Buried is the input a [Link] admits once the broker has accepted the dead letter of a message
// that [Inbox] says is owed: [State.Process] then forgets the debt. Only the host can send it.
type Buried struct {
	// Sender, History, Epoch, Tick and Seq name the message as [Arrived] does.
	Sender  string
	History uint64
	Epoch   uint64
	Tick    uint64
	Seq     uint32
}

// State holds the stores and inputs registered by [NewState]. Game code calls [State.Process]
// once per tick inside Update(ctx) to apply inter-shard bookkeeping inputs to [Inbox] and
// [Outbound].
type State struct {
	Inbox    world.Var[Inbox]
	Outbound world.Var[Outbound]
	arrived  world.Input[Arrived]
	buried   world.Input[Buried]
	parkings world.Input[Parking]
}

// NewState registers the per-world vars and host inputs a [Link] needs on reg:
//
//   - "isc.Inbox" ([Inbox], [world.PerWorld])
//   - "isc.Outbound" ([Outbound], [world.PerWorld])
//   - "isc.Arrived" ([Arrived], from host)
//   - "isc.Buried" ([Buried], from host)
//   - "isc.Parking" ([Parking], from host)
//
// [Link.Recovered] fails with [ErrNoState] on a shard that did not call NewState.
func NewState(reg *world.Registry) *State {
	return &State{
		Inbox:    world.NewVar[Inbox](reg, inboxVarName, world.PerWorld),
		Outbound: world.NewVar[Outbound](reg, outboundVarName, world.PerWorld),
		arrived:  world.NewInput[Arrived](reg, arrivedInputName),
		buried:   world.NewInput[Buried](reg, buriedInputName),
		parkings: world.NewInput[Parking](reg, parkingInputName),
	}
}

// Process applies this tick's [Parking], [Buried], and [Arrived] inputs to [Outbound] and
// [Inbox]. Marks only ever rise, so the order Arrived inputs arrive in and an input naming an ID
// already taken change nothing. Call Process once per tick in Update(ctx).
func (s *State) Process(ctx *world.Context) {
	s.processParkings(ctx)
	s.processBuried(ctx)
	s.processArrived(ctx)
}

func (s *State) processParkings(ctx *world.Context) {
	var outbound *Outbound

	for in := range s.parkings.All(ctx) {
		if outbound == nil {
			outbound = s.Outbound.Mut()
		}

		p := in.Body
		if p.Resumed {
			delete(outbound.Parked, p.To)

			continue
		}

		if outbound.Parked == nil {
			outbound.Parked = make(map[string]Parked)
		}

		outbound.Parked[p.To] = Parked{Epoch: p.Epoch, Tick: p.Tick, Seq: p.Seq, Reason: p.Reason}
	}
}

func (s *State) processBuried(ctx *world.Context) {
	var inbox *Inbox

	for in := range s.buried.All(ctx) {
		if inbox == nil {
			inbox = s.Inbox.Mut()
		}

		b := in.Body
		key := markKey{sender: b.Sender, history: b.History}
		id := world.OutboxID{Epoch: b.Epoch, Tick: world.TickNum(b.Tick), Seq: b.Seq}
		delete(inbox.Owed, owedKey(key, id))
	}
}

func (s *State) processArrived(ctx *world.Context) {
	var (
		inbox *Inbox
		key   markKey
		name  string
		mark  Mark
		dirty bool
		have  bool
	)

	// Consecutive inputs from one sender, which is how a link sends them, cost one lookup and one
	// write between them.
	flush := func() {
		if dirty {
			if inbox.Marks == nil {
				inbox.Marks = make(map[string]Mark)
			}

			inbox.Marks[name] = mark
		}
	}

	for in := range s.arrived.All(ctx) {
		if inbox == nil {
			inbox = s.Inbox.Mut()
		}

		a := in.Body
		if !have || a.Sender != key.sender || a.History != key.history {
			flush()

			key = markKey{sender: a.Sender, history: a.History}
			name = key.String()
			mark = inbox.Marks[name]
			dirty, have = false, true
		}

		id := world.OutboxID{Epoch: a.Epoch, Tick: world.TickNum(a.Tick), Seq: a.Seq}
		if id.Compare(mark.ID()) > 0 {
			mark, dirty = markOf(id), true
		}
	}

	flush()
}

const (
	stateInbox uint8 = 1 << iota
	stateOutbound
	stateArrived
	stateBuried
	stateParking
	stateAll = stateInbox | stateOutbound | stateArrived | stateBuried | stateParking
)

// HasState reports whether schema contains every var and input registered by [NewState].
func HasState(schema []world.SchemaEntry) bool {
	var seen uint8

	for i := range schema {
		seen |= stateBit(&schema[i])
	}

	return seen == stateAll
}

func stateBit(e *world.SchemaEntry) uint8 {
	switch e.Name {
	case inboxVarName:
		if e.Kind == world.KindVar && e.Type == reflect.TypeFor[Inbox]() && e.PerWorld {
			return stateInbox
		}
	case outboundVarName:
		if e.Kind == world.KindVar && e.Type == reflect.TypeFor[Outbound]() && e.PerWorld {
			return stateOutbound
		}
	case arrivedInputName:
		if e.Kind == world.KindInput && e.Type == reflect.TypeFor[Arrived]() && e.Senders&world.Host != 0 {
			return stateArrived
		}
	case buriedInputName:
		if e.Kind == world.KindInput && e.Type == reflect.TypeFor[Buried]() && e.Senders&world.Host != 0 {
			return stateBuried
		}
	case parkingInputName:
		if e.Kind == world.KindInput && e.Type == reflect.TypeFor[Parking]() && e.Senders&world.Host != 0 {
			return stateParking
		}
	}

	return 0
}

// markKey names one sender in one life of its storage.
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
func owedKey(key markKey, id world.OutboxID) string {
	return key.String() + "/" + id.String()
}

// parseOwedKey reads a key of Inbox.Owed ("<sender>/<history>/<epoch>/<tick>/<seq>").
func parseOwedKey(s string) (markKey, world.OutboxID, bool) {
	seqAt := strings.LastIndexByte(s, '/')
	if seqAt <= 0 {
		return markKey{}, world.OutboxID{}, false
	}

	tickAt := strings.LastIndexByte(s[:seqAt], '/')
	if tickAt <= 0 {
		return markKey{}, world.OutboxID{}, false
	}

	epochAt := strings.LastIndexByte(s[:tickAt], '/')
	if epochAt <= 0 {
		return markKey{}, world.OutboxID{}, false
	}

	id, err := world.ParseOutboxID(s[epochAt+1:])
	if err != nil {
		return markKey{}, world.OutboxID{}, false
	}

	key, ok := parseMarkKey(s[:epochAt])

	return key, id, ok
}
