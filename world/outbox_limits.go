package world

import "fmt"

// OutboxLimits bounds what a world posts, destination by destination. A post that would pass a
// limit is refused: Post.To returns ErrOutboxFull or ErrMessageTooLarge, posts nothing and takes
// no ID, and the system goes on as it chooses. A post counts against its destination from the
// moment it is made, so the tick's own posts count; a command that is rejected gives its posts'
// share back, and an acknowledgement gives back its message's share when its tick commits.
//
// The limits decide what a tick computes, as the tick rate does: a world run again on the same
// inputs under other limits, or with a Size that measures differently, can refuse a post the
// first run made. A host keeps them fixed for a journal's life, and covers them by the config hash
// it gives the journal.
//
// The zero value limits nothing and costs nothing.
type OutboxLimits struct {
	// Messages is how many messages to one destination the outboxes may hold: posted, by the
	// running tick or an earlier one, and not acknowledged. Zero means no limit.
	Messages int
	// Bytes is how many bytes of messages to one destination the outboxes may hold, as Size
	// measures them. Zero means no limit.
	Bytes int
	// MessageBytes is the size, as Size measures it, of the largest message the world may post.
	// Zero means no limit.
	MessageBytes int
	// Size measures messages as they will travel. Initialization calls it once, with the world's
	// schema, for the function that measures each post, and each message a Load brings in. That
	// function must give the same size for the same message whenever and wherever it is called:
	// it sees nothing else. Bytes and MessageBytes need it.
	Size OutboxSizer
}

// OutboxSizer returns the function that measures a posted message for OutboxLimits, built for a
// world's schema. The function is called on the goroutine that ticks the world.
type OutboxSizer func(schema []SchemaEntry) (func(msg OutboxMessage) int, error)

func (l *OutboxLimits) enabled() bool {
	return l.Messages != 0 || l.Bytes != 0 || l.MessageBytes != 0
}

// limiter keeps what the outboxes hold for each destination and refuses a post that would pass
// a limit. A world whose OutboxLimits are zero has none.
type limiter struct {
	limits OutboxLimits
	size   func(OutboxMessage) int
	// use is what the outboxes hold for each destination that has messages: the committed ones and
	// the running tick's posts.
	use map[Address]*outUse
	// log holds one entry per post of the running tick, in posting order, so log[i] is message
	// (tick, i). A rollback or an abort gives the entries it cuts back to their destinations.
	log []outPost
}

type outUse struct {
	count, bytes int
}

type outPost struct {
	to   Address
	use  *outUse
	size int
}

func newLimiter(limits OutboxLimits, schema []SchemaEntry) (*limiter, error) {
	switch {
	case limits.Messages < 0 || limits.Bytes < 0 || limits.MessageBytes < 0:
		return nil, fmt.Errorf("%w: a limit is negative", ErrInvalidLimits)
	case (limits.Bytes != 0 || limits.MessageBytes != 0) && limits.Size == nil:
		return nil, fmt.Errorf("%w: Bytes and MessageBytes need Size", ErrInvalidLimits)
	case !limits.enabled():
		return nil, nil //nolint:nilnil // no limits, no limiter
	}

	l := &limiter{limits: limits, use: make(map[Address]*outUse)}

	if limits.Size != nil {
		size, err := limits.Size(schema)
		if err != nil {
			return nil, fmt.Errorf("%w: Size: %w", ErrInvalidLimits, err)
		}

		if size == nil {
			return nil, fmt.Errorf("%w: Size returned no function", ErrInvalidLimits)
		}

		l.size = size
	}

	return l, nil
}

// admit counts a post against its destination, or says which limit it would pass. msg.Body
// points at the posted value.
func (l *limiter) admit(msg OutboxMessage) (int, error) {
	size := 0
	if l.size != nil {
		size = max(l.size(msg), 0)
	}

	if most := l.limits.MessageBytes; most > 0 && size > most {
		return 0, fmt.Errorf("%w: %s of %d bytes to %s, where %d may go", ErrMessageTooLarge, msg.Entry.Name, size,
			msg.To, most)
	}

	use := l.use[msg.To]
	if use == nil {
		use = &outUse{}
	}

	if most := l.limits.Messages; most > 0 && use.count >= most {
		return 0, fmt.Errorf("%w: %s holds %d messages, of %d", ErrOutboxFull, msg.To, use.count, most)
	}

	if most := l.limits.Bytes; most > 0 && size > most-use.bytes {
		return 0, fmt.Errorf("%w: %s holds %d bytes, and %d more would pass %d", ErrOutboxFull, msg.To, use.bytes,
			size, most)
	}

	if use.count == 0 {
		l.use[msg.To] = use
	}

	use.count++
	use.bytes += size
	l.log = append(l.log, outPost{to: msg.To, use: use, size: size})

	return size, nil
}

// truncate gives back the share of every post of the running tick from post n on.
func (l *limiter) truncate(n int) {
	for i := len(l.log) - 1; i >= n; i-- {
		l.give(l.log[i].to, l.log[i].use, l.log[i].size)
	}

	clear(l.log[n:])
	l.log = l.log[:n]
}

// commit keeps the running tick's posts: their shares stay counted.
func (l *limiter) commit() {
	clear(l.log)
	l.log = l.log[:0]
}

// release gives back the share of an acknowledged message.
func (l *limiter) release(to Address, size int) {
	l.give(to, l.use[to], size)
}

func (l *limiter) give(to Address, use *outUse, size int) {
	if use == nil {
		return
	}

	use.count--
	use.bytes -= size

	// A destination with nothing in the outboxes costs nothing. The running tick's posts keep
	// their destination's count above zero, so no entry of the log is left pointing at it.
	if use.count == 0 && l.use[to] == use {
		delete(l.use, to)
	}
}

// recount measures every message the outboxes hold and counts it again, after a Load or a Restore
// replaced them.
func (l *limiter) recount(boxes []anyOutbox) {
	clear(l.use)
	l.commit()

	for _, box := range boxes {
		for i := range box.size() {
			msg := box.message(i)

			size := 0
			if l.size != nil {
				size = max(l.size(msg), 0)
			}

			box.setSize(i, size)

			use := l.use[msg.To]
			if use == nil {
				use = &outUse{}
				l.use[msg.To] = use
			}

			use.count++
			use.bytes += size
		}
	}
}
