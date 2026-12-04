package cardinal

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/testutils"
	cardinalv1 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
	"google.golang.org/protobuf/proto"
)

type testStores struct {
	w *World
	a *componentStore[testutils.ComponentA]
	b *componentStore[testutils.ComponentB]
	c *componentStore[testutils.ComponentC]
}

func newTestStores(t *testing.T) testStores {
	t.Helper()

	w := newBareWorld()

	a, err := w.tryRegisterComponent[testutils.ComponentA]()
	require.NoError(t, err)
	b, err := w.tryRegisterComponent[testutils.ComponentB]()
	require.NoError(t, err)
	c, err := w.tryRegisterComponent[testutils.ComponentC]()
	require.NoError(t, err)

	return testStores{w: w, a: a, b: b, c: c}
}

func (ts testStores) setByName(t *testing.T, eid EntityID, comp Named) {
	t.Helper()

	var err error

	switch v := comp.(type) {
	case testutils.ComponentA:
		_, err = ts.a.Set(eid, v)
	case testutils.ComponentB:
		_, err = ts.b.Set(eid, v)
	case testutils.ComponentC:
		_, err = ts.c.Set(eid, v)
	default:
		t.Fatalf("unexpected component %T", comp)
	}

	require.NoError(t, err)
}

func (ts testStores) removeByName(t *testing.T, eid EntityID, name string) {
	t.Helper()

	var err error

	switch name {
	case "component_a":
		err = ts.a.Remove(eid)
	case "component_b":
		err = ts.b.Remove(eid)
	case "component_c":
		err = ts.c.Remove(eid)
	default:
		t.Fatalf("unexpected component name %s", name)
	}

	require.NoError(t, err)
}

func (ts testStores) getByName(eid EntityID, name string) (any, bool) {
	switch name {
	case "component_a":
		p, ok := ts.a.Get(eid)
		if !ok {
			return nil, false
		}

		return *p, true
	case "component_b":
		p, ok := ts.b.Get(eid)
		if !ok {
			return nil, false
		}

		return *p, true
	case "component_c":
		p, ok := ts.c.Get(eid)
		if !ok {
			return nil, false
		}

		return *p, true
	default:
		panic("unexpected component name " + name)
	}
}

var allComponentNames = []string{"component_a", "component_b", "component_c"}

func randComponentByName(prng *rand.Rand, name string) Named {
	switch name {
	case "component_a":
		return testutils.ComponentA{X: prng.Float64(), Y: prng.Float64(), Z: prng.Float64()}
	case "component_b":
		return testutils.ComponentB{ID: prng.Uint64(), Label: testutils.RandString(prng, 8), Enabled: prng.IntN(2) == 0}
	case "component_c":
		var vals [8]int32
		for i := range vals {
			vals[i] = prng.Int32()
		}

		return testutils.ComponentC{Values: vals, Counter: uint16(prng.IntN(math.MaxUint16))}
	default:
		panic("unknown component " + name)
	}
}

