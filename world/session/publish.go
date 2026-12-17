package session

import (
	"fmt"
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
)

// Publish queues the frames of a tick for their sessions. It never blocks, and it does not wait
// for the journal. Each frame carries the replies for that session.
//
// The frames alias the builder's buffers, which its next Build overwrites, so they are copied
// here: once for everything the sessions share, and once more for what is a session's own.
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

		parts := frames[i].Parts()
		shared := publicIndex(parts)

		for j, part := range parts {
			switch {
			case len(part) == 0:
				parts[j] = nil
			case j == shared:
				body := t.shared[&part[len(part)-1]]
				parts[j] = body[len(body)-len(part):]
			default:
				n := copy(arena, part)
				parts[j] = arena[:n:n]
				arena = arena[n:]
			}
		}

		msg := Message{Data: parts[0], rest: [3][]byte{parts[1], parts[2], parts[3]}}
		sent += uint64(msg.size()) //nolint:gosec // a size

		sess.enqueue(msg, now, queueFrame)
	}

	s.stats.frameBytes.Add(sent)
	clear(t.shared)
}

// publicIndex selects the part shared by viewers of the same public data.
// A complete frame fits in part 0. When split, part 0 is the session's
// header and part 1 is the public body. Every other part is copied as is.
func publicIndex(parts [4][]byte) int {
	if len(parts[1]) == 0 {
		return 0
	}

	return 1
}

// copyPublic takes one owned copy of all public frames and returns the
// space for private headers and replies. A shared frame and its body end
// at the same byte, so the longest such piece serves every reader.
func (t *tickSide) copyPublic(frames []sync.Frame) []byte {
	total := 0

	for i := range frames {
		parts := frames[i].Parts()
		body := parts[publicIndex(parts)]
		total += frames[i].Len() - len(body)

		if len(body) == 0 {
			continue
		}

		end := &body[len(body)-1]
		if n := len(t.shared[end]); n < len(body) {
			t.shared[end] = body
			total += len(body) - n
		}
	}

	arena := make([]byte, total)

	for end, part := range t.shared {
		n := copy(arena, part)
		t.shared[end] = arena[:n:n]
		arena = arena[n:]
	}

	return arena
}
