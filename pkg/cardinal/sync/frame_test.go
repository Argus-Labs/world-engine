package sync_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	syncstate "github.com/argus-labs/world-engine/pkg/cardinal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

func TestSetSyncIdentity_RequiresBothSessionAndIncarnationToSkip(t *testing.T) {
	t.Parallel()

	full := syncstate.ID{Session: "sess-a", Entity: 1, Incarnation: 42}
	other := syncstate.ID{Session: "sess-b", Entity: 1, Incarnation: 99}

	var zero syncstate.Event
	zero.SetSyncIdentity(full)
	assert.Equal(t, full, zero.SyncIdentity(1), "zero event is stamped")

	sessionOnly := syncstate.Event{SyncSession: "partial"}
	sessionOnly.SetSyncIdentity(full)
	assert.Equal(t, full, sessionOnly.SyncIdentity(1), "session without incarnation is overwritten")

	incarnationOnly := syncstate.Event{SyncIncarnation: 7}
	incarnationOnly.SetSyncIdentity(full)
	assert.Equal(t, full, incarnationOnly.SyncIdentity(1), "incarnation without session is overwritten")

	alreadyStamped := syncstate.For(full)
	alreadyStamped.SetSyncIdentity(other)
	assert.Equal(t, full, alreadyStamped.SyncIdentity(1), "complete identity is preserved")
}

func TestTargetWireLayoutMatchesFrozenKeys(t *testing.T) {
	t.Parallel()

	type cast struct {
		syncstate.Target

		Spell string
	}

	cmd := cast{Target: syncstate.TargetOf(syncstate.ID{Session: "s1", Entity: 7, Incarnation: 9}), Spell: "bolt"}
	cmd.CommandID = 12345

	raw, err := msgpack.Marshal(cmd)
	require.NoError(t, err)

	var fields map[string]any
	require.NoError(t, msgpack.Unmarshal(raw, &fields))
	assert.Equal(t, "s1", fields["TargetSession"])
	assert.EqualValues(t, 7, fields["TargetEntity"])
	assert.EqualValues(t, 9, fields["TargetIncarnation"])
	assert.EqualValues(t, 12345, fields["CommandID"])
	assert.Equal(t, "bolt", fields["Spell"])
	assert.Len(t, fields, 5)

	var decoded cast
	require.NoError(t, msgpack.Unmarshal(raw, &decoded))
	assert.Equal(t, cmd, decoded)
	assert.Equal(t, uint64(12345), decoded.SyncCommandID())
}

func TestAppendRecordAndPatchMatchReflectiveEncoding(t *testing.T) {
	t.Parallel()

	widths := []uint64{0, 1, 127, 128, 255, 256, 65535, 65536, math.MaxUint32, math.MaxUint32 + 1, math.MaxUint64}
	binLens := []int{-1, 0, 1, 255, 256, 65535, 65536}
	rng := rand.New(rand.NewPCG(3, 4))
	num := func() uint64 { return widths[rng.IntN(len(widths))] }
	ref := func() syncstate.Ref { return syncstate.Ref{Entity: uint32(num()), Incarnation: num()} }
	val := func(i int) syncstate.Value {
		var data []byte

		l := binLens[rng.IntN(len(binLens))]
		if l >= 0 {
			data = make([]byte, l)
			for j := range min(l, 8) {
				data[j] = byte(j + 1)
			}
		}

		return syncstate.Value{Component: uint16(i), Data: data}
	}

	for i := range 200 {
		var comps []syncstate.Value
		if n := rng.IntN(4); n > 0 {
			comps = make([]syncstate.Value, n)
			for j := range n {
				comps[j] = val(j * 100)
			}
		}

		rec := syncstate.Record{Ref: ref(), Revision: num(), Components: comps}
		require.Equal(t, syncstate.Encode(rec), syncstate.AppendRecord(nil, rec), "record %d", i)

		var dropped []uint16
		if n := rng.IntN(4); n > 0 {
			dropped = make([]uint16, n)
			for j := range n {
				dropped[j] = uint16(num())
			}
		}

		patch := syncstate.Patch{Ref: ref(), Revision: num(), Changed: comps, Dropped: dropped}
		require.Equal(t, syncstate.Encode(patch), syncstate.AppendPatch(nil, patch), "patch %d", i)
	}
}

func TestAppendFrameMatchesReflectiveEncoding(t *testing.T) {
	t.Parallel()

	type reflectFrame struct {
		_msgpack struct{} `msgpack:",as_array"` //nolint:unused // msgpack reads the tag: encode as an array

		Open     *syncstate.Open
		Stream   uint64
		Sequence uint64
		Time     uint64
		Records  []msgpack.RawMessage
		Patches  []msgpack.RawMessage
		Removed  []syncstate.Ref
		Access   []syncstate.Grant
	}

	widths := []uint64{0, 1, 127, 128, 255, 256, 65535, 65536, math.MaxUint32, math.MaxUint32 + 1, math.MaxUint64}
	rng := rand.New(rand.NewPCG(5, 6))
	num := func() uint64 { return widths[rng.IntN(len(widths))] }
	ref := func() syncstate.Ref { return syncstate.Ref{Entity: uint32(num()), Incarnation: num()} }

	for i := range 100 {
		rf := syncstate.RawFrame{
			Stream:   num(),
			Sequence: num(),
			Time:     num(),
		}

		var open *syncstate.Open
		if rng.IntN(3) == 0 {
			open = &syncstate.Open{
				Version: syncstate.ProtocolVersion, Fingerprint: fmt.Sprintf("%064x", i), Session: "session",
				Heartbeat: num(),
			}
			rf.Open = syncstate.Encode(*open)
		}

		if rng.IntN(2) == 0 {
			rf.Records = []msgpack.RawMessage{
				syncstate.AppendRecord(nil, syncstate.Record{Ref: ref(), Revision: num()}),
			}
		}

		if rng.IntN(2) == 0 {
			rf.Patches = []msgpack.RawMessage{
				syncstate.AppendPatch(nil, syncstate.Patch{Ref: ref(), Revision: num(), Dropped: []uint16{1}}),
			}
		}

		if rng.IntN(2) == 0 {
			rf.Removed = []syncstate.Ref{ref()}
		}

		if rng.IntN(2) == 0 {
			rf.Access = []syncstate.Grant{{Ref: ref(), Access: syncstate.Authority}}
		}

		want := reflectFrame{
			Open: open, Stream: rf.Stream, Sequence: rf.Sequence, Time: rf.Time,
			Records: rf.Records, Patches: rf.Patches, Removed: rf.Removed, Access: rf.Access,
		}
		require.Equal(t, syncstate.Encode(want), syncstate.AppendFrame(nil, rf), "frame %d", i)
	}
}