func TestWorldState_ModelFuzz(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const (
		opsMax         = 1 << 15
		opEntityNew    = "entityNew"
		opEntityRemove = "entityRemove"
		opCompSet      = "compSet"
		opCompMutate   = "compMutate"
		opCompRemove   = "compRemove"
		opCompGet      = "compGet"
	)

	operations := []string{opEntityNew, opEntityRemove, opCompSet, opCompMutate, opCompRemove, opCompGet}
	weights := testutils.RandOpWeights(prng, operations)

	ts := newTestStores(t)
	model := make(map[EntityID]map[string]any)

	for range opsMax {
		switch testutils.RandWeightedOp(prng, weights) {
		case opEntityNew:
			eid := ts.w.Create()
			model[eid] = make(map[string]any)
			assert.True(t, ts.w.Alive(eid))

		case opEntityRemove:
			eid := newEntityID(uint32(prng.IntN(10_000)), uint32(prng.IntN(3)))
			if len(model) > 0 && prng.Float64() < 0.8 {
				eid = testutils.RandMapKey(prng, model)
			}

			implOk := ts.w.Destroy(eid)
			_, modelOk := model[eid]
			delete(model, eid)

			assert.Equal(t, modelOk, implOk)
			assert.False(t, ts.w.Alive(eid))

		case opCompSet:
			if len(model) == 0 {
				continue
			}

			eid := testutils.RandMapKey(prng, model)
			name := allComponentNames[prng.IntN(len(allComponentNames))]
			c := randComponentByName(prng, name)
			ts.setByName(t, eid, c)
			model[eid][name] = c

		case opCompMutate:
			if len(model) == 0 {
				continue
			}

			eid := testutils.RandMapKey(prng, model)
			if p, ok := ts.a.Get(eid); ok {
				p.X += 1.5
				cur := model[eid]["component_a"].(testutils.ComponentA)
				cur.X += 1.5
				model[eid]["component_a"] = cur
			}

		case opCompRemove:
			if len(model) == 0 {
				continue
			}

			eid := testutils.RandMapKey(prng, model)
			name := allComponentNames[prng.IntN(len(allComponentNames))]
			ts.removeByName(t, eid, name)
			delete(model[eid], name)

		case opCompGet:
			if len(model) == 0 {
				continue
			}

			eid := testutils.RandMapKey(prng, model)
			name := allComponentNames[prng.IntN(len(allComponentNames))]
			implVal, implOk := ts.getByName(eid, name)
			modelVal, modelOk := model[eid][name]
			assert.Equal(t, modelOk, implOk)

			if modelOk {
				assert.Equal(t, modelVal, implVal)
			}

		default:
			panic("unreachable")
		}
	}

	require.NoError(t, ts.w.state.checkWorld())

	for eid, comps := range model {
		assert.True(t, ts.w.Alive(eid))

		for _, name := range allComponentNames {
			implVal, implOk := ts.getByName(eid, name)
			modelVal, modelOk := comps[name]
			assert.Equal(t, modelOk, implOk)

			if modelOk {
				assert.Equal(t, modelVal, implVal)
			}
		}
	}
}

func TestWorldState_StaleEntityIDAfterReuse(t *testing.T) {
	t.Parallel()

	ts := newTestStores(t)
	old := ts.w.Create()
	_, err := ts.a.Set(old, testutils.ComponentA{X: 1})
	require.NoError(t, err)
	require.True(t, ts.w.Destroy(old))

	reused := ts.w.Create()
	require.Equal(t, old.index(), reused.index())
	require.NotEqual(t, old, reused)
	_, err = ts.a.Set(reused, testutils.ComponentA{X: 2})
	require.NoError(t, err)

	assert.False(t, ts.w.Alive(old))
	assert.False(t, ts.w.Destroy(old), "a stale ID must not destroy the new entity")

	_, ok := ts.a.Get(old)
	assert.False(t, ok)

	_, err = ts.a.GetOrErr(old)
	require.ErrorIs(t, err, errEntityNotFound)
	_, err = ts.a.Set(old, testutils.ComponentA{X: 3})
	require.ErrorIs(t, err, errEntityNotFound)
	require.ErrorIs(t, ts.a.Remove(old), errEntityNotFound)

	got, ok := ts.a.Get(reused)
	require.True(t, ok)
	assert.Equal(t, testutils.ComponentA{X: 2}, *got)
	require.NoError(t, ts.w.state.checkWorld())
}

