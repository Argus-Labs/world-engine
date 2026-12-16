package intershard

import "context"

// ConsumerName is the name of the consumer a link reads its inbox with.
const ConsumerName = consumerName

// The field numbers of the envelope, for tests that write envelopes no link would.
const (
	EnvFrom    = envFrom
	EnvTo      = envTo
	EnvHistory = envHistory
	EnvTick    = envTick
	EnvType    = envType
	EnvBody    = envBody
)

// Kill stops the link where it is, as the end of its process does: its goroutines stop, and
// nothing that was waiting to be acknowledged to the broker is.
func (l *Link) Kill(ctx context.Context) error {
	if l.unregister != nil {
		_ = l.unregister.Unregister()
		l.unregister = nil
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

// AcksWaiting returns how many published messages wait to be acknowledged out of the outbox by a
// tick.
func (l *Link) AcksWaiting() int {
	return int(l.send.accepted.Load())
}

// Returned returns how many deliveries wait to have their Buried signal admitted: their owed dead
// letters are in the broker.
func (l *Link) Returned() int {
	return int(l.returned.count.Load())
}
