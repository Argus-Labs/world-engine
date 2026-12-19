package debugger

import (
	"bytes"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
)

func TestInspectOverview(t *testing.T) {
	t.Parallel()

	desc := &worldv3.IntrospectResponse{
		TickRate: 30, ProtocolEpoch: 4, StreamEpoch: 7, Lock: "full lock",
		SchemaHash: []byte{1, 2, 3, 4, 5, 6, 7, 8},
		Types: []*worldv3.DebugType{
			{Name: "game.Join", Kind: "command", Senders: []string{"players", "shards"}},
			{Name: "game.Seat", Kind: "table", Visibility: "owner"},
			{Name: "isc.Inbox", Kind: "var", Visibility: "private", PerWorld: true},
		},
	}

	var out bytes.Buffer
	require.NoError(t, printOverview(&out, desc))
	require.Contains(t, out.String(), "30 ticks/s   protocol 4   stream 7   schema 010203040506")
	require.Contains(t, out.String(), "players, shards")
	require.Contains(t, out.String(), "owner")
	require.Contains(t, out.String(), "per-world")
	require.NotContains(t, out.String(), desc.GetLock())
}

func TestDisplayState(t *testing.T) {
	t.Parallel()

	state := &worldv3.GetStateResponse{
		IsPaused: true, TickHeight: math.MaxUint64,
		Entities: []*worldv3.DebugEntity{
			{Id: 9, Owner: "p:lee"},
			{Id: math.MaxUint64, Owner: "p:lee", Parent: 9},
		},
		Tables: []*worldv3.DebugTable{{
			Name: "game.Score", Visibility: "public",
			Rows: []*worldv3.DebugRow{{Entity: math.MaxUint64, Json: `{"Points":"18446744073709551615"}`}},
		}},
		Singletons: []*worldv3.DebugSingleton{{Name: "game.Round", Visibility: "public", Json: `{"Number":5}`}},
		Timers: []*worldv3.DebugTimers{{Name: "game.Respawn", Items: []*worldv3.DebugTimerItem{
			{FireTick: 12, Seq: 3, Json: `{"Seat":2}`},
		}}},
		Outboxes: []*worldv3.DebugOutbox{{Name: "game.Moved", Messages: []*worldv3.DebugOutboxMessage{
			{Epoch: 2, Tick: 4, Seq: 5, To: "arena.chat", Json: `{"X":6}`},
		}}},
	}

	display := func(filtered bool) string {
		t.Helper()

		var b bytes.Buffer
		require.NoError(t, printState(&b, state, filtered))

		return b.String()
	}
	all := display(false)
	require.Contains(t, all, "Tick 18446744073709551615   paused")
	require.Contains(t, all, `#18446744073709551615 owner="p:lee" parent=#9  {"Points":"18446744073709551615"}`)
	require.Contains(t, all, `#9 owner="p:lee"`)
	require.Contains(t, all, `{"Number":5}`)
	require.Contains(t, all, `tick 12 #3  {"Seat":2}`)
	require.Contains(t, all, `epoch 2 tick 4 #5 to arena.chat  {"X":6}`)
	require.NotContains(t, display(true), "Entities without rows")

	state.Entities = nil
	plain := display(false)
	require.Contains(t, plain, `#18446744073709551615  {"Points":"18446744073709551615"}`)
	require.NotContains(t, plain, "owner=")
}
