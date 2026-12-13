package world_test

// Helpers shared by the independent M1 review tests (lane m1r): review_findings_test.go holds the
// tests that are expected to FAIL on base 31f50a61, review_checks_test.go the ones that pass.
// Everything here uses the exported API only and the name prefix rv.

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/world"
)

// rvRow is one table row as a reader of View sees it.
type rvRow struct {
	E world.Entity
	V any
}

// rvState is a shard's whole state read through View, without the digest. Two shards hold the same
// state exactly when their rvStates are deeply equal.
type rvState struct {
	Tick    world.TickNum
	Slots   []world.EntitySlot
	Free    []uint32
	Tables  map[string][]rvRow
	Singles map[string]any
}

func rvStateOf(s *world.World) rvState {
	view := s.View()
	out := rvState{
		Tick:    view.Tick(),
		Slots:   make([]world.EntitySlot, 0, view.EntitySlots()),
		Free:    append([]uint32{}, view.FreeList()...),
		Tables:  map[string][]rvRow{},
		Singles: map[string]any{},
	}

	for i := range view.EntitySlots() {
		out.Slots = append(out.Slots, view.EntitySlot(i))
	}

	for i := range view.Tables() {
		tbl := view.Table(i)
		rows := make([]rvRow, 0, tbl.Len())

		for j := range tbl.Len() {
			e, ptr := tbl.Row(j)
			rows = append(rows, rvRow{E: e, V: reflect.NewAt(tbl.Entry().Type, ptr).Elem().Interface()})
		}

		out.Tables[tbl.Entry().Name] = rows
	}

	for i := range view.Singletons() {
		entry, ptr := view.Singleton(i)
		out.Singles[entry.Name] = reflect.NewAt(entry.Type, ptr).Elem().Interface()
	}

	return out
}

func rvEnt(index, gen uint32) world.Entity {
	return world.Entity(uint64(index)<<32 | uint64(gen))
}

func rvShard(t *testing.T, mods ...world.ModuleDef) *world.World {
	t.Helper()

	s, err := world.NewWithOptions(world.Options{}, mods...)
	require.NoError(t, err)

	return s
}

func rvSpawn(t *testing.T, s *world.World, owner world.Identity, comps ...any) world.Entity {
	t.Helper()

	e, err := s.Spawn(owner, comps...)
	require.NoError(t, err)

	return e
}

// rvPanicOf runs f and returns what it panicked with, or nil.
func rvPanicOf(f func()) any {
	var recovered any

	func() {
		defer func() { recovered = recover() }()

		f()
	}()

	return recovered
}

// rvInputs builds a TickInput of commands from one player.
func rvInputs(bodies ...any) world.TickInput {
	in := world.TickInput{}
	for i, body := range bodies {
		in.Inputs = append(in.Inputs, world.Input{Sender: "p:rv", Seq: uint64(i + 1), Body: body})
	}

	return in
}

// rvCodes copies the reply codes out of a result, whose slices the next tick reuses.
func rvCodes(res world.TickResult) []world.ReplyCode {
	out := make([]world.ReplyCode, len(res.Replies))
	for i, reply := range res.Replies {
		out[i] = reply.Code
	}

	return out
}

// rvHP is the plain-data component most review tests write.
type rvHP struct{ V int64 }

// rvSource is a hand-built StateSource.
type rvSource struct {
	tick  world.TickNum
	count int // what EntitySlots claims
	slots []world.EntitySlot
	free  []uint32
	rows  map[string][]rvRow
}

func (r *rvSource) Tick() world.TickNum               { return r.tick }
func (*rvSource) InitPending() bool                   { return false }
func (*rvSource) SpawnSeq() uint64                    { return 0 }
func (r *rvSource) EntitySlots() int                  { return r.count }
func (r *rvSource) EntitySlot(i int) world.EntitySlot { return r.slots[i] }
func (r *rvSource) FreeList() []uint32                { return r.free }

func (r *rvSource) LoadTable(entry *world.SchemaEntry, into *world.TableLoader) error {
	for _, row := range r.rows[entry.Name] {
		reflect.NewAt(entry.Type, into.Append(row.E)).Elem().Set(reflect.ValueOf(row.V))
	}

	return nil
}

func (*rvSource) LoadSingleton(*world.SchemaEntry, *world.SingletonLoader) error { return nil }

func (*rvSource) LoadQueue(*world.SchemaEntry, *world.QueueLoader) error { return nil }
