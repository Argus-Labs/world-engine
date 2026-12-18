package world

import (
	"iter"
	"log/slog"
	"reflect"
)

// Command is a player-originated inbound message type. Create one with [NewCommand] inside a
// [Factory]. Any part of the game may read a tick's commands with All, as often as it likes.
//
// A command's reply is decided by its first verdict: Reject or Fail. A command that a typed All
// visited and nobody rejected or failed is accepted ([CodeOK]); one that no typed All visited is
// replied to with [CodeUnhandled], even if [Context.ForEachPlayerCommand] saw it. Validate before
// mutating: a verdict undoes nothing.
type Command[T any] struct {
	q *cmdQueue[T]
}

// NewCommand registers a command of T under the wire name name. It takes From; the default is
// Players.
func NewCommand[T any](reg *Registry, name string, opts ...Option) Command[T] {
	entry := register[T](reg, name, KindCommand, opts)
	w := reg.w
	q := &cmdQueue[T]{entry: entry}

	if w.byName[name] == entry {
		w.cmds = append(w.cmds, q)
		w.inputs[entry.Type] = q
		w.inputs[reflect.PointerTo(entry.Type)] = q
	}

	return Command[T]{q: q}
}

// All yields this tick's commands of type T that have no verdict yet, in arrival order, and marks
// each one visited.
func (c Command[T]) All(ctx *Context) iter.Seq[Cmd[T]] {
	q := c.q
	w := ctx.w

	return func(yield func(Cmd[T]) bool) {
		for i := range q.items {
			item := &q.items[i]

			slot := &w.cmdSlots[item.slot]
			if slot.decided {
				continue
			}

			slot.visited = true

			if !yield(Cmd[T]{Sender: slot.sender, Body: item.body, w: w, slot: item.slot}) {
				return
			}
		}
	}
}

// Cmd is one inbound command with its verified sender.
type Cmd[T any] struct {
	Sender Identity
	Body   T

	w    *World
	slot int32
}

// Reject refuses the command with a message the sender is shown ([CodeRejected]), unless it
// already has a verdict.
func (c Cmd[T]) Reject(msg string) {
	c.w.reject(c.slot, msg)
}

// Fail refuses the command because of an internal error. The error is logged and kept in the
// reply for the host; the sender is told only [CodeInternal], with no message. It does nothing if
// the command already has a verdict.
func (c Cmd[T]) Fail(err error) {
	c.w.fail(c.slot, err)
}

// RawCmd is one player command of any type, as [Context.ForEachPlayerCommand] hands it out.
type RawCmd struct {
	Sender Identity

	w    *World
	slot int32
}

// TypeName returns the command's wire name.
func (c RawCmd) TypeName() string {
	return c.w.cmdSlots[c.slot].entry.Name
}

// Entry returns the command type's schema entry.
func (c RawCmd) Entry() *SchemaEntry {
	return c.w.cmdSlots[c.slot].entry
}

// Reject refuses the command as [Cmd.Reject] does.
func (c RawCmd) Reject(msg string) {
	c.w.reject(c.slot, msg)
}

// Fail refuses the command as [Cmd.Fail] does.
func (c RawCmd) Fail(err error) {
	c.w.fail(c.slot, err)
}

// cmdSlot is the state of one command a tick admitted.
type cmdSlot struct {
	entry  *SchemaEntry
	sender Identity
	reply  int
	// player is set for a command from a player identity.
	player bool
	// visited is set once a typed All yielded the command, decided once it has a verdict.
	visited, decided bool
}

func (w *World) reject(slot int32, msg string) {
	s := &w.cmdSlots[slot]
	if s.decided {
		return
	}

	s.decided = true
	refuse(&w.replies[s.reply], CodeRejected, msg, Reject(msg))
}

func (w *World) fail(slot int32, err error) {
	s := &w.cmdSlots[slot]
	if s.decided {
		return
	}

	s.decided = true
	refuse(&w.replies[s.reply], CodeInternal, "", err)
	w.log.Error("world: command failed", slog.String("command", s.entry.Name),
		slog.String("sender", string(s.sender)), slog.Any("error", err))
}

// ForEachPlayerCommand calls fn for each of this tick's commands from a player that has no verdict
// yet, of every type, in arrival order. It is for checks that apply to every player command, such
// as a roster gate: fn may Reject or Fail a command, and that verdict is final. It does not mark a
// command visited, and never sees an [Input] or a command from a host or a shard.
func (c *Context) ForEachPlayerCommand(fn func(cmd RawCmd)) {
	w := c.w

	for i := range w.cmdSlots {
		slot := &w.cmdSlots[i]
		if slot.player && !slot.decided {
			fn(RawCmd{Sender: slot.sender, w: w, slot: int32(i)})
		}
	}
}

// finishCommands replies [CodeUnhandled] to every command no typed All visited and that has no
// verdict, and empties the queues.
func (w *World) finishCommands() {
	for i := range w.cmdSlots {
		if slot := &w.cmdSlots[i]; !slot.decided && !slot.visited {
			refuse(&w.replies[slot.reply], CodeUnhandled, "command was not handled", ErrUnhandled)
		}
	}

	clear(w.cmdSlots)
	w.cmdSlots = w.cmdSlots[:0]

	for _, q := range w.cmds {
		q.clearItems()
	}

	for _, q := range w.inputQueues {
		q.clearItems()
	}
}

type queuedCmd[T any] struct {
	body T
	slot int32
}

// cmdQueue holds one tick's commands of one type, in arrival order.
type cmdQueue[T any] struct {
	entry *SchemaEntry
	items []queuedCmd[T]
}

func (q *cmdQueue[T]) senders() Senders { return q.entry.Senders }

func (q *cmdQueue[T]) admit(w *World, sender Identity, body any, reply int) bool {
	v, ok := inputBody[T](body)
	if !ok {
		return false
	}

	slot := int32(len(w.cmdSlots)) //nolint:gosec // G115: fewer than 2^31 inputs.
	w.cmdSlots = append(w.cmdSlots, cmdSlot{
		entry: q.entry, sender: sender, reply: reply, player: sender.kind() == Players,
	})
	q.items = append(q.items, queuedCmd[T]{body: v, slot: slot})

	return true
}

func (q *cmdQueue[T]) clearItems() {
	clear(q.items)
	q.items = q.items[:0]
}
