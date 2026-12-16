package world

import (
	"fmt"
	"reflect"
	"slices"
)

// Command declares an inbound message. Exactly one system must hold Cmds[T] for it. It takes
// From; the default is Players.
func Command[T any](opts ...Option) Part {
	return commandPart[T]{opts: slices.Clone(opts)}
}

type commandPart[T any] struct {
	opts []Option
}

func (commandPart[T]) part() {}

func (p commandPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, _, err := declare[T](b, module, KindCommand, p.opts)
	if err != nil {
		return err
	}

	q := &cmdQueue[T]{entry: entry}
	b.world.cmds = append(b.world.cmds, q)
	b.world.cmdsByType[entry.Type] = q
	b.world.inputs[entry.Type] = q
	b.world.inputs[reflect.PointerTo(entry.Type)] = q

	return nil
}

// Cmd is one inbound command with its verified sender.
type Cmd[T any] struct {
	Sender Identity
	Body   T
}

// Cmds is this tick's batch of one command type. Exactly one system holds Cmds[T] for each
// command type.
type Cmds[T any] struct {
	queue *cmdQueue[T]
	ctx   *systemCtx
}

// Each runs f once per command, in arrival order, each inside its own savepoint.
//
// If f returns an error, everything the system did during that call is undone: table and
// singleton writes, spawns and destroys, signals sent, events emitted and urgent marks. That
// includes writes made through a pointer the system took from Mut earlier, before Each or in an
// earlier command. A derived resource the call built is invalidated, since it was built from
// those writes. The error becomes the command's reply: an error from Reject is shown to the
// client, any other is reported to it as an internal error.
//
// Inside f, write a row with Get and Set, or with Update. A pointer taken from Mut is saved again by
// the savepoint of every later command, so a batch that takes Mut on a new row in each command
// costs the square of its length (see the package documentation, Writing rows).
//
// A command the system never passes to f is replied to with ErrUnhandled. Each panics if called
// from inside f or from inside an Update callback. A panic in f is not a rejection: it aborts the
// tick.
func (c Cmds[T]) Each(f func(Cmd[T]) error) {
	world := c.ctx.world

	if world.tx.inEach {
		panic("world: Cmds.Each called inside Cmds.Each")
	}

	if world.tx.updating > 0 {
		panic("world: Cmds.Each called inside Write.Update")
	}

	world.tx.inEach = true

	for i := range c.queue.items {
		item := &c.queue.items[i]
		if item.done {
			continue
		}

		world.openSavepoint(c.ctx)

		err := f(item.cmd)
		if err != nil {
			world.rollbackSavepoint(c.ctx)
			world.replyError(&world.replies[item.reply], err)
		} else {
			world.closeSavepoint(c.ctx)
		}

		item.done = true
	}

	world.tx.inEach = false
}

// Len returns how many commands of type T arrived this tick.
func (c Cmds[T]) Len() int {
	return len(c.queue.items)
}

func (Cmds[T]) bindField(b *systemBinder, field reflect.Value) error {
	goType := reflect.TypeFor[T]()

	raw, ok := b.world.cmdsByType[goType]
	if !ok {
		return fmt.Errorf("%w: command %s", ErrUndeclaredType, goType.String())
	}

	q, ok := raw.(*cmdQueue[T])
	if !ok {
		return fmt.Errorf("%w: command %s type mismatch", ErrInvalidType, goType.String())
	}

	if b.init {
		return fmt.Errorf("%w: an Init system cannot hold Cmds[%s]", ErrInvalidSystem, goType.String())
	}

	if q.handled {
		return fmt.Errorf("%w: %s", ErrDuplicateCommandHandler, q.entry.Name)
	}

	q.handled = true
	b.access.addCmd(q.entry)
	b.ctx.hasCmds = true
	field.Set(reflect.ValueOf(Cmds[T]{queue: q, ctx: b.ctx}))

	return nil
}

// anyCmdQueue is a command queue whose type the caller does not know.
type anyCmdQueue interface {
	inputTarget
	schema() *SchemaEntry
	hasHandler() bool
	// finish replies ErrUnhandled to every command its system did not reach, and empties the queue.
	finish(replies []Reply)
	reset()
}

type queuedCmd[T any] struct {
	cmd   Cmd[T]
	reply int
	done  bool
}

// cmdQueue holds one tick's commands of one type, in arrival order.
type cmdQueue[T any] struct {
	entry   *SchemaEntry
	items   []queuedCmd[T]
	handled bool
}

func (q *cmdQueue[T]) schema() *SchemaEntry { return q.entry }
func (q *cmdQueue[T]) senders() Senders     { return q.entry.From }
func (q *cmdQueue[T]) hasHandler() bool     { return q.handled }

func (q *cmdQueue[T]) admit(sender Identity, body any, reply int) bool {
	v, ok := inputBody[T](body)
	if ok {
		q.items = append(q.items, queuedCmd[T]{cmd: Cmd[T]{Sender: sender, Body: v}, reply: reply})
	}

	return ok
}

func (q *cmdQueue[T]) finish(replies []Reply) {
	for i := range q.items {
		if !q.items[i].done {
			refuse(&replies[q.items[i].reply], CodeUnhandled, "command was not handled", ErrUnhandled)
		}
	}

	q.reset()
}

func (q *cmdQueue[T]) reset() {
	clear(q.items)
	q.items = q.items[:0]
}
