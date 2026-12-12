package transport

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

// TestAGoodbyeToAClientThatWasBehindIsWaitedForAsAStuckWrite: a session that ended with frames
// it had not written may have a client that stopped reading, which would never answer its
// goodbye. Its stream waits no longer than a write that does not move is given, the teardown
// grace; any other waits the whole goodbye wait. A shorter goodbye wait, or none, stays as it is.
func TestAGoodbyeToAClientThatWasBehindIsWaitedForAsAStuckWrite(t *testing.T) {
	t.Parallel()

	const grace = 300 * time.Millisecond

	for _, tc := range []struct {
		name   string
		wait   time.Duration
		behind bool
		want   time.Duration
	}{
		{name: "caught up", wait: 5 * time.Second, want: 5 * time.Second},
		{name: "behind", wait: 5 * time.Second, behind: true, want: grace},
		{name: "behind, a shorter wait", wait: 100 * time.Millisecond, behind: true, want: 100 * time.Millisecond},
		{name: "behind, no wait", wait: -1, behind: true, want: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := &Server{opts: Options{
				QueueBytes: 1 << 20, LagLimit: time.Minute, TeardownGrace: grace, GoodbyeWait: tc.wait,
			}}
			sess := srv.newSession(t.Context(), cardinal.PlayerIdentity("a"))

			t.Cleanup(sess.close)

			if tc.behind {
				// The writer never ran: the frame is the session's, unwritten.
				require.True(t, sess.enqueue(Message{Data: []byte("frame")}, time.Now(), queueFrame))
			}

			assert.Equal(t, tc.want, srv.goodbyeWait(sess))
		})
	}
}
