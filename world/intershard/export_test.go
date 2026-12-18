package intershard

import (
	"context"
	"sync"
)

// ConsumerName is the name of the consumer a link reads its inbox with.
const ConsumerName = consumerName

// The field numbers of the envelope, for tests that write envelopes no link would.
const (
	EnvFrom        = envFrom
	EnvTo          = envTo
	EnvHistory     = envHistory
	EnvStreamEpoch = envStreamEpoch
	EnvTick        = envTick
	EnvSeq         = envSeq
	EnvType        = envType
	EnvBody        = envBody
	EnvLive        = envLive
)

// Kill stops the link where it is, as the end of its process does: its goroutines stop, and
// nothing that was waiting to be acknowledged to the broker is.
func (l *Link) Kill(ctx context.Context) error {
	if l.unregister != nil {
		_ = l.unregister.Unregister()
		l.unregister = nil
	}

	if l.liveSub != nil {
		_ = l.liveSub.Unsubscribe()
		l.liveSub = nil
	}

	if l.workCancel == nil {
		return nil
	}

	return l.stop(ctx)
}

// OrderLen returns the current length of the internal outbox order slice, for compaction tests.
func (l *Link) OrderLen() int {
	return len(l.order)
}

// EndSession makes every delivery the reader has queued one of an ended session, as an error on
// the consumer does, without the reader having started the next.
func (l *Link) EndSession() {
	l.session.Add(1)
}

// PublishAtCommit makes the link publish what a tick posted as soon as the tick commits, before
// it is durable. It is the bug the durability test exists to catch.
func (l *Link) PublishAtCommit() {
	l.releaseAtCommit = true
}

// AcksWaiting returns how many published messages wait to be returned by Committed for AckOutbox.
func (l *Link) AcksWaiting() int {
	return int(l.send.accepted.Load())
}

// Returned returns how many deliveries wait to have their Buried signal admitted: their owed dead
// letters are in the broker.
func (l *Link) Returned() int {
	return int(l.returned.count.Load())
}

// SpyLaunch wraps the link's publisher launcher so tests can deterministically observe whether
// Retry or Drop attempts to start a publisher after Close has stopped work.
func (l *Link) SpyLaunch(onLaunch func()) {
	l.send.mu.Lock()
	defer l.send.mu.Unlock()

	orig := l.send.launch
	l.send.launch = func(dest *destination) {
		onLaunch()
		orig(dest)
	}
}

// HoldClose registers a barrier goroutine on the link's WaitGroup and returns a release function,
// keeping Link.Close parked inside wg.Wait until released.
func (l *Link) HoldClose() func() {
	gate := make(chan struct{})

	l.wg.Go(func() { <-gate })

	var once sync.Once

	return func() { once.Do(func() { close(gate) }) }
}

// AcksDone returns the channel closed when the acknowledger exits during Close, which happens
// strictly after stopWork has closed the sender.
func (l *Link) AcksDone() <-chan struct{} {
	return l.acks.done
}
