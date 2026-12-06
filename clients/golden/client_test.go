package golden_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/clients/golden/shatter/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// TestOnlyAClientThatKeepsItsSequenceSpaceSendsAgainAfterARestart: the third row of the table
// under "Reconnecting" in FRAME.md is for a client whose hello set keeps_sequence_space. A client
// from before the field does not set it, and a new stream epoch fails its waiting commands
// whatever the token. A shard never tells such a client the token it holds under another stream
// epoch; this hello does, to show that the client's own rule does not depend on it.
func TestOnlyAClientThatKeepsItsSequenceSpaceSendsAgainAfterARestart(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		keeps bool
		// resent is how many commands the client sends again after the restart, pending what it
		// then reports as waiting, and next the number of its next command.
		resent  int
		pending string
		next    uint64
	}{
		{name: "a client of today", keeps: true, resent: 1, pending: `"pending":["1"]`, next: 2},
		{name: "a client from before the field", keeps: false, resent: 0, pending: `"pending":[]`, next: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := shatterFixture(t)
			alice, _, _, _, _ := shatterCast()
			attack := combat.Attack{Target: alice, Amount: 1}

			client := golden.NewClient(f.cat, f.lock)
			if !tc.keeps {
				client.BeforeKeepsSequenceSpace()
			}

			var first cardinalv2.ClientMessage

			require.NoError(t, proto.Unmarshal(client.Connect(), &first))
			assert.Equal(t, tc.keeps, first.GetHello().GetKeepsSequenceSpace())

			client.Receive(f.helloIn(41, 20, "space-A"))
			client.Receive(f.baseline(&cardinalv2.Baseline{Tick: 5}))

			sent, err := client.Send(attack)
			require.NoError(t, err)

			client.Close()

			var second cardinalv2.ClientMessage

			require.NoError(t, proto.Unmarshal(client.Connect(), &second))
			assert.Equal(t, tc.keeps, second.GetHello().GetKeepsSequenceSpace())
			assert.Equal(t, uint64(41), second.GetHello().GetStreamEpoch())
			assert.Equal(t, "space-A", string(second.GetHello().GetReconnectToken()))

			client.Want()
			client.Receive(f.helloIn(42, 20, "space-A"))

			again := client.Sent()
			require.Len(t, again, tc.resent)

			held := client.Want()
			assert.Contains(t, held, tc.pending)
			assert.Contains(t, held, `"epoch"`)

			if tc.keeps {
				assert.Equal(t, sent, again[0], "the command goes again as it was")
				assert.Contains(t, held, `"resend 1"`)
			} else {
				assert.Contains(t, held, `"done 1 -3"`)
			}

			var next cardinalv2.ClientMessage

			message, err := client.Send(attack)
			require.NoError(t, err)
			require.NoError(t, proto.Unmarshal(message, &next))
			assert.Equal(t, tc.next, next.GetCommand().GetSeq())
		})
	}
}
