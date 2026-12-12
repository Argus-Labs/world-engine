package golden_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// TestAReplyBatchCompletesItsCommandAndChangesNothingElse: a reply that travels outside the frames
// gives its command its outcome, as a reply of a frame does, and leaves everything else the client
// holds as it was: the state, and the tick the state is of.
func TestAReplyBatchCompletesItsCommandAndChangesNothingElse(t *testing.T) {
	t.Parallel()

	f := shatterFixture(t)
	alice, _, _, _, _ := shatterCast()

	client := golden.NewClient(f.cat, f.lock)
	client.Connect()
	client.Receive(f.helloIn(41, 20, "space-A"))
	client.Receive(f.baseline(&cardinalv2.Baseline{
		Tick: 5, Tables: f.upserts(row{alice, combat.Health{Current: 100, Max: 100}}),
	}))

	_, err := client.Send(combat.CastShatter{Target: alice})
	require.NoError(t, err)

	// The frame of the tick that ran the command: what it did, and no reply.
	client.Receive(f.tick(&cardinalv2.TickFrame{Tick: 6, Upserts: f.upserts(row{alice, marked(66)})}))
	client.Want()
	client.Receive(f.tick(&cardinalv2.TickFrame{Tick: 7}))

	before := client.Want()
	require.Contains(t, before, `"pending":["1"],"trace":["frame 7 skipped 0"],"state":{"ready":true,"tick":"7",`)

	client.Receive(f.batch(answer(1, cardinalv2.ReplyCode_REPLY_CODE_OK, "", 6)))

	// Nothing but the command's outcome: the same state, of the same tick.
	want := strings.Replace(
		before,
		`"pending":["1"],"trace":["frame 7 skipped 0"]`,
		`"pending":[],"trace":["done 1 1 \"\""]`,
		1,
	)
	assert.Equal(t, want, client.Want())
}

// TestAReplyBatchBreaksTheProtocolWhereATickFrameDoes: before the hello, before the baseline and
// between the parts of a baseline, a reply batch leaves the client where a tick frame in its place
// leaves it: faulted, with the command that waited failed. After a complete baseline both are
// taken.
func TestAReplyBatchBreaksTheProtocolWhereATickFrameDoes(t *testing.T) {
	t.Parallel()

	const faulted = `{"status":"faulted","pending":[]}`

	f := shatterFixture(t)
	alice, _, _, _, _ := shatterCast()
	one := f.upserts(row{alice, combat.Health{Current: 1, Max: 1}})
	hello := f.helloIn(41, 20, "space-A")
	whole := f.baseline(&cardinalv2.Baseline{Tick: 5, Tables: one})
	part := f.baseline(&cardinalv2.Baseline{Tick: 5, More: true, Tables: one})

	cases := []struct {
		name string
		// received is what the shard sent before the message under test.
		received [][]byte
		broken   bool
	}{
		{name: "before the hello", broken: true},
		{name: "before the baseline", received: [][]byte{hello}, broken: true},
		{name: "between the parts of the first baseline", received: [][]byte{hello, part}, broken: true},
		{name: "between the parts of a later baseline", received: [][]byte{hello, whole, part}, broken: true},
		{name: "after a complete baseline", received: [][]byte{hello, whole}},
		{name: "after a baseline in two parts", received: [][]byte{hello, part, whole}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// play returns what a client holds after the messages of the case and then last.
			play := func(last []byte) string {
				client := golden.NewClient(f.cat, f.lock)
				client.Connect()

				for i, message := range tc.received {
					client.Receive(message)

					// A command may be sent as soon as the shard said hello.
					if i == 0 {
						_, err := client.Send(combat.CastShatter{Target: alice})
						require.NoError(t, err)
					}
				}

				client.Want()
				client.Receive(last)

				return client.Want()
			}

			batch := play(f.batch(answer(1, cardinalv2.ReplyCode_REPLY_CODE_OK, "", 6)))
			frame := play(f.tick(&cardinalv2.TickFrame{
				Tick:    6,
				Replies: []*cardinalv2.Reply{reply(1, cardinalv2.ReplyCode_REPLY_CODE_OK, "")},
			}))

			if tc.broken {
				assert.Equal(t, frame, batch, "the batch and the frame leave the client in the same place")
				assert.Contains(t, batch, faulted)

				return
			}

			assert.Contains(t, batch, `"status":"live"`)
			assert.Contains(t, batch, `"pending":[],"trace":["done 1 1 \"\""],"state":{"ready":true,"tick":"5",`)
			assert.Contains(t, frame, `"status":"live"`)
			assert.Contains(t, frame, `"pending":[],"trace":["done 1 1 \"\"","frame 6 skipped 0"],`)
			assert.Contains(t, frame, `"state":{"ready":true,"tick":"6",`)
		})
	}
}
