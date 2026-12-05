package transport

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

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
