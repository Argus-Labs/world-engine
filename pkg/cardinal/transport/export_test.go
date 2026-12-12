package transport

import "github.com/argus-labs/world-engine/pkg/cardinal"

// GoodbyeDropBytes is how much the shard reads and drops of an Open stream from its session's end
// on, with the default Options.MaxMessageBytes: an HTTP/2 stream's first window, and a message.
const GoodbyeDropBytes = goodbyeDropBytes + DefaultMaxMessageBytes

// Waiting returns how many arrivals the handlers have put in the inbox since the last Poll, so
// that a test can wait for one without polling.
func (s *Server) Waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.inbox)
}

// Age makes the tick loop as many polls older, as a shard that ran that long with nothing
// arriving would be. The test calls it where it would call Poll.
func (s *Server) Age(polls uint64) {
	s.tick.polls += polls
}

// Sweep runs the sweep that every sweepEvery-th Poll runs after it has taken the inbox. The test
// calls it where it would call Poll.
func (s *Server) Sweep() {
	s.tick.sweep()
}

// Remembered returns how many identities the tick loop remembers, and how many have a token.
func (s *Server) Remembered() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.tick.mem.senders), len(s.spaces)
}

// ReaderOf returns what the reader of the identity's session does with a command once it has asked
// whether its session has ended: it puts the command in the inbox. The session can end between
// the question and the inbox, most often because another replaces it, so a test calls the
// returned function when the session is no longer the identity's to hand the tick loop a command
// that arrives late.
func (s *Server) ReaderOf(id cardinal.Identity) func(seq uint64, typeID uint32, payload []byte) {
	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()

	return func(seq uint64, typeID uint32, payload []byte) {
		sess.pending.Add(1)

		s.mu.Lock()
		s.inbox = append(s.inbox, arrival{
			kind: arrivalCommand, sess: sess, seq: seq, typeID: typeID, payload: payload,
		})
		s.mu.Unlock()
	}
}
