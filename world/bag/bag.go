// Package bag provides an optional entity-bag built on [world.ID] and paged insertion-ordered
// [world.Map] tables.
//
// Games with many component tables per entity (such as Rampage) use [Bag] for cascade teardown on
// [Bag.Destroy], deterministic insertion-order iteration, stable Mut pointers within a tick, and
// single-call snapshot encoding via [Bag.Encode] / [Bag.Decode], without baking ECS into core world.
package bag

import (
	"errors"
	"fmt"
	"io"
	"iter"
	"unsafe"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
)

var (
	// ErrDuplicateTable reports two bag tables registered with the same snapshot name.
	ErrDuplicateTable = errors.New("bag: duplicate table name")
	// ErrCorruptSnapshot reports malformed bytes passed to [Bag.Decode].
	ErrCorruptSnapshot = errors.New("bag: corrupt snapshot")
)

type tableHandle interface {
	name() string
	cascade(id world.ID)
	compact()
	clear()
	encodeRows(dst []byte) ([]byte, error)
	decodeRows(r *msgpack.Reader) error
}

// Bag tracks live entity IDs and cascades [Bag.Destroy] across every [Table] registered on it.
type Bag struct {
	alive     *world.Map[world.ID, struct{}]
	tables    []tableHandle
	byName    map[string]tableHandle
	onDestroy []func(world.ID)
}

// New creates a [Bag] and attaches its commit-compaction and reset hooks to reg.
func New(reg *world.Registry) *Bag {
	b := &Bag{
		alive:  world.NewMap[world.ID, struct{}](nil),
		byName: make(map[string]tableHandle),
	}

	if reg != nil {
		reg.OnCommit(b.Compact)
		reg.OnReset(func(*world.Context) { b.Clear() })
	}

	return b
}

// Spawn allocates a new monotonic [world.ID] via ctx and marks it alive in the bag.
func (b *Bag) Spawn(ctx *world.Context) world.ID {
	id := ctx.NextID()
	b.alive.Set(id, struct{}{})

	return id
}

// Track marks an externally allocated [world.ID] as alive in the bag.
func (b *Bag) Track(id world.ID) {
	if id.IsZero() {
		return
	}

	b.alive.Set(id, struct{}{})
}

// Alive reports whether id is currently alive in the bag.
func (b *Bag) Alive(id world.ID) bool {
	return b.alive.Has(id)
}

// Len returns the number of live entity IDs in the bag.
func (b *Bag) Len() int {
	return b.alive.Len()
}

// All iterates over all live entity IDs in insertion order.
func (b *Bag) All() iter.Seq[world.ID] {
	return func(yield func(world.ID) bool) {
		for id := range b.alive.All() {
			if !yield(id) {
				return
			}
		}
	}
}

// OnDestroy registers a hook invoked whenever [Bag.Destroy] destroys a live entity ID.
func (b *Bag) OnDestroy(fn func(world.ID)) {
	if fn != nil {
		b.onDestroy = append(b.onDestroy, fn)
	}
}

// Destroy marks id dead immediately (tombstone until commit compaction), removes its rows from
// every registered [Table], and calls all [Bag.OnDestroy] hooks. Destroying a dead or unknown ID
// is a no-op and returns false.
func (b *Bag) Destroy(id world.ID) bool {
	if !b.alive.Delete(id) {
		return false
	}

	for _, t := range b.tables {
		t.cascade(id)
	}

	for _, fn := range b.onDestroy {
		fn(id)
	}

	return true
}

// Compact compacts tombstoned entries in insertion order across the bag and all registered tables.
func (b *Bag) Compact() {
	b.alive.Compact()

	for _, t := range b.tables {
		t.compact()
	}
}

// Clear removes all live entity IDs and all rows from every registered table.
func (b *Bag) Clear() {
	b.alive.Clear()

	for _, t := range b.tables {
		t.clear()
	}
}

// Encode writes the bag's live entity IDs and all registered tables as MessagePack to w.
func (b *Bag) Encode(w io.Writer) error {
	var buf []byte

	buf = msgpack.AppendArrayHeader(buf, 2)

	buf = msgpack.AppendArrayHeader(buf, b.alive.Len())
	for id := range b.alive.All() {
		buf = msgpack.AppendUint(buf, uint64(id))
	}

	buf = msgpack.AppendArrayHeader(buf, len(b.tables))
	for _, t := range b.tables {
		rows, err := t.encodeRows(nil)
		if err != nil {
			return fmt.Errorf("bag: encode table %q: %w", t.name(), err)
		}

		buf = msgpack.AppendArrayHeader(buf, 2)
		buf = msgpack.AppendString(buf, t.name())
		buf = msgpack.AppendBytes(buf, rows)
	}

	_, err := w.Write(buf)

	return err
}

// Decode restores the bag's live entity IDs and all registered tables from r.
func (b *Bag) Decode(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("bag: read snapshot: %w", err)
	}

	b.Clear()

	rd := msgpack.NewReader(raw)
	if n, err := rd.ReadArrayLen(); err != nil || n != 2 {
		return fmt.Errorf("%w: bad header", ErrCorruptSnapshot)
	}

	aliveCount, err := rd.ReadArrayLen()
	if err != nil {
		return fmt.Errorf("%w: alive list: %w", ErrCorruptSnapshot, err)
	}

	for range aliveCount {
		id, err := rd.ReadUint()
		if err != nil {
			return fmt.Errorf("%w: alive id: %w", ErrCorruptSnapshot, err)
		}

		b.alive.Set(world.ID(id), struct{}{})
	}

	return b.decodeTables(&rd)
}

