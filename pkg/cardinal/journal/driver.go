package journal

import (
	"context"
	"errors"
	"fmt"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
)

// internalMessage is what the sender of a command is told when the command was dropped from a
// retried tick. It is the message the core gives for CodeInternal, which the core does not export.
const internalMessage = "internal error"

// DivergenceError reports a replay that did not reproduce the run the log records.
type DivergenceError struct {
	// Tick is the first tick whose outcome differs: every tick before it reproduced.
	Tick cardinal.TickNum
	// Want and Got are the digest the log records after the tick and the one the replay reached.
	// Both are zero when the difference is not one of state: a reset, an abort, or the reply to a
	// durable command, which the tick's commit record holds.
	Want uint64
	Got  uint64
	// Reason says what differed.
	Reason string
	// Abort is the tick's *cardinal.AbortError when the replayed tick aborted and the logged one
	// did not.
	Abort error
}

// Error implements error.
func (e *DivergenceError) Error() string {
	if e.Abort != nil {
		return fmt.Sprintf("journal: replay diverged at tick %d: %s: %v", e.Tick, e.Reason, e.Abort)
	}

	if e.Want != e.Got {
		return fmt.Sprintf(
			"journal: replay diverged at tick %d: %s: digest %016x, the log has %016x",
			e.Tick, e.Reason, e.Got, e.Want,
		)
	}

	return fmt.Sprintf("journal: replay diverged at tick %d: %s", e.Tick, e.Reason)
}

// Unwrap returns the abort that caused the divergence, if one did.
func (e *DivergenceError) Unwrap() error {
	return e.Abort
}

// HaltError is the error a Driver returns when a tick aborted twice and the shard stopped. It
// matches cardinal.ErrShardHalted and wraps the second abort.
type HaltError struct {
	// Tick is the tick that could not run. The shard is at the tick before it.
	Tick cardinal.TickNum
	// Cause is the *cardinal.AbortError of the second attempt.
	Cause error
	// Durable is nil when the poison inputs and the last committed state are known to be in
	// storage, and otherwise why they may not be.
	Durable error
}

// Error implements error.
func (e *HaltError) Error() string {
	if e.Durable != nil {
		return fmt.Sprintf("journal: shard halted at tick %d: %v (and the halt may not be durable: %v)",
			e.Tick, e.Cause, e.Durable)
	}

	return fmt.Sprintf("journal: shard halted at tick %d: %v", e.Tick, e.Cause)
}

// Unwrap makes [errors.Is] match cardinal.ErrShardHalted and the abort.
func (e *HaltError) Unwrap() []error {
	return []error{cardinal.ErrShardHalted, e.Cause}
}

// known is what the log already says about a tick when the engine runs it.
type known struct {
	// aborts is how many attempts at the tick the log says aborted.
	aborts int
	// reset is set when the log says the tick committed a reset.
	reset bool
	// marks is how many on-demand snapshots the log says were taken after the tick.
	marks int
	// closed is set when the log holds everything about the tick: the engine reproduces it and
	// writes nothing. It is false for a live tick, and for the last tick of a log being recovered
	// when the crash cut its outcome off: when the log has the tick's record and not its commit
	// record.
	closed bool
	// open is set, with closed, for the last record of a log a Replay reads when nothing after
	// the record says how its tick ended: the process was running the tick, or died in it. The
	// log is silent about such a tick, so an abort of it, or a reset, contradicts nothing.
	open bool
	// every is the snapshot interval the tick ran under.
	every uint64
}

