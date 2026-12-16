package world

import (
	"fmt"
	"iter"
	"math"
	"reflect"
	"slices"
)

// Component declares a table keyed by Entity. Rows die with their entity.
// It takes a Visibility and SyncEvery.
func Component[T any](opts ...Option) Part {
	return componentPart[T]{opts: slices.Clone(opts)}
}

type componentPart[T any] struct {
	opts []Option
}

func (componentPart[T]) part() {}

func (p componentPart[T]) install(b *worldBuilder, module moduleRef, _ *StageName) error {
	entry, plan, err := declare[T](b, module, KindComponent, p.opts)
	if err != nil {
		return err
	}

	s := b.world
	if len(s.tables) >= math.MaxUint16 {
		return fmt.Errorf("%w: too many component tables", ErrInvalidType)
	}

	tbl := newTable[T](entry, len(s.tables), plan, s.tx, s.ents)
	s.tables = append(s.tables, tbl)
	s.tablesByType[entry.Type] = tbl
	s.ents.tables = s.tables

	return nil
}

// Read is read-only access to a component table.
type Read[T any] struct {
	tbl *table[T]
}

// Get returns e's row, or (zero, false) if e has none.
func (r Read[T]) Get(e Entity) (T, bool) {
	return r.tbl.get(e)
}

// Has reports whether e has a row in the table.
func (r Read[T]) Has(e Entity) bool {
	return r.tbl.find(e) >= 0
}

// All iterates every row in dense order: insertion order, except that when a tick commits each
// deleted row's place is taken by the table's last row. The order is the same in every run. Rows
// deleted during the loop are skipped; rows inserted during it are not visited.
func (r Read[T]) All() iter.Seq2[Entity, T] {
	return r.tbl.all()
}

// Len returns the number of rows in the table. It is O(1).
func (r Read[T]) Len() int {
	return r.tbl.live
}

// Of yields the rows held by the live children of parent, in the order the children were spawned:
// the DoTs on a monster, the items in a bag. It costs time in the number of children parent has,
// whatever the size of the table. Destroying a child or deleting its row during the loop is safe;
// children spawned during it are not visited.
func (r Read[T]) Of(parent Entity) iter.Seq2[Entity, T] {
	return r.tbl.of(parent)
}

// FirstOwnedBy returns the first live entity owned by id with a row in this
// table, the row, and whether one was found. Like [Entities.OwnedBy], it
// follows spawn order, includes children and only visits this owner's entities.
func (r Read[T]) FirstOwnedBy(id Identity) (Entity, T, bool) {
	for e := range r.tbl.ents.ownedBy(id) {
		if row, ok := r.Get(e); ok {
			return e, row, true
		}
	}

	var zero T

	return 0, zero, false
}

func (Read[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.world)
	if err != nil {
		return err
	}

	b.access.addRead(tbl.entry)
	field.Set(reflect.ValueOf(Read[T]{tbl: tbl}))

	return nil
}

// Write is read-write access to a component table.
type Write[T any] struct {
	Read[T]
}

// Mut returns a pointer to e's row, valid until the system returns, or nil if e has no row.
// Calling Mut does not by itself mark the row changed: a row is reported in the tick's ChangeSet
// only if its value at commit differs from its value when the tick started.
//
// In a system that holds [Cmds], the savepoint of every command saves a copy of each row the
// system has taken through Mut so far, because the system may still write through the pointer.
// A command loop that takes Mut on a different row in each command therefore copies rows in
// proportion to the square of the number of commands. Use [Write.Update], or Get and Set, there.
func (w Write[T]) Mut(e Entity) *T {
	return w.tbl.mut(e)
}

// Update calls f with a pointer to e's row and reports whether e has a row; when it has none, f
// is not called. The pointer is good only until f returns: keep no copy of it.
//
// Inside a command, Update saves the row once for the command's savepoint, as Set does, and the
// savepoints of later commands do not save it again: in a command loop it costs what Get and Set
// cost, not what Mut costs. A rejected command undoes what f wrote, like any other write. Calling
// [Cmds.Each] from f panics.
func (w Write[T]) Update(e Entity, f func(row *T)) bool {
	return w.tbl.update(e, f)
}

// Set inserts or replaces e's row. If e is not alive, Set does nothing.
func (w Write[T]) Set(e Entity, v T) {
	w.tbl.set(e, v)
}

// Delete makes e's row absent to every later read, in this system and the ones after it. The row
// is physically removed when the tick commits, so deleting during All is safe.
func (w Write[T]) Delete(e Entity) {
	w.tbl.del(e)
}

// Urgent records that e's row must reach clients this tick even if the table is declared with
// SyncEvery. The mark lasts for the tick.
func (w Write[T]) Urgent(e Entity) {
	w.tbl.markUrgent(e)
}

func (Write[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.world)
	if err != nil {
		return err
	}

	b.access.addWrite(tbl.entry)
	field.Set(reflect.ValueOf(Write[T]{Read[T]{tbl: tbl}}))

	return nil
}

// Removed reads the rows of a component table that were deleted earlier in the current tick, by
// Delete or because their entity was destroyed, by this system or one that ran before it. It is
// how a system reacts to a removal without the remover having to announce it: release what the
// row referred to, tell a client what ended.
type Removed[T any] struct {
	tbl *table[T]
}

// All yields each row deleted so far this tick with the value it last held, in the order the rows
// were first deleted. A row that was set again after its delete is not yielded. Rows deleted
// while the loop runs are not visited.
func (r Removed[T]) All() iter.Seq2[Entity, T] {
	return r.tbl.removed()
}

func (Removed[T]) bindField(b *systemBinder, field reflect.Value) error {
	tbl, err := lookupTable[T](b.world)
	if err != nil {
		return err
	}

	b.access.addRead(tbl.entry)
	field.Set(reflect.ValueOf(Removed[T]{tbl: tbl}))

	return nil
}

func lookupTable[T any](s *World) (*table[T], error) {
	goType := reflect.TypeFor[T]()

	raw, ok := s.tablesByType[goType]
	if !ok {
		return nil, fmt.Errorf("%w: component %s", ErrUndeclaredType, goType.String())
	}

	tbl, ok := raw.(*table[T])
	if !ok {
		return nil, fmt.Errorf("%w: component %s type mismatch", ErrInvalidType, goType.String())
	}

	return tbl, nil
}
