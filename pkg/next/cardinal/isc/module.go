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

// arrivals raises the marks of Inbox to the IDs the tick's Arrived signals name.
type arrivals struct {
	Arrived cardinal.Recv[Arrived]
	Inbox   cardinal.WriteSingleton[Inbox]
}

// Run implements the system. A mark is only ever raised, so the order the signals come in and a
// signal that names an ID already taken change nothing.
func (s arrivals) Run(cardinal.Tick) {
	if s.Arrived.Len() == 0 {
		return
	}

	var (
		inbox *Inbox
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
		if inbox == nil {
			inbox = s.Inbox.Mut()
		}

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
// record of what the shard has taken from other shards ([Inbox]), the signal the link feeds it
// with ([Arrived]) and the system that keeps it. [Link.Recovered] fails on a shard without it.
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
		cardinal.Signal[Arrived](cardinal.External),
		system,
	)
}