// engine is the one implementation of what happens around a tick. The driver runs live ticks
// through it, and Recover and Replay run logged ones: the same code decides when the shard's
// resources are invalidated, which inputs a retry keeps and what a snapshot tick is, so the live
// run and a replay cannot drift apart.
//
// What differs is only who knows the outcome. Live, the engine runs an attempt and learns whether
// it aborted. Replaying, the log has said so already, and the engine does not run an attempt the
// log says aborted: it invalidates the shard's resources, which is all the abort left behind. A
// replay therefore does not depend on the panic happening again.
type engine struct {
	shard *cardinal.Shard
	types *inputTable
	// j is where a live tick's markers and snapshots go. It is nil in a Replay, which only reads.
	j *Journal

	retry   []cardinal.Input
	kept    []int
	replies []cardinal.Reply

	// skip turns off one of the invalidations a replay owes history. Tests set it to show that
	// each one matters.
	skip skipInvalidation
}

type skipInvalidation uint8

const (
	skipSnapshotTick skipInvalidation = 1 << iota
	skipAbort
	skipMark
)

func (e *engine) invalidate(why skipInvalidation) {
	if e.skip&why == 0 {
		e.shard.InvalidateResources()
	}
}

// run runs the next tick of the shard on inputs. It reports whether the tick committed: a tick
// the log says aborted twice does not, and is not an error.
func (e *engine) run(inputs []cardinal.Input, k known) (cardinal.TickResult, bool, error) {
	tick := e.shard.TickNum() + 1

	// First attempt: every input.
	if k.aborts == 0 {
		res, err := e.shard.Tick(cardinal.TickInput{Inputs: inputs})
		if err == nil {
			return e.commit(res, k, inputs)
		}

		if err = e.aborted(tick, err, k); err != nil {
			return cardinal.TickResult{}, false, err
		}
	} else {
		e.invalidate(skipAbort)
	}

	// Second attempt: the commands are taken out and answered here. The signals stay, because
	// they are not requests that can be refused: a disconnect that was dropped would never be
	// seen again. So do the acknowledgements of outbox messages, for the same reason: the host
	// has delivered the message, and does not acknowledge it twice.
	retry := e.strip(inputs)

	if k.aborts >= 2 {
		e.invalidate(skipAbort)

		return cardinal.TickResult{}, false, nil
	}

	res, cause := e.shard.Tick(cardinal.TickInput{Inputs: retry})
	if cause == nil {
		res.Replies = e.merge(res.Replies)

		return e.commit(res, k, inputs)
	}

	if err := e.aborted(tick, cause, k); err != nil {
		return cardinal.TickResult{}, false, err
	}

	return cardinal.TickResult{}, false, e.halt(tick, cause)
}

// aborted handles an attempt that panicked. The core has rolled the tick back and invalidated the
// shard's resources. It returns nil when the abort is now part of the log.
func (e *engine) aborted(tick cardinal.TickNum, err error, k known) error {
	if !errors.Is(err, cardinal.ErrTickAborted) {
		return err
	}

	if k.open {
		return fmt.Errorf("%w: tick %d: %w", ErrOpenTail, tick, err)
	}

	if k.closed {
		return &DivergenceError{Tick: tick, Reason: "the tick aborted, and the log says it committed", Abort: err}
	}

	if e.j.opts.OnAbort != nil {
		e.j.opts.OnAbort(tick, err)
	}

	return e.j.mark(kindAbort, tick, e.shard.Digest())
}

// strip returns inputs without the commands, and prepares the reply of every input: an internal
// error for each command, and for each input that stays, the place its reply will come from.
// What stays is everything that is not a command: a signal, an acknowledgement of an outbox
// message, and a body the shard refuses, which it refuses again.
func (e *engine) strip(inputs []cardinal.Input) []cardinal.Input {
	e.retry, e.kept, e.replies = e.retry[:0], e.kept[:0], e.replies[:0]

	for i := range inputs {
		in := &inputs[i]

		if !e.types.isCommand(in.Body) {
			e.retry = append(e.retry, *in)
			e.kept = append(e.kept, i)
			e.replies = append(e.replies, cardinal.Reply{})

			continue
		}

		e.replies = append(e.replies, cardinal.Reply{
			Seq: in.Seq, Sender: in.Sender, Code: cardinal.CodeInternal, Message: internalMessage,
			Err: cardinal.ErrTickAborted,
		})
	}

	return e.retry
}