func TestWorldState_EntityID_RetiresIndexAtMaxGeneration(t *testing.T) {
	t.Parallel()

	ts := newTestStores(t)
	stale := ts.w.Create()
	other := ts.w.Create()
	require.True(t, ts.w.Destroy(stale))

	// Fast-forward: as if the index had been created and destroyed about 2^32 times.
	ts.w.state.entities[stale.index()].generation = math.MaxUint32 - 2

	issued := []EntityID{stale}

	for range 3 {
		eid := ts.w.Create()
		issued = append(issued, eid)
		require.True(t, ts.w.Destroy(eid))
	}

	var pb cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(ts.w.state.encodeState(), &pb))

	restored := newTestStores(t)
	require.NoError(t, restored.w.state.fromProto(&pb))

	for _, w := range []*World{ts.w, restored.w} {
		require.NoError(t, w.state.checkWorld())
		assert.Equal(t, 1, w.Entities().Count())
	}

	for range 3 {
		next := ts.w.Create()
		assert.NotEqual(t, stale.index(), next.index(), "an index at its last generation is never reissued")
		assert.Equal(t, next, restored.w.Create(), "a restored world issues the same IDs")
	}

	for _, eid := range issued {
		assert.False(t, ts.w.Alive(eid), "stale %v must not resolve", eid)
		assert.False(t, restored.w.Alive(eid), "stale %v must not resolve after restore", eid)
	}

	assert.True(t, ts.w.Alive(other))
	assert.True(t, restored.w.Alive(other))
	require.NoError(t, ts.w.state.checkWorld())
	require.NoError(t, restored.w.state.checkWorld())
}

func TestWorldState_EntityID_Deterministic(t *testing.T) {
	t.Parallel()

	seed := testutils.NewRand(t).Uint64()

	run := func() []EntityID {
		prng := rand.New(rand.NewPCG(seed, 0))
		ts := newTestStores(t)

		var live, issued []EntityID

		for range 4096 {
			if len(live) == 0 || prng.Float64() < 0.55 {
				eid := ts.w.Create()
				live = append(live, eid)
				issued = append(issued, eid)

				continue
			}

			i := prng.IntN(len(live))
			require.True(t, ts.w.Destroy(live[i]))
			live[i] = live[len(live)-1]
			live = live[:len(live)-1]
		}

		return issued
	}

	first := run()
	second := run()
	assert.Equal(t, first, second)
}

func TestWorldState_EntityID_ResetRestartsGenerations(t *testing.T) {
	t.Parallel()

	ts := newTestStores(t)
	e := ts.w.Create()
	require.True(t, ts.w.Destroy(e))
	require.Equal(t, newEntityID(0, 2), ts.w.Create())

	ts.w.resetECS()
	assert.Equal(t, newEntityID(0, firstGeneration), ts.w.Create())
}

func TestWorldState_SerializationSmoke(t *testing.T) {
	t.Parallel()
	prng := testutils.NewRand(t)

	const entityMax = 1000

	ts1 := newTestStores(t)
	entityCount := prng.IntN(entityMax)
	created := make([]EntityID, 0, entityCount)

	for range entityCount {
		eid := ts1.w.Create()
		created = append(created, eid)

		numComponents := prng.IntN(4)
		names := slices.Clone(allComponentNames)
		prng.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })

		for i := range numComponents {
			ts1.setByName(t, eid, randComponentByName(prng, names[i]))
		}
	}

	removeCount := prng.IntN(entityCount/4 + 1)
	for range removeCount {
		ts1.w.Destroy(created[prng.IntN(entityCount)])
	}

	for range prng.IntN(removeCount + 1) {
		ts1.w.Create()
	}

	data := ts1.w.state.encodeState()

	var pb cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(data, &pb))

	ts2 := newTestStores(t)
	require.NoError(t, ts2.w.state.fromProto(&pb))
	require.NoError(t, ts2.w.state.checkWorld())

	assert.Equal(t, data, ts2.w.state.encodeState(), "snapshot -> restore -> snapshot must be byte-stable")
}

type wirePos struct {
	X, Y float64
}

func (wirePos) Name() string { return "wire_pos" }

