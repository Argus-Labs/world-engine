package snapshot

import (
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/world"
)

// field is one field of a protobuf message, as fields hands it out.
type field struct {
	num int
	typ protowire.Type
	// v is the value of a varint field.
	v uint64
	// data is the contents of a length-delimited field. It aliases the message.
	data []byte
}

// fields calls fn for each varint and length-delimited field of a protobuf message. Fields of
// other wire types are skipped.
func fields(b []byte, fn func(f field) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("%w: %w", errField, protowire.ParseError(n))
		}

		b = b[n:]
		f := field{num: int(num), typ: typ}

		switch typ { //nolint:exhaustive // every other wire type is skipped
		case protowire.VarintType:
			f.v, n = protowire.ConsumeVarint(b)
		case protowire.BytesType:
			f.data, n = protowire.ConsumeBytes(b)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}

		if n < 0 {
			return fmt.Errorf("%w: field %d: %w", errField, num, protowire.ParseError(n))
		}

		b = b[n:]

		if typ != protowire.VarintType && typ != protowire.BytesType {
			continue
		}

		if err := fn(f); err != nil {
			return err
		}
	}

	return nil
}

// bytes returns the contents of a length-delimited field.
func (f field) bytes() ([]byte, error) {
	if f.typ != protowire.BytesType {
		return nil, fmt.Errorf("%w: field %d has wire type %d", errField, f.num, f.typ)
	}

	return f.data, nil
}

// varint returns the value of a varint field.
func (f field) varint() (uint64, error) {
	if f.typ != protowire.VarintType {
		return 0, fmt.Errorf("%w: field %d has wire type %d", errField, f.num, f.typ)
	}

	return f.v, nil
}

// uint32 returns the value of a varint field that holds a uint32.
func (f field) uint32() (uint32, error) {
	v, err := f.varint()
	if err == nil && v > math.MaxUint32 {
		err = fmt.Errorf("%w: field %d: %d overflows uint32", errField, f.num, v)
	}

	return uint32(v), err //nolint:gosec // checked above
}

// varints appends the values of a repeated integer field to dst: one value for an unpacked
// element, every value of a packed one.
func varints(dst []uint64, f field) ([]uint64, error) {
	if f.typ == protowire.VarintType {
		return append(dst, f.v), nil
	}

	data := f.data
	for len(data) > 0 {
		x, n := protowire.ConsumeVarint(data)
		if n < 0 {
			return dst, fmt.Errorf("%w: field %d: %w", errField, f.num, protowire.ParseError(n))
		}

		dst = append(dst, x)
		data = data[n:]
	}

	return dst, nil
}

// varints32 is varints for a field of uint32.
func varints32(dst []uint32, f field) ([]uint32, error) {
	start := len(dst)

	wide, err := varints(nil, f)
	if err != nil {
		return dst, err
	}

	for _, x := range wide {
		if x > math.MaxUint32 {
			return dst[:start], fmt.Errorf("%w: field %d: %d overflows uint32", errField, f.num, x)
		}

		dst = append(dst, uint32(x))
	}

	return dst, nil
}

// read parses the Snapshot message.
func (s *Snapshot) read(msg []byte) error {
	var sawHeader bool

	err := fields(msg, func(f field) error {
		if f.num == snapInitPending {
			v, err := f.varint()
			s.initPending = v != 0

			return err
		}

		data, err := f.bytes()
		if err != nil {
			return err
		}

		switch f.num {
		case snapHeader:
			if sawHeader {
				return fmt.Errorf("%w: two headers", errField)
			}

			sawHeader = true

			return s.readHeader(data)
		case snapEntities:
			return s.readEntities(data)
		case snapTables, snapSingletons, snapTimers, snapOutboxes:
			return s.readSection(f.num, data)
		case snapCustom:
			return s.readCustom(data)
		case snapSessionMemory:
			s.sessionMemory = data
		}

		return nil
	})
	if err != nil {
		return err
	}

	if !sawHeader {
		return fmt.Errorf("%w: no header", errField)
	}

	return nil
}

func (s *Snapshot) readHeader(msg []byte) error {
	h := &s.header

	err := fields(msg, func(f field) error {
		var err error

		switch f.num {
		case headerFormat:
			h.Format, err = f.uint32()
		case headerEpoch:
			h.ProtocolEpoch, err = f.uint32()
		case headerSchemaHash:
			h.SchemaHash, err = f.bytes()
		case headerTick:
			var v uint64

			v, err = f.varint()
			h.Tick = world.TickNum(v)
		case headerLockText:
			var text []byte

			text, err = f.bytes()
			s.lockText = string(text)
		case headerLockRevision:
			h.LockRevision, err = f.varint()
		case headerStreamEpoch:
			h.StreamEpoch, err = f.varint()
		}

		return err
	})
	if err != nil {
		return fmt.Errorf("header: %w", err)
	}

	switch {
	case h.Format == 0:
		return fmt.Errorf("%w: the header has no format", errField)
	case h.Format > Format:
		return fmt.Errorf("%w: format %d, and this build reads format %d", ErrFormat, h.Format, Format)
	}

	return nil
}

