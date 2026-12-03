package cardinal

import (
	"context"

	"connectrpc.com/connect"
	iscv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/isc/v1"
	"github.com/rotisserie/eris"
)

// replyWaiter is one SendCommandWithReply request waiting for its reply event. It rides on its
// command's record, so the tick that admits the command arms it: the service tracks only armed
// waiters, and only an event sent after the command was admitted can resolve one. A refused
// command fails its waiter at once. A waiter gets exactly one outcome.
type replyWaiter struct {
	player PlayerID
	event  string            // The awaited event name
	done   chan replyOutcome // Buffered for the one outcome

	returned bool // Guarded by service.mu. The request returned, so arming skips the waiter.
}

// replyOutcome is the awaited event, or the error the request returns.
type replyOutcome struct {
	event *iscv1.Event
	err   error
}

func newReplyWaiter(player PlayerID, event string) *replyWaiter {
	return &replyWaiter{player: player, event: event, done: make(chan replyOutcome, 1)}
}

// resolve hands the waiter its outcome. Callers hand each waiter at most one.
func (r *replyWaiter) resolve(out replyOutcome) {
	select {
	case r.done <- out:
	default:
	}
}

// refuse fails the waiter of a command that was not admitted. A remembered admitted command ID
// carries no reason: its reply went to the request that sent the ID first.
func (r *replyWaiter) refuse(command string, id uint64, reason Reason) {
	if reason == "" {
		r.resolve(replyOutcome{err: connect.NewError(connect.CodeAlreadyExists, eris.Errorf(
			"command %s with CommandID %d was already admitted; its reply went to the request that sent it first",
			command, id))})

		return
	}

	r.resolve(replyOutcome{err: connect.NewError(connect.CodePermissionDenied,
		eris.Errorf("command %s was rejected: %s", command, reason))})
}

type replyWaiterKey struct{}

// withReplyWaiter returns ctx carrying the waiter, for the command queue to attach to the record.
func withReplyWaiter(ctx context.Context, w *replyWaiter) context.Context {
	return context.WithValue(ctx, replyWaiterKey{}, w)
}

func replyWaiterFrom(ctx context.Context) *replyWaiter {
	w, _ := ctx.Value(replyWaiterKey{}).(*replyWaiter)
	return w
}

// armReplyWaiters starts tracking the waiters of the tick's admitted commands, in admission order.
func (s *service) armReplyWaiters(waiters []*replyWaiter) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, w := range waiters {
		if w.returned {
			continue // Arming it would let it take a later request's reply.
		}

		byPlayer := s.replyWaiters[w.event]
		if byPlayer == nil {
			byPlayer = make(map[PlayerID][]*replyWaiter)
			s.replyWaiters[w.event] = byPlayer
		}

		byPlayer[w.player] = append(byPlayer[w.player], w)
	}
}

// takeReplyWaiters removes and returns the waiters an event resolves: the recipient's oldest armed
// waiter for the event name, or for a broadcast (no recipient) each player's oldest.
func (s *service) takeReplyWaiters(event string, recipient PlayerID) []*replyWaiter {
	s.mu.Lock()
	defer s.mu.Unlock()

	byPlayer := s.replyWaiters[event]
	if len(byPlayer) == 0 {
		return nil
	}

	var taken []*replyWaiter

	take := func(player PlayerID) {
		if waiters := byPlayer[player]; len(waiters) != 0 {
			taken = append(taken, waiters[0])
			waiters[0] = nil
			byPlayer[player] = waiters[1:]

			if len(byPlayer[player]) == 0 {
				delete(byPlayer, player)
			}
		}
	}

	if recipient != "" {
		take(recipient)
	} else {
		for player := range byPlayer {
			take(player)
		}
	}

	if len(byPlayer) == 0 {
		delete(s.replyWaiters, event)
	}

	return taken
}

// removeReplyWaiter stops tracking a waiter whose request returned, and keeps a later tick from
// arming it. Removal is a no-op for a waiter that was never armed or was already resolved.
func (s *service) removeReplyWaiter(w *replyWaiter) {
	s.mu.Lock()
	defer s.mu.Unlock()

	w.returned = true

	byPlayer := s.replyWaiters[w.event]

	waiters := byPlayer[w.player]
	for i, current := range waiters {
		if current == w {
			byPlayer[w.player] = append(waiters[:i], waiters[i+1:]...)
			break
		}
	}

	if len(byPlayer[w.player]) == 0 {
		delete(byPlayer, w.player)
	}

	if len(byPlayer) == 0 {
		delete(s.replyWaiters, w.event)
	}
}