// merge puts the retried tick's replies back among the replies of the commands that were taken
// out, in input order.
func (e *engine) merge(replies []cardinal.Reply) []cardinal.Reply {
	for i, at := range e.kept {
		e.replies[at] = replies[i]
	}

	return e.replies
}

// commit does what follows a committed tick, live and replayed alike. inputs are the tick's, one
// per reply of res in input order, the commands of a retried tick included.
func (e *engine) commit(res cardinal.TickResult, k known, inputs []cardinal.Input) (cardinal.TickResult, bool, error) {
	if e.j != nil && !k.closed {
		e.j.committed = res.Tick
	}

	if err := e.reset(res, k); err != nil {
		return res, true, err
	}

	// The tick's outcome, which a replay checks the tick against, and without which a recovery
	// cannot know that the tick finished: the digest, and the replies to durable commands.
	if !k.closed {
		if err := e.j.commit(res.Tick, res.Digest, inputs, res.Replies); err != nil {
			return res, true, err
		}
	}

	// A snapshot tick is decided by the tick number alone, and the invalidation happens whether
	// or not a snapshot is written: a replay has no other way to know where the live run lost its
	// resources.
	if k.every != 0 && uint64(res.Tick)%k.every == 0 {
		if !k.closed {
			// The caller of the driver has not seen this tick's result yet, and the host's section
			// of the snapshot has to be as of after it.
			if err := e.snapshot(&res); err != nil {
				return res, true, err
			}
		}

		e.invalidate(skipSnapshotTick)
	}

	for range k.marks {
		e.invalidate(skipMark)
	}

	return res, true, nil
}

// reset checks a committed tick's reset against the log, or logs it.
func (e *engine) reset(res cardinal.TickResult, k known) error {
	switch {
	case k.open && res.Changes.Reset && !k.reset:
		// The marker of the reset is what the process did not get to write.
		return nil
	case k.closed && res.Changes.Reset != k.reset:
		reason := "the tick reset the run, and the log says it did not"
		if k.reset {
			reason = "the tick did not reset the run, and the log says it did"
		}

		return &DivergenceError{Tick: res.Tick, Reason: reason}
	case !k.closed && res.Changes.Reset:
		return e.j.mark(kindReset, res.Tick, res.Digest)
	}

	return nil
}

// snapshot encodes the shard's state as it is now and hands it to the writer, unless a snapshot of
// this tick already went. res is the result of the tick the snapshot is taken in, or nil between
// ticks: see Options.SnapshotExtra.
func (e *engine) snapshot(res *cardinal.TickResult) error {
	j := e.j

	tick := e.shard.TickNum()
	if j.hasSnap && j.snapTick == uint64(tick) {
		return nil
	}

	buf, err := wire.AppendState(j.beginSnapshot(tick), j.catalog, e.shard.View())
	if err != nil {
		return fmt.Errorf("journal: snapshot at tick %d: %w", tick, err)
	}

	return j.submitSnapshot(tick, buf, res)
}

// halt stops a shard whose tick aborted twice. The poison inputs are in the tick's record; the
// markers say that neither attempt committed; and the state the shard is left in, the last one it
// committed, goes to storage as a snapshot. Its resources were invalidated by both aborts, which
// the markers record, so the snapshot is one a recovery may start from.
func (e *engine) halt(tick cardinal.TickNum, cause error) error {
	j := e.j
	halt := &HaltError{Tick: tick, Cause: cause}

	if err := j.mark(kindHalt, tick, e.shard.Digest()); err != nil {
		halt.Durable = err

		return halt
	}

	if err := e.snapshot(nil); err != nil {
		halt.Durable = err

		return halt
	}

	ctx, cancel := j.ioContext()
	defer cancel()

	halt.Durable = j.Sync(ctx)

	return halt
}