// entityColumns is the EntityStore message, column by column.
type entityColumns struct {
	generations, states, ownerRefs, free, parentIndexes, parentGens []uint32
	owners                                                          []string
	spawnSeqs                                                       []uint64
	spawnSeq                                                        uint64
}

func (s *Snapshot) readEntities(msg []byte) error {
	var c entityColumns

	err := fields(msg, func(f field) error {
		var err error

		switch f.num {
		case storeGenerations:
			c.generations, err = varints32(c.generations, f)
		case storeStates:
			c.states, err = varints32(c.states, f)
		case storeOwners:
			var owner []byte

			owner, err = f.bytes()
			c.owners = append(c.owners, string(owner))
		case storeOwnerRefs:
			c.ownerRefs, err = varints32(c.ownerRefs, f)
		case storeFree:
			c.free, err = varints32(c.free, f)
		case storeParentIndex:
			c.parentIndexes, err = varints32(c.parentIndexes, f)
		case storeParentGen:
			c.parentGens, err = varints32(c.parentGens, f)
		case storeSpawnSeqs:
			c.spawnSeqs, err = varints(c.spawnSeqs, f)
		case storeSpawnSeq:
			c.spawnSeq, err = f.varint()
		}

		return err
	})
	if err != nil {
		return fmt.Errorf("entity store: %w", err)
	}

	if err := c.check(); err != nil {
		return err
	}

	s.free = c.free
	s.spawnSeq = c.spawnSeq
	s.slots = make([]world.EntitySlot, len(c.generations))

	for i := range s.slots {
		if err := c.slot(i, &s.slots[i]); err != nil {
			return err
		}
	}

	return nil
}

// check verifies that the columns have one entry per slot, the optional ones none at all.
func (c *entityColumns) check() error {
	n := len(c.generations)

	if len(c.states) != n {
		return fmt.Errorf("%w: entity store has %d slots and %d states", errField, n, len(c.states))
	}

	for _, col := range []struct {
		name string
		got  int
	}{
		{"owner refs", len(c.ownerRefs)},
		{"parent indexes", len(c.parentIndexes)},
		{"parent generations", len(c.parentGens)},
		{"spawn numbers", len(c.spawnSeqs)},
	} {
		if col.got != 0 && col.got != n {
			return fmt.Errorf("%w: entity store has %d slots and %d %s", errField, n, col.got, col.name)
		}
	}

	if len(c.parentIndexes) != len(c.parentGens) {
		return fmt.Errorf("%w: entity store parent columns differ in length", errField)
	}

	return nil
}

// slot fills in slot i from the columns.
func (c *entityColumns) slot(i int, slot *world.EntitySlot) error {
	slot.Generation = c.generations[i]

	switch c.states[i] {
	case slotAlive:
		slot.Alive = true
	case slotRetired:
		slot.Retired = true
	case slotFree:
	default:
		return fmt.Errorf("%w: slot %d has state %d", errField, i, c.states[i])
	}

	if len(c.ownerRefs) > 0 && c.ownerRefs[i] != 0 {
		ref := int(c.ownerRefs[i])
		if ref > len(c.owners) {
			return fmt.Errorf("%w: slot %d has owner %d of %d", errField, i, ref, len(c.owners))
		}

		slot.Owner = world.Identity(c.owners[ref-1])
	}

	if len(c.parentIndexes) > 0 && (c.parentIndexes[i] != 0 || c.parentGens[i] != 0) {
		slot.Parent = world.EntityFromSlot(c.parentIndexes[i], c.parentGens[i])
	}

	if len(c.spawnSeqs) > 0 {
		slot.Seq = c.spawnSeqs[i]
	}

	return nil
}

// columns is a TableState, SingletonState, TimerState or OutboxState message: a type ID and
// columns, by field number. Field 1 is always the type ID.
type columns struct {
	id      uint32
	ints    map[int][]uint64
	byteses map[int][][]byte
}

func readColumns(msg []byte) (columns, error) {
	c := columns{ints: make(map[int][]uint64), byteses: make(map[int][][]byte)}

	err := fields(msg, func(f field) error {
		var err error

		switch {
		case f.num == 1:
			c.id, err = f.uint32()
		case f.typ == protowire.BytesType:
			// A length-delimited field is a bytes or string element, or a packed integer
			// column: the caller knows which.
			c.byteses[f.num] = append(c.byteses[f.num], f.data)
		default:
			c.ints[f.num] = append(c.ints[f.num], f.v)
		}

		return err
	})

	return c, err
}

