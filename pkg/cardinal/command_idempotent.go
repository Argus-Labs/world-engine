package cardinal

import (
	"maps"
	"reflect"
	"slices"
	"time"

	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/rotisserie/eris"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Idempotent makes a command retry-safe. Embed it by value in a command struct (RegisterCommand
// panics on a pointer) and have the client set a nonzero CommandID. Cardinal judges each nonzero
// CommandID once per player and command type, and remembers the verdict for 30 s of the tick's
// server time, at most 256 IDs per player, oldest dropped first. A repeat never reaches a handler:
// a repeat of an admitted command is dropped, and a repeat of a rejected one is rejected again, so a
// client may send the same payload again until it hears back. 0 means no ID: every copy is judged.
// Commands from other shards are not deduplicated.
//
// A client must not reuse an ID for a different command of the same type within those 30 s: the
// second command would be dropped as a repeat. Every device and session of one player shares the
// player's IDs, so derive IDs from something no other device or reconnect repeats, such as a random
// 64-bit value, rather than a counter that restarts from 1.
//
// The memory is saved in snapshots with the world state it was judged against, so after a restore,
// restart or reset a retry within those 30 s is judged as that state calls for: it runs if the
// rewind rolled its command back, and is dropped if the state still holds its effect. The 30 s
// run on the tick's clock, so a restart that takes longer forgets the ID like any late retry.
type Idempotent struct {
	CommandID uint64
}

func (i Idempotent) idempotentID() uint64 { return i.CommandID }

// idempotentCommand is implemented by every command type that embeds Idempotent.
type idempotentCommand interface {
	idempotentID() uint64
}

// checkIdempotentByValue reports an error unless t embeds Idempotent by value at every level. A
// pointer on the way would decode as nil from a payload with no CommandID, and reading the ID through
// it would crash the tick.
func checkIdempotentByValue(t reflect.Type) error {
	if t.Kind() != reflect.Struct {
		return eris.Errorf("%v is not a struct; embed Idempotent by value in a struct command", t)
	}

	field, ok := t.FieldByName("Idempotent")
	if !ok {
		return eris.Errorf("%v does not embed Idempotent; embed Idempotent by value", t)
	}

	for i := range field.Index {
		f := t.FieldByIndex(field.Index[:i+1])
		if f.Type.Kind() == reflect.Pointer {
			return eris.Errorf(
				"%v reaches Idempotent through the pointer field %s; embed Idempotent by value so a payload "+
					"without CommandID decodes as ID 0", t, f.Name)
		}
	}

	return nil
}

// How long, in the tick's server time, and how many per player, judged command IDs are
// remembered. A client that retries a command for longer than this may have it applied twice.
const (
	commandMemoryAge       = 30 * time.Second
	commandMemoryPerPlayer = 256
)

// judgedCommand is the verdict on one command ID of one command type, "" if it was admitted.
type judgedCommand struct {
	command string // The command's wire name
	id      uint64
	at      time.Time // The timestamp of the tick that judged it
	verdict Reason
}

// commandMemory holds, per player, the judged command IDs oldest first. It lives on the World and is
// saved in snapshots. A player with nothing remembered has no entry.
type commandMemory map[PlayerID][]judgedCommand

// recall returns the verdict a player's command ID of the named command got, if it is remembered.
// ID 0 never is.
func (m commandMemory) recall(player PlayerID, command string, id uint64) (Reason, bool) {
	if id == 0 {
		return "", false
	}

	for _, c := range m[player] {
		if c.id == id && c.command == command {
			return c.verdict, true
		}
	}

	return "", false
}

// remember records a verdict, dropping the player's oldest past commandMemoryPerPlayer.
func (m commandMemory) remember(player PlayerID, c judgedCommand) {
	if c.id == 0 {
		return
	}

	m[player] = append(m[player], c)
	if over := len(m[player]) - commandMemoryPerPlayer; over > 0 {
		m[player] = slices.Delete(m[player], 0, over)
	}
}

// forget drops every verdict commandMemoryAge old or older at now, and every player left empty.
func (m commandMemory) forget(now time.Time) {
	for player, judged := range m {
		young := slices.IndexFunc(judged, func(c judgedCommand) bool { return now.Sub(c.at) < commandMemoryAge })
		switch young {
		case -1:
			delete(m, player)
		case 0:
		default:
			m[player] = slices.Delete(judged, 0, young)
		}
	}
}

// toProto returns the memory in snapshot order: players ascending, each player's verdicts oldest
// first. An empty memory is nil, so it adds nothing to a snapshot.
func (m commandMemory) toProto() []*cardinalv1.CommandVerdict {
	if len(m) == 0 {
		return nil
	}

	n := 0
	for _, judged := range m {
		n += len(judged)
	}

	verdicts := make([]*cardinalv1.CommandVerdict, 0, n)

	for _, player := range slices.Sorted(maps.Keys(m)) {
		for _, c := range m[player] {
			verdicts = append(verdicts, &cardinalv1.CommandVerdict{
				PlayerId:  player,
				Command:   c.command,
				CommandId: c.id,
				JudgedAt:  timestamppb.New(c.at),
				Reason:    string(c.verdict),
			})
		}
	}

	return verdicts
}

// commandMemoryFromProto rebuilds the memory a snapshot saved, keeping each player's newest
// commandMemoryPerPlayer verdicts.
func commandMemoryFromProto(verdicts []*cardinalv1.CommandVerdict) commandMemory {
	m := commandMemory{}
	for _, v := range verdicts {
		m.remember(v.GetPlayerId(), judgedCommand{
			command: v.GetCommand(),
			id:      v.GetCommandId(),
			at:      v.GetJudgedAt().AsTime(),
			verdict: Reason(v.GetReason()),
		})
	}

	return m
}
