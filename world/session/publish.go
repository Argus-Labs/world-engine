package session

import (
	"fmt"
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
)

// sharedSpan tracks the maximal union of Shared parts aliasing one backing array during Publish.
// Every slice from the same backing array shares the address of the last byte of its full capacity
// (p[:cap(p)][cap(p)-1]). Tracking the largest cap (earliest start) and smallest unused tail
// (cap(p) - len(p), latest end) lets Publish copy the shared backing buffer once and subslice
// every session's shared pieces out of that single copy.
type sharedSpan struct {
	earliest []byte
	maxCap   int
	minTail  int
	copied   []byte
}

// Publish queues the frames of a tick for their sessions. It never blocks, and it does not wait
// for a snapshot. Each frame carries the replies for that session.
//
// The frames alias the builder's buffers, which its next Build overwrites, so they are copied
// here: once for every shared buffer referenced across sessions, and once more for what is a
// session's own.
//
// Call Committed first so replies use the sequence numbers the client expects.
func (s *Server) Publish(tick world.TickNum, frames []sync.Frame) {
	t := &s.tick

	if !t.hasSettled || t.settled != tick {
		panic(fmt.Sprintf("transport: Publish of tick %d before Committed took its replies", tick))
	}

	if len(frames) == 0 {
		return
	}

	now := time.Now()
	arena := t.copyPublic(frames)

	var sent uint64

	for i := range frames {
		sess := t.bySyncID[frames[i].Session]
		if sess == nil || t.live[sess.identity] != sess || sess.ctx.Err() != nil {
			continue
		}

		var msg Message

		idx := 0

		for _, p := range frames[i].Parts() {
			if len(p.Bytes) == 0 {
				continue
			}

			var data []byte

			if p.Shared {
				sp := t.shared[sharedBackingEnd(p.Bytes)]
				off := sp.maxCap - cap(p.Bytes)
				data = sp.copied[off : off+len(p.Bytes) : off+len(p.Bytes)]
			} else {
				n := copy(arena, p.Bytes)
				data = arena[:n:n]
				arena = arena[n:]
			}

			idx = appendMsgPart(&msg, idx, data)
		}

		sent += uint64(msg.size()) //nolint:gosec // a size

		sess.enqueue(msg, now, queueFrame)
	}

	s.stats.frameBytes.Add(sent)
	clear(t.shared)
}

func appendMsgPart(msg *Message, idx int, data []byte) int {
	switch {
	case idx == 0:
		msg.Data = data
	case idx <= len(msg.rest):
		msg.rest[idx-1] = data
	default:
		msg.extra = append(msg.extra, data)
	}

	return idx + 1
}

// sharedBackingEnd returns a pointer to the last byte of b's backing array capacity.
// b must be non-empty.
func sharedBackingEnd(b []byte) *byte {
	full := b[:cap(b)]

	return &full[len(full)-1]
}

// copyPublic takes one owned copy of every Shared backing span referenced by frames and returns
// the remaining arena space for private headers, events, tables and replies.
func (t *tickSide) copyPublic(frames []sync.Frame) []byte {
	total := 0

	for i := range frames {
		for _, p := range frames[i].Parts() {
			if len(p.Bytes) == 0 {
				continue
			}

			if !p.Shared {
				total += len(p.Bytes)

				continue
			}

			end := sharedBackingEnd(p.Bytes)
			c := cap(p.Bytes)
			tail := c - len(p.Bytes)

			sp, ok := t.shared[end]
			if !ok {
				t.shared[end] = sharedSpan{earliest: p.Bytes, maxCap: c, minTail: tail}

				continue
			}

			if c > sp.maxCap {
				sp.earliest = p.Bytes
				sp.maxCap = c
			}

			if tail < sp.minTail {
				sp.minTail = tail
			}

			t.shared[end] = sp
		}
	}

	for _, sp := range t.shared {
		total += sp.maxCap - sp.minTail
	}

	arena := make([]byte, total)

	for end, sp := range t.shared {
		spanLen := sp.maxCap - sp.minTail
		n := copy(arena, sp.earliest[:spanLen])
		sp.copied = arena[:n:n]
		t.shared[end] = sp
		arena = arena[n:]
	}

	return arena
}