// uints returns the integer column num, unpacking packed elements.
func (c columns) uints(num int) ([]uint64, error) {
	values := c.ints[num]

	for _, packed := range c.byteses[num] {
		var err error

		values, err = varints(values, field{num: num, typ: protowire.BytesType, data: packed})
		if err != nil {
			return nil, err
		}
	}

	return values, nil
}

// uints32 is uints for a column of uint32.
func (c columns) uints32(num int) ([]uint32, error) {
	wide, err := c.uints(num)
	if err != nil {
		return nil, err
	}

	narrow := make([]uint32, len(wide))

	for i, x := range wide {
		if x > math.MaxUint32 {
			return nil, fmt.Errorf("%w: field %d: %d overflows uint32", errField, num, x)
		}

		narrow[i] = uint32(x)
	}

	return narrow, nil
}

// lengths checks that every column has n entries.
func lengths(what string, id uint32, n int, got ...int) error {
	for _, g := range got {
		if g != n {
			return fmt.Errorf("%w: %s %d has columns of %d and %d entries", errField, what, id, n, g)
		}
	}

	return nil
}

// readSection reads a table, singleton, timer store or outbox.
func (s *Snapshot) readSection(num int, msg []byte) error {
	c, err := readColumns(msg)
	if err != nil {
		return err
	}

	switch num {
	case snapTables:
		err = s.readTable(c)
	case snapSingletons:
		err = s.readSingleton(c)
	case snapTimers:
		err = s.readTimers(c)
	default:
		err = s.readOutbox(c)
	}

	return err
}

func (s *Snapshot) readTable(c columns) error {
	indexes, err := c.uints32(tableIndexes)
	if err != nil {
		return err
	}

	generations, err := c.uints32(tableGenerations)
	if err != nil {
		return err
	}

	t := &tableState{indexes: indexes, generations: generations, rows: c.byteses[tableRows]}

	if err := lengths("table", c.id, len(t.rows), len(indexes), len(generations)); err != nil {
		return err
	}

	if s.tables[c.id] != nil {
		return fmt.Errorf("%w: table %d appears twice", errField, c.id)
	}

	s.tables[c.id] = t

	return nil
}

func (s *Snapshot) readSingleton(c columns) error {
	values := c.byteses[singletonValue]
	if len(values) > 1 {
		return fmt.Errorf("%w: singleton %d has %d values", errField, c.id, len(values))
	}

	if s.singletons[c.id] != nil {
		return fmt.Errorf("%w: singleton %d appears twice", errField, c.id)
	}

	value := []byte{}
	if len(values) == 1 {
		value = values[0]
	}

	s.singletons[c.id] = value

	return nil
}

func (s *Snapshot) readTimers(c columns) error {
	fireTicks, err := c.uints(timerFireTicks)
	if err != nil {
		return err
	}

	seqs, err := c.uints(timerSeqs)
	if err != nil {
		return err
	}

	t := &timerState{fireTicks: fireTicks, seqs: seqs, payloads: c.byteses[timerPayloads]}

	if err := lengths("timer store", c.id, len(t.payloads), len(fireTicks), len(seqs)); err != nil {
		return err
	}

	if s.timers[c.id] != nil {
		return fmt.Errorf("%w: timer store %d appears twice", errField, c.id)
	}

	s.timers[c.id] = t

	return nil
}

func (s *Snapshot) readOutbox(c columns) error {
	epochs, err := c.uints(outboxEpochs)
	if err != nil {
		return err
	}

	ticks, err := c.uints(outboxTicks)
	if err != nil {
		return err
	}

	seqs, err := c.uints32(outboxSeqs)
	if err != nil {
		return err
	}

	o := &outboxState{epochs: epochs, ticks: ticks, seqs: seqs, payloads: c.byteses[outboxPayloads]}

	for _, a := range c.byteses[outboxAddresses] {
		o.addresses = append(o.addresses, string(a))
	}

	n := len(o.payloads)
	if err := lengths("outbox", c.id, n, len(epochs), len(ticks), len(seqs), len(o.addresses)); err != nil {
		return err
	}

	if s.outboxes[c.id] != nil {
		return fmt.Errorf("%w: outbox %d appears twice", errField, c.id)
	}

	s.outboxes[c.id] = o

	return nil
}

func (s *Snapshot) readCustom(msg []byte) error {
	var c world.CustomSection

	err := fields(msg, func(f field) error {
		var err error

		switch f.num {
		case customName:
			var name []byte

			name, err = f.bytes()
			c.Name = string(name)
		case customVersion:
			c.Version, err = f.uint32()
		case customPayload:
			c.Data, err = f.bytes()
		}

		return err
	})

	switch {
	case err != nil:
		return fmt.Errorf("custom section %q: %w", c.Name, err)
	case c.Name == "":
		return fmt.Errorf("%w: a custom section has no name", errField)
	}

	if _, dup := s.custom[c.Name]; dup {
		return fmt.Errorf("%w: custom section %q appears twice", errField, c.Name)
	}

	s.custom[c.Name] = c

	return nil
}
