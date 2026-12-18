package world

// OutboxLimits bounds what a world holds in its durable outboxes, destination by destination. A
// post that would pass a limit is refused: PostDurable returns [ErrOutboxFull] or
// [ErrMessageTooLarge], posts nothing and takes no ID, and the game goes on as it chooses. A post
// counts against its destination from the moment it is made, and an acknowledgement gives its
// share back. Live sends are never limited.
//
// Sizes are the lengths of the encoded payloads, so byte limits measure the wire encoding only
// when the host has bound codecs.
//
// The zero value limits nothing and costs nothing.
type OutboxLimits struct {
	// Messages is how many durable messages to one destination the outboxes may hold. Zero means
	// no limit.
	Messages int
	// Bytes is how many payload bytes to one destination the outboxes may hold. Zero means no limit.
	Bytes int
	// MessageBytes is the payload size of the largest message the world may post. Zero means no
	// limit.
	MessageBytes int
}

// limiter keeps what the outboxes hold for each destination and refuses a post that would pass a
// limit. A world whose OutboxLimits are zero has none.
type limiter struct {
	limits OutboxLimits
	use    map[Address]*outUse
}

type outUse struct {
	count, bytes int
}

func newLimiter(limits OutboxLimits) (*limiter, error) {
	switch {
	case limits.Messages < 0 || limits.Bytes < 0 || limits.MessageBytes < 0:
		return nil, errorf(ErrInvalidLimits, "a limit is negative")
	case limits == OutboxLimits{}:
		return nil, nil //nolint:nilnil // no limits, no limiter
	default:
		return &limiter{limits: limits, use: make(map[Address]*outUse)}, nil
	}
}

// admit counts a post of size bytes against its destination, or says which limit it would pass.
func (l *limiter) admit(entry *SchemaEntry, to Address, size int) error {
	if most := l.limits.MessageBytes; most > 0 && size > most {
		return errorf(ErrMessageTooLarge, "%s of %d bytes to %s, where %d may go", entry.Name, size, to, most)
	}

	use := l.use[to]
	if use == nil {
		use = &outUse{}
	}

	if most := l.limits.Messages; most > 0 && use.count >= most {
		return errorf(ErrOutboxFull, "%s holds %d messages, of %d", to, use.count, most)
	}

	if most := l.limits.Bytes; most > 0 && size > most-use.bytes {
		return errorf(ErrOutboxFull, "%s holds %d bytes, and %d more would pass %d", to, use.bytes, size, most)
	}

	l.use[to] = use
	use.count++
	use.bytes += size

	return nil
}

// release gives back the share of an acknowledged message.
func (l *limiter) release(to Address, size int) {
	use := l.use[to]
	if use == nil {
		return
	}

	use.count--
	use.bytes -= size

	if use.count <= 0 {
		delete(l.use, to)
	}
}

// recount counts every message the outboxes hold again, after a Load replaced them.
func (l *limiter) recount(boxes []*outboxStore) {
	clear(l.use)

	for _, box := range boxes {
		for _, item := range box.items {
			use := l.use[item.to]
			if use == nil {
				use = &outUse{}
				l.use[item.to] = use
			}

			use.count++
			use.bytes += len(item.payload)
		}
	}
}