func newWireWorld(t *testing.T) (*World, *componentStore[wirePos], *componentStore[testutils.SimpleComponent]) {
	t.Helper()

	w := newBareWorld()
	pos, err := w.tryRegisterComponent[wirePos]()
	require.NoError(t, err)
	simple, err := w.tryRegisterComponent[testutils.SimpleComponent]()
	require.NoError(t, err)

	return w, pos, simple
}

func wireID(index, generation uint32) uint64 { return uint64(newEntityID(index, generation)) }

func TestSnapshotEntityMajorLayout(t *testing.T) {
	t.Parallel()

	w, pos, simple := newWireWorld(t)

	e0 := w.Create()
	e1 := w.Create()
	_ = w.Create() // e2: zero components
	e3 := w.Create()

	_, err := pos.Set(e0, wirePos{X: 1.5, Y: -2})
	require.NoError(t, err)
	_, err = simple.Set(e0, testutils.SimpleComponent{Value: 7})
	require.NoError(t, err)
	_, err = pos.Set(e1, wirePos{X: 42})
	require.NoError(t, err)
	_, err = pos.Set(e3, wirePos{Y: 9})
	require.NoError(t, err)
	_, err = simple.Set(e3, testutils.SimpleComponent{Value: -1})
	require.NoError(t, err)
	require.True(t, w.Destroy(e1))

	var decoded cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(w.state.encodeState(), &decoded))

	assert.Equal(t, uint32(4), decoded.GetNextId())
	assert.Equal(t, []string{"wire_pos", "simple_component"}, decoded.GetComponents())
	require.Len(t, decoded.GetEntities(), 3)
	assert.Equal(t, wireID(0, 1), decoded.GetEntities()[0].GetId())
	assert.Equal(t, wireID(2, 1), decoded.GetEntities()[1].GetId())
	assert.Equal(t, wireID(3, 1), decoded.GetEntities()[2].GetId())
	assert.Equal(t, []uint32{1, 2, 1, 1}, decoded.GetGenerations())
	assert.Empty(t, decoded.GetEntities()[1].GetComponents())
	assert.Equal(t, []uint32{0, 1}, decoded.GetEntities()[0].GetComponents())
}

func TestSnapshotWireRoundTripAndHandlePreservation(t *testing.T) {
	t.Parallel()

	w, pos, simple := newWireWorld(t)
	e0 := w.Create()
	_ = w.Create()
	_, err := pos.Set(e0, wirePos{X: 3, Y: 4})
	require.NoError(t, err)
	_, err = simple.Set(e0, testutils.SimpleComponent{Value: 11})
	require.NoError(t, err)

	data := w.state.encodeState()

	var pb cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(data, &pb))

	// Existing handles obtained BEFORE FromProto must see the restored state immediately.
	restored, rPos, rSimple := newWireWorld(t)
	require.NoError(t, restored.state.fromProto(&pb))

	assert.Equal(t, data, restored.state.encodeState())

	gotPos, ok := rPos.Get(e0)
	require.True(t, ok)
	assert.Equal(t, wirePos{X: 3, Y: 4}, *gotPos)

	gotSimple, ok := rSimple.Get(e0)
	require.True(t, ok)
	assert.Equal(t, testutils.SimpleComponent{Value: 11}, *gotSimple)

	// Component registration order may differ across builds; names remain the restore key.
	reordered := newBareWorld()
	oSimple, err := reordered.tryRegisterComponent[testutils.SimpleComponent]()
	require.NoError(t, err)
	oPos, err := reordered.tryRegisterComponent[wirePos]()
	require.NoError(t, err)
	require.NoError(t, reordered.state.fromProto(&pb))

	p2, ok := oPos.Get(e0)
	require.True(t, ok)
	assert.Equal(t, wirePos{X: 3, Y: 4}, *p2)

	s2, ok := oSimple.Get(e0)
	require.True(t, ok)
	assert.Equal(t, testutils.SimpleComponent{Value: 11}, *s2)
}