func (b *Bag) decodeTables(rd *msgpack.Reader) error {
	tableCount, err := rd.ReadArrayLen()
	if err != nil {
		return fmt.Errorf("%w: table count: %w", ErrCorruptSnapshot, err)
	}

	for range tableCount {
		if pair, err := rd.ReadArrayLen(); err != nil || pair != 2 {
			return fmt.Errorf("%w: table entry", ErrCorruptSnapshot)
		}

		name, err := rd.ReadString()
		if err != nil {
			return fmt.Errorf("%w: table name: %w", ErrCorruptSnapshot, err)
		}

		sec, err := rd.ReadBytesView()
		if err != nil {
			return fmt.Errorf("%w: table %q bytes: %w", ErrCorruptSnapshot, name, err)
		}

		if t, ok := b.byName[name]; ok {
			sr := msgpack.NewReader(sec)
			if err := t.decodeRows(&sr); err != nil {
				return fmt.Errorf("bag: decode table %q: %w", name, err)
			}
		}
	}

	return nil
}

// Table is an unsynced component table owned by a [Bag], backed by paged insertion-ordered
// tombstone storage.
type Table[T any] struct {
	s *tableStore[T]
}

// NewTable registers a component table of type T on b under unique snapshot name.
// Panics if name is empty or duplicated on b.
func NewTable[T any](b *Bag, name string) Table[T] {
	if name == "" {
		panic("bag: empty table name")
	}

	if _, dup := b.byName[name]; dup {
		panic(fmt.Sprintf("%v: %q", ErrDuplicateTable, name))
	}

	s := &tableStore[T]{
		bag:   b,
		label: name,
		rows:  world.NewMap[world.ID, T](nil),
	}
	b.tables = append(b.tables, s)
	b.byName[name] = s

	return Table[T]{s: s}
}

// Len returns the number of live rows.
func (t Table[T]) Len() int { return t.s.rows.Len() }

// Has reports whether id has a row.
func (t Table[T]) Has(id world.ID) bool { return t.s.rows.Has(id) }

// Get returns a copy of id's row and whether it exists.
func (t Table[T]) Get(id world.ID) (T, bool) { return t.s.rows.Get(id) }

// Mut returns a stable pointer to id's row (valid until end-of-tick compaction).
func (t Table[T]) Mut(id world.ID) (*T, bool) { return t.s.rows.Mut(id) }

// Set writes id's row. If id is not alive in the bag, the write is ignored.
func (t Table[T]) Set(id world.ID, v T) {
	if !t.s.bag.Alive(id) {
		return
	}

	t.s.rows.Set(id, v)
}

// Delete removes id's row (tombstone until commit compaction).
func (t Table[T]) Delete(id world.ID) bool { return t.s.rows.Delete(id) }

// All iterates over all live rows in deterministic insertion order.
func (t Table[T]) All() iter.Seq2[world.ID, T] { return t.s.rows.All() }

type tableStore[T any] struct {
	bag   *Bag
	label string
	rows  *world.Map[world.ID, T]
	coder *msgpack.Coder
}

func (s *tableStore[T]) name() string        { return s.label }
func (s *tableStore[T]) cascade(id world.ID) { s.rows.Delete(id) }
func (s *tableStore[T]) compact()            { s.rows.Compact() }
func (s *tableStore[T]) clear()              { s.rows.Clear() }

func (s *tableStore[T]) ensureCoder() (*msgpack.Coder, error) {
	if s.coder != nil {
		return s.coder, nil
	}

	c, err := msgpack.CompileTyped[T]()
	if err != nil {
		return nil, err
	}

	s.coder = c

	return c, nil
}

func (s *tableStore[T]) encodeRows(dst []byte) ([]byte, error) {
	c, err := s.ensureCoder()
	if err != nil {
		return nil, err
	}

	dst = msgpack.AppendArrayHeader(dst, s.rows.Len())
	for id, val := range s.rows.All() {
		v := val
		dst = msgpack.AppendArrayHeader(dst, 2)
		dst = msgpack.AppendUint(dst, uint64(id))
		dst = c.Append(dst, unsafe.Pointer(&v))
	}

	return dst, nil
}

func (s *tableStore[T]) decodeRows(r *msgpack.Reader) error {
	c, err := s.ensureCoder()
	if err != nil {
		return err
	}

	n, err := r.ReadArrayLen()
	if err != nil {
		return err
	}

	for range n {
		if pair, err := r.ReadArrayLen(); err != nil || pair != 2 {
			return ErrCorruptSnapshot
		}

		id, err := r.ReadUint()
		if err != nil {
			return err
		}

		var v T
		if err := c.DecodeFrom(r, unsafe.Pointer(&v)); err != nil {
			return err
		}

		s.rows.Set(world.ID(id), v)
	}

	return nil
}