// Driver owns the sequence around every tick of a shard that has a journal: it logs the tick's
// record, runs the tick, handles an abort, and takes the snapshots. A host calls Tick where it
// would have called the shard's, and nothing else ticks the shard.
//
// A Driver is not safe for concurrent use: it belongs to the goroutine that drives the shard.
type Driver struct {
	j      *Journal
	eng    engine
	halted error
}

// NewDriver returns the driver of a shard that the journal has recovered.
func NewDriver(j *Journal, shard *cardinal.Shard) (*Driver, error) {
	if !j.started.Load() {
		return nil, ErrNotRecovered
	}

	if j.shard != shard {
		return nil, fmt.Errorf("%w: the journal recovered another shard", ErrOptions)
	}

	return &Driver{j: j, eng: engine{shard: shard, types: j.types, j: j}}, nil
}

// Tick runs one tick.
//
// The tick's record goes to the journal first, and is written behind the tick loop's back: Tick
// does not wait for storage unless the writer has fallen far behind (see Journal.Append). Once the
// tick has committed its commit record follows, with the digest the tick left. That record goes to
// storage with the next tick's, so the tick is durable (Journal.Durable) only once the next tick's
// batch is, or a Sync or a Flush has run.
//
// If a system panics, the abort is logged and the tick runs again without its commands, each of
// which is answered with CodeInternal. External signals and acknowledgements of outbox messages
// stay in. The result is that second attempt's, with one reply per input in input order. If the
// second attempt panics too, the shard is halted: the poison inputs and the last committed state
// are made durable, Tick returns a *HaltError, which matches cardinal.ErrShardHalted, and every
// later call returns it again. A halted tick's acknowledgements removed nothing: the host has
// them in the inputs it passed, and the next start gives them back in Recovery.Halt.
//
// As with the shard's own Tick, the result is valid until the next call.
func (d *Driver) Tick(in cardinal.TickInput) (cardinal.TickResult, error) {
	if d.halted != nil {
		return cardinal.TickResult{}, d.halted
	}

	shard := d.eng.shard

	err := d.j.Append(TickRecord{Tick: shard.TickNum() + 1, PrevDigest: shard.Digest(), Inputs: in.Inputs})
	if err != nil {
		return cardinal.TickResult{}, err
	}

	res, _, err := d.eng.run(in.Inputs, known{every: d.j.opts.SnapshotEvery})
	if err != nil {
		if errors.Is(err, cardinal.ErrShardHalted) {
			d.halted = err
		}

		return cardinal.TickResult{}, err
	}

	return res, nil
}

// Snapshot takes a snapshot now, between ticks, outside the fixed interval: a debugger asks for
// one, or the host is about to stop. Taking it invalidates the shard's resources, as every
// snapshot does, so the log gets a marker and a replay invalidates at the same place.
func (d *Driver) Snapshot() error {
	if d.halted != nil {
		return d.halted
	}

	shard := d.eng.shard

	if err := d.j.mark(kindSnapshot, shard.TickNum(), shard.Digest()); err != nil {
		return err
	}

	if err := d.eng.snapshot(nil); err != nil {
		return err
	}

	shard.InvalidateResources()

	return nil
}

// Durable returns the journal's durable-through watermark: see Journal.Durable.
func (d *Driver) Durable() cardinal.TickNum {
	return d.j.Durable()
}

// Flush hands the last tick's commit record to the writer now: see Journal.Flush. A host calls it
// when the shard stops ticking for a while and keeps running, as when a debugger pauses or steps
// it, so that the last tick becomes durable without waiting for a next one. It does not wait for
// storage.
func (d *Driver) Flush() {
	d.j.Flush()
}

// Close takes a last snapshot, so that the next start has nothing to replay, waits for everything
// to reach storage and closes the journal. A halted shard already has its snapshot.
func (d *Driver) Close(ctx context.Context) error {
	var err error
	if d.halted == nil && d.j.Err() == nil {
		err = d.Snapshot()
	}

	return errors.Join(err, d.j.Close(ctx))
}
