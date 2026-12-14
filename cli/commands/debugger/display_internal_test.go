package debugger

import (
	"bytes"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
)

func TestInspectOverview(t *testing.T) {
	t.Parallel()

	desc := &worldv2.IntrospectResponse{
		TickRate: 30, ProtocolEpoch: 4, Lock: "full lock",
		SchemaHash: []byte{1, 2, 3, 4, 5, 6, 7, 8},
		Types: []*worldv2.DebugType{
			{Name: "game.Join", Kind: "command", Senders: []string{"players", "shards"}},
			{Name: "game.Seat", Kind: "component", Visibility: "owner"},
		},
		InitSystems: []*worldv2.DebugSystem{{Name: "game.Seed"}},
		Systems:     []*worldv2.DebugSystem{{Name: "game.JoinSystem", Stage: "play"}},
	}

	var out bytes.Buffer
	require.NoError(t, printOverview(&out, desc))
	require.Contains(t, out.String(), "30 ticks/s   protocol 4   schema 010203040506")
	require.Contains(t, out.String(), "players, shards")
	require.Contains(t, out.String(), "owner")
	require.Contains(t, out.String(), "game.JoinSystem")
	require.Contains(t, out.String(), "play")
	require.NotContains(t, out.String(), desc.GetLock())
}

func TestDisplayState(t *testing.T) {
	t.Parallel()

	state := &worldv2.GetStateResponse{
		IsPaused: true, TickHeight: math.MaxUint64,
		Entities: []*worldv2.DebugEntity{
			{Id: 9, Owner: "p:lee"},
			{Id: math.MaxUint64, Owner: "p:lee", Parent: 9},
		},
		Tables: []*worldv2.DebugTable{{
			Name: "game.Score", Visibility: "public",
			Rows: []*worldv2.DebugRow{{Entity: math.MaxUint64, Json: `{"Points":"18446744073709551615"}`}},
		}},
		Singletons: []*worldv2.DebugSingleton{{Name: "game.Round", Json: `{"Number":5}`}},
		Queues:     []*worldv2.DebugQueue{{Name: "game.Waiting", Items: []*worldv2.DebugItem{{Json: `{"Seat":2}`}}}},
		Outboxes: []*worldv2.DebugOutbox{{Name: "game.Moved", Messages: []*worldv2.DebugOutboxMessage{
			{Tick: 4, Seq: 5, To: "arena.chat", Json: `{"X":6}`},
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
	require.Contains(t, all, `{"Seat":2}`)
	require.Contains(t, all, `tick 4 #5 to arena.chat  {"X":6}`)
	require.NotContains(t, display(true), "Entities without components")

	state.Entities = nil
	plain := display(false)
	require.Contains(t, plain, `#18446744073709551615  {"Points":"18446744073709551615"}`)
	require.NotContains(t, plain, "owner=")
}