func TestSnapshotWireFreeListSurvives(t *testing.T) {
	t.Parallel()

	w, _, _ := newWireWorld(t)
	ids := make([]EntityID, 4)

	for i := range ids {
		ids[i] = w.Create()
	}

	require.True(t, w.Destroy(ids[2]))
	require.True(t, w.Destroy(ids[0]))

	var pb cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(w.state.encodeState(), &pb))

	restored, _, _ := newWireWorld(t)
	require.NoError(t, restored.state.fromProto(&pb))

	assert.Equal(t, w.Create(), restored.Create())
	assert.Equal(t, w.Create(), restored.Create())
	assert.Equal(t, w.Create(), restored.Create())

	for _, eid := range ids {
		assert.Equal(t, w.Alive(eid), restored.Alive(eid))
	}
}

func TestSnapshotWireRestoresMostlyFreeTable(t *testing.T) {
	t.Parallel()

	w, pos, _ := newWireWorld(t)
	keep := w.Create()
	_, err := pos.Set(keep, wirePos{X: 1, Y: 2})
	require.NoError(t, err)

	ids := make([]EntityID, 64)
	for i := range ids {
		ids[i] = w.Create()
	}

	for _, eid := range ids {
		require.True(t, w.Destroy(eid))
	}

	data, err := w.Snapshot()
	require.NoError(t, err)

	restored, restoredPos, _ := newWireWorld(t)
	require.NoError(t, restored.Restore(data), "every snapshot the world writes must restore")

	got, ok := restoredPos.Get(keep)
	require.True(t, ok)
	assert.Equal(t, wirePos{X: 1, Y: 2}, *got)

	for range 3 {
		assert.Equal(t, w.Create(), restored.Create())
	}

	require.NoError(t, restored.state.checkWorld())
}

func TestSnapshotWireDroppedComponent(t *testing.T) {
	t.Parallel()

	old, pos, _ := newWireWorld(t)
	e := old.Create()
	_, err := pos.Set(e, wirePos{X: 1, Y: 2})
	require.NoError(t, err)

	var pb cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(old.state.encodeState(), &pb))
	require.Contains(t, pb.GetComponents(), testutils.SimpleComponent{}.Name())

	dropped := newBareWorld()
	dPos, err := dropped.tryRegisterComponent[wirePos]()
	require.NoError(t, err)

	require.NoError(t, dropped.state.fromProto(&pb))

	got, ok := dPos.Get(e)
	require.True(t, ok)
	assert.Equal(t, wirePos{X: 1, Y: 2}, *got)
}

func TestSnapshotWireDroppedComponentInUse(t *testing.T) {
	t.Parallel()

	old, pos, simple := newWireWorld(t)
	e := old.Create()
	_, err := pos.Set(e, wirePos{X: 1})
	require.NoError(t, err)
	_, err = simple.Set(e, testutils.SimpleComponent{Value: 5})
	require.NoError(t, err)

	var pb cardinalv1.WorldState
	require.NoError(t, proto.Unmarshal(old.state.encodeState(), &pb))

	dropped := newBareWorld()
	_, err = dropped.tryRegisterComponent[wirePos]()
	require.NoError(t, err)

	err = dropped.state.fromProto(&pb)
	require.Error(t, err)
	assert.Contains(t, err.Error(), testutils.SimpleComponent{}.Name())
}

