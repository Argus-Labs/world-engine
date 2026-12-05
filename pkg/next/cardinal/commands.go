package cardinal

import (
	"fmt"
	"reflect"
)

// Cmd is one inbound command with its verified sender identity.
type Cmd[T any] struct {
	Sender Identity
	Body   T
}

// CommandResult holds the reply error for one enqueued command once its tick finishes.
type CommandResult struct {
	err  error
	done bool
}

// Err returns the rejection or failure error for the command, or nil if it succeeded.
func (r *CommandResult) Err() error {
	if r == nil {
		return nil
	}

	return r.err
}

// Done reports whether the command's tick has finished.
func (r *CommandResult) Done() bool {
	if r == nil {
		return false
	}

	return r.done
}

type queuedCmd[T any] struct {
	cmd    Cmd[T]
	result *CommandResult
}

type anyCmdQueue interface {
	name() string
	elemType() reflect.Type
	enqueueRaw(sender Identity, body any) (*CommandResult, error)
	swapForTick()
	commitTick()
	rollbackTick(err error)
}

type cmdQueue[T any] struct {
	wireName string
	goType   reflect.Type
	pending  []queuedCmd[T]
	active   []queuedCmd[T]
	handled  bool
}

func newCmdQueue[T any](wireName string) *cmdQueue[T] {
	return &cmdQueue[T]{
		wireName: wireName,
		goType:   reflect.TypeFor[T](),
		pending:  make([]queuedCmd[T], 0, 16),
		active:   make([]queuedCmd[T], 0, 16),
	}
}

func (q *cmdQueue[T]) name() string           { return q.wireName }
func (q *cmdQueue[T]) elemType() reflect.Type { return q.goType }

func (q *cmdQueue[T]) enqueue(sender Identity, body T) *CommandResult {
	res := &CommandResult{}
	q.pending = append(q.pending, queuedCmd[T]{
		cmd:    Cmd[T]{Sender: sender, Body: body},
		result: res,
	})

	return res
}

func (q *cmdQueue[T]) enqueueRaw(sender Identity, body any) (*CommandResult, error) {
	typed, ok := body.(T)
	if !ok {
		return nil, fmt.Errorf("%w: expected %s, got %T", ErrInvalidType, q.wireName, body)
	}

	return q.enqueue(sender, typed), nil
}

func (q *cmdQueue[T]) swapForTick() {
	q.active = append(q.active[:0], q.pending...)
	q.pending = q.pending[:0]
}

func (q *cmdQueue[T]) commitTick() {
	for _, entry := range q.active {
		entry.result.done = true
	}

	q.active = q.active[:0]
}

func (q *cmdQueue[T]) rollbackTick(err error) {
	for _, entry := range q.active {
		entry.result.err = err
		entry.result.done = true
	}

	q.active = q.active[:0]
}

// Cmds is this tick's batch of one command type.
type Cmds[T any] struct {
	queue *cmdQueue[T]
	ctx   *systemExecCtx
}

// Each runs f once per command inside a savepoint. If f returns a non-nil error,
// all table writes, singleton writes, spawns, destroys, signals, and events performed
// by f are rolled back, and the error becomes the command's reply.
func (c Cmds[T]) Each(f func(Cmd[T]) error) {
	for i := range c.queue.active {
		entry := &c.queue.active[i]

		c.ctx.beginSavepoint()

		err := f(entry.cmd)
		if err != nil {
			c.ctx.rollbackSavepoint()

			entry.result.err = err
		}
	}
}

// Len returns how many commands of type T are in the current tick's batch.
func (c Cmds[T]) Len() int {
	return len(c.queue.active)
}

func (Cmds[T]) bindField(b *systemBinder, field reflect.Value) error {
	goType := reflect.TypeFor[T]()

	raw, ok := b.shard.cmdsByType[goType]
	if !ok {
		return fmt.Errorf("%w: command %s", ErrUndeclaredType, goType.String())
	}

	q, ok := raw.(*cmdQueue[T])
	if !ok {
		return fmt.Errorf("%w: command %s type mismatch", ErrInvalidType, goType.String())
	}

	if q.handled {
		return fmt.Errorf("%w: %s", ErrDuplicateCommandHandler, q.wireName)
	}

	q.handled = true

	b.access.addWrite(resourceKey{kind: resCommand, typ: goType})
	field.Set(reflect.ValueOf(Cmds[T]{queue: q, ctx: b.ctx}))

	return nil
}