func TestSnapshotWireRejectsBadInputAtomically(t *testing.T) {
	t.Parallel()

	cases := map[string]*cardinalv1.WorldState{
		"nil message": nil,
		"unknown component": {
			NextId:      1,
			Generations: []uint32{1},
			Components:  []string{"nope"},
			Entities:    []*cardinalv1.Entity{{Id: wireID(0, 1), Components: []uint32{0}, Payloads: [][]byte{{0x80}}}},
		},
		"duplicate name in table": {
			NextId:      1,
			Generations: []uint32{1},
			Components:  []string{"wire_pos", "wire_pos"},
		},
		"entities not ascending": {
			NextId:      3,
			Generations: []uint32{1, 1, 1},
			Entities:    []*cardinalv1.Entity{{Id: wireID(2, 1)}, {Id: wireID(1, 1)}},
		},
		"fewer generations than next_id": {
			NextId:      2,
			Generations: []uint32{1},
		},
		"entity generation differs from its index": {
			NextId:      1,
			Generations: []uint32{2},
			Entities:    []*cardinalv1.Entity{{Id: wireID(0, 3)}},
		},
		"an index with generation 0": {
			NextId:      1,
			Generations: []uint32{0},
		},
		"huge next_id without generations": {
			NextId: math.MaxUint32,
		},
		"more entities than next_id allows": {
			NextId:      1,
			Generations: []uint32{1},
			Entities:    []*cardinalv1.Entity{{Id: wireID(0, 1)}, {Id: wireID(0, 1)}},
		},
		"entity above next_id": {
			NextId:      1,
			Generations: []uint32{1},
			Entities:    []*cardinalv1.Entity{{Id: wireID(5, 1)}},
		},
		"index outside table": {
			NextId:      1,
			Generations: []uint32{1},
			Components:  []string{"wire_pos"},
			Entities:    []*cardinalv1.Entity{{Id: wireID(0, 1), Components: []uint32{3}, Payloads: [][]byte{{0x80}}}},
		},
		"payload count mismatch": {
			NextId:      1,
			Generations: []uint32{1},
			Components:  []string{"wire_pos"},
			Entities:    []*cardinalv1.Entity{{Id: wireID(0, 1), Components: []uint32{0}, Payloads: [][]byte{}}},
		},
		"corrupt payload after valid entity": {
			NextId:      2,
			Generations: []uint32{1, 1},
			Components:  []string{"wire_pos"},
			Entities: []*cardinalv1.Entity{
				{Id: wireID(0, 1), Components: []uint32{0}, Payloads: [][]byte{{0x80}}},
				{Id: wireID(1, 1), Components: []uint32{0}, Payloads: [][]byte{{0xc1}}},
			},
		},
	}

	for name, pb := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w, pos, _ := newWireWorld(t)
			e := w.Create()
			_, err := pos.Set(e, wirePos{X: 12, Y: 34})
			require.NoError(t, err)

			before := w.state.encodeState()

			require.Error(t, w.state.fromProto(pb))
			assert.Equal(t, before, w.state.encodeState(), "restore must be atomic")
			assert.True(t, w.Alive(e))
			got, ok := pos.Get(e)
			require.True(t, ok)
			assert.Equal(t, wirePos{X: 12, Y: 34}, *got)
			require.NoError(t, w.state.checkWorld())
		})
	}
}

type unencodablePayload struct{ Value int } //nolint:recvcheck // msgpack encodes value, decodes pointer.

func (unencodablePayload) Name() string { return "unencodable_payload" }

func (unencodablePayload) EncodeMsgpack(*msgpack.Encoder) error { return errors.New("cannot encode") }

func (*unencodablePayload) DecodeMsgpack(*msgpack.Decoder) error { return errors.New("cannot decode") }

func TestWorldState_ToProtoEncodeFailure(t *testing.T) {
	t.Parallel()

	w, pos, _ := newWireWorld(t)
	badStore, err := w.tryRegisterComponent[unencodablePayload]()
	require.NoError(t, err)

	good := w.Create()
	_, err = pos.Set(good, wirePos{X: 7})
	require.NoError(t, err)

	bad := w.Create()
	_, err = badStore.Set(bad, unencodablePayload{Value: 1})
	require.NoError(t, err)

	pb, err := w.state.toProto()
	require.Error(t, err)
	assert.Nil(t, pb)
	require.NoError(t, w.state.checkWorld())
}
