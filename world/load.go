package world

import (
	"bytes"
	"reflect"
	"slices"
	"time"
	"unsafe"
)

// StateSource is a complete world state that Load can read: a decoded snapshot, or another world's
// [StateView]. Load asks it for the entity store first, then for each registered table, var, timer
// store, outbox and snapshotter, in registration order.
type StateSource interface {
	Tick() TickNum
	// InitPending reports whether the next tick runs Init first.
	InitPending() bool
	// StreamEpoch returns the epoch durable messages were being posted in.
	StreamEpoch() uint64
	// SpawnSeq returns how many spawn numbers have been issued. It is at least every live
	// EntitySlot's Seq.
	SpawnSeq() uint64
	EntitySlots() int
	EntitySlot(i int) EntitySlot
	// FreeList returns the free slot indexes in order, the next to be reused last.
	FreeList() []uint32
	// LoadTable appends the table's rows to into, in dense order. A source with no rows for the
	// table appends nothing.
	LoadTable(entry *SchemaEntry, into *TableLoader) error
	// LoadVar fills in the var's value. A source with no value for it does nothing, which leaves
	// the zero value.
	LoadVar(entry *SchemaEntry, into *VarLoader) error
	// LoadTimers appends the timer store's messages to into, in any order.
	LoadTimers(entry *SchemaEntry, into *TimersLoader) error
	// LoadOutbox appends the outbox's durable messages to into, in ID order.
	LoadOutbox(entry *SchemaEntry, into *OutboxLoader) error
	// LoadCustom returns the snapshotter's saved state, and false when the source has none.
	LoadCustom(name string) (CustomSection, bool, error)
}

// Load replaces the world's whole state with src, then runs every [Registry.OnRestore] hook and
// the game's [Restorer.OnRestore], and commits what they did without a tick. The tick number, the
// pending Init, the stream epoch, the entities and every store come from src; per-tick buffers are
// emptied.
//
// If src is not a valid state, Load returns an error wrapping [ErrInvalidState], and if a restore
// hook panics it returns the [*PanicError]. Either way the state is left half replaced and the
// world is halted: Load another state. A successful Load clears a halt.
func (w *World) Load(src StateSource) error {
	if err := w.enter(true); err != nil {
		return err
	}
	defer w.leave()

	switch own, ok := src.(StateView); {
	case src == nil:
		return errorf(ErrInvalidState, "nil source")
	case ok && own.w == w:
		return errorf(ErrInvalidState, "the source is a view of this world")
	}

	w.clearScratch()
	w.resetRequested = false
	w.snapshotNeeded = false

	if err := w.loadState(src); err != nil {
		w.halted = err
		return err
	}

	w.halted = nil

	return w.restore()
}

// loadState reads src, turning a panic in it into an error.
func (w *World) loadState(src StateSource) (err error) {
	w.loading = true

	defer func() {
		w.loading = false

		if r := recover(); r != nil {
			err = errorf(ErrInvalidState, "the source panicked: %v", r)
		}
	}()

	for _, q := range w.cmds {
		q.clearItems()
	}

	for _, q := range w.inputQueues {
		q.clearItems()
	}

	if err := w.ents.load(src); err != nil {
		return err
	}

	if err := w.loadStores(src); err != nil {
		return err
	}

	if err := w.loadOutboxes(src); err != nil {
		return err
	}

	for _, c := range w.customs {
		section, ok, err := src.LoadCustom(c.name)
		if err != nil {
			return err
		}

		if !ok {
			section = CustomSection{}
		}

		if err := c.load(section.Version, section.Data); err != nil {
			return errorf(ErrInvalidState, "%v", err)
		}
	}

	w.tick = src.Tick()
	w.initPending = src.InitPending()
	w.streamEpoch = src.StreamEpoch()

	return nil
}

func (w *World) loadStores(src StateSource) error {
	for _, t := range w.tables {
		t.clearRows()

		loader := TableLoader{t: t, w: w}
		if err := src.LoadTable(t.entryOf(), &loader); err != nil {
			return err
		}

		if loader.err != nil {
			return loader.err
		}

		t.settleLoad()
	}

	for _, v := range w.vars {
		v.zero()

		if err := src.LoadVar(v.entryOf(), &VarLoader{v: v}); err != nil {
			return err
		}

		v.settleLoad()
	}

	for _, s := range w.timers {
		s.clearItems()

		if err := src.LoadTimers(s.entry, &TimersLoader{s: s}); err != nil {
			return err
		}

		if err := s.settleLoad(); err != nil {
			return err
		}
	}

	return nil
}

// loadOutboxes replaces what every outbox holds with what src holds for it.
func (w *World) loadOutboxes(src StateSource) error {
	var ids []OutboxID

	for _, s := range w.outboxes {
		s.items = s.items[:0]

		loader := OutboxLoader{s: s, tick: src.Tick(), epoch: src.StreamEpoch()}
		if err := src.LoadOutbox(s.entry, &loader); err != nil {
			return err
		}

		if loader.err != nil {
			return loader.err
		}

		for _, item := range s.items {
			ids = append(ids, item.id)
		}
	}

	// An ID is the world's, not the outbox's: an acknowledgement names a message by it alone.
	slices.SortFunc(ids, OutboxID.Compare)

	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			return errorf(ErrInvalidState, "two outboxes hold a message with ID %s", ids[i])
		}
	}

	w.lastPost, w.posted = OutboxID{}, len(ids) > 0
	if w.posted {
		w.lastPost = ids[len(ids)-1]
	}

	w.acked = w.acked[:0]

	if w.limit != nil {
		w.limit.recount(w.outboxes)
	}

	return nil
}

// restore runs the restore hooks and commits what they did.
func (w *World) restore() error {
	w.begin(w.tick, time.Time{})

	rctx := &RestoreContext{Tick: w.tick, Entities: w.ctx.Entities, Log: w.log, w: w}

	err := w.protect("restore", func() {
		for _, hook := range w.onRestore {
			hook(rctx)
		}

		if r, ok := w.game.(Restorer); ok {
			r.OnRestore(&w.ctx)
		}
	})
	if err == nil {
		err = w.protect("commit", func() { w.commit(false) })
	}

	if err != nil {
		w.halted = err
	}

	return err
}

// TableLoader receives one table's rows during Load.
type TableLoader struct {
	t   anyTable
	w   *World
	err error
}

// Entry returns the schema entry of the table being loaded.
func (l *TableLoader) Entry() *SchemaEntry {
	return l.t.entryOf()
}

// Append adds a row for e and returns a pointer to its zero value, of type Entry().Type, for the
// caller to fill in, with Entry().Codec().Decode for instance. The pointer is valid until the next
// call on the loader.
func (l *TableLoader) Append(e Entity) unsafe.Pointer {
	if !l.accept(e) {
		// A place to write that is thrown away; Load reports the error.
		return reflect.New(l.t.entryOf().Type).UnsafePointer()
	}

	return l.t.appendRow(e)
}

// AppendCopy adds a row for e copied from src, which must point at a value of type Entry().Type.
// The copy shares no slice or map with src.
func (l *TableLoader) AppendCopy(e Entity, src unsafe.Pointer) {
	dst := l.Append(e)
	if l.err == nil {
		if err := deepCopy(l.t.entryOf(), dst, src); err != nil {
			l.err = errorf(ErrInvalidState, "table %s: %v", l.t.entryOf().Name, err)
		}
	}
}

func (l *TableLoader) accept(e Entity) bool {
	name := l.t.entryOf().Name

	switch {
	case l.err != nil:
		return false
	case !l.w.ents.alive(e):
		l.err = errorf(ErrInvalidState, "table %s has a row for %s, which is not alive", name, e)
	case l.t.hasRow(e):
		l.err = errorf(ErrInvalidState, "table %s has two rows for %s", name, e)
	}

	return l.err == nil
}

// VarLoader receives one var's value during Load.
type VarLoader struct {
	v anyVar
}

// Entry returns the schema entry of the var being loaded.
func (l *VarLoader) Entry() *SchemaEntry {
	return l.v.entryOf()
}

// Ptr returns a pointer to the var's value, of type Entry().Type, for the caller to fill in.
func (l *VarLoader) Ptr() unsafe.Pointer {
	return l.v.ptr()
}

// Copy sets the var's value from src, which must point at a value of type Entry().Type. The copy
// shares no slice or map with src.
func (l *VarLoader) Copy(src unsafe.Pointer) error {
	return l.v.loadCopy(src)
}

// TimersLoader receives one timer store's messages during Load.
type TimersLoader struct {
	s *timerStore
}

// Entry returns the schema entry of the timer store being loaded.
func (l *TimersLoader) Entry() *SchemaEntry {
	return l.s.entry
}

// Append adds a queued message. The payload is copied.
func (l *TimersLoader) Append(item TimerItem) {
	item.Payload = bytes.Clone(item.Payload)
	l.s.items = append(l.s.items, item)
}

// OutboxLoader receives one outbox's durable messages during Load, in ID order.
type OutboxLoader struct {
	s     *outboxStore
	tick  TickNum
	epoch uint64
	err   error
}

// Entry returns the schema entry of the outbox being loaded.
func (l *OutboxLoader) Entry() *SchemaEntry {
	return l.s.entry
}

// Append adds a durable message. The payload is copied.
func (l *OutboxLoader) Append(id OutboxID, to Address, payload []byte) {
	name := l.s.entry.Name

	switch n := len(l.s.items); {
	case l.err != nil:
		return
	case id.Tick > l.tick || id.Epoch > l.epoch:
		l.err = errorf(ErrInvalidState, "outbox %s holds message %s, which no tick up to %d of epoch %d posted",
			name, id, l.tick, l.epoch)
	case n > 0 && id.Compare(l.s.items[n-1].id) <= 0:
		l.err = errorf(ErrInvalidState, "outbox %s holds message %s after message %s", name, id, l.s.items[n-1].id)
	default:
		l.s.items = append(l.s.items, outboxItem{id: id, to: to, payload: bytes.Clone(payload)})
	}
}

// LoadTable implements StateSource: it copies the rows of the view's table of the same name, or
// nothing when the view has no such table.
func (v StateView) LoadTable(entry *SchemaEntry, into *TableLoader) error {
	src, ok := v.TableByName(entry.Name)
	if !ok {
		return nil
	}

	if err := sameType(src.Entry(), entry); err != nil {
		return err
	}

	for i := range src.Len() {
		into.AppendCopy(src.Row(i))
	}

	return nil
}

// LoadVar implements StateSource: it copies the view's var of the same name, or leaves the zero
// value when the view has none.
func (v StateView) LoadVar(entry *SchemaEntry, into *VarLoader) error {
	src, ok := v.VarByName(entry.Name)
	if !ok {
		return nil
	}

	if err := sameType(src.Entry(), entry); err != nil {
		return err
	}

	return into.Copy(src.Ptr())
}

// LoadTimers implements StateSource: it copies the messages of the view's timer store of the
// same name, or nothing when the view has none.
func (v StateView) LoadTimers(entry *SchemaEntry, into *TimersLoader) error {
	src, ok := v.TimersByName(entry.Name)
	if !ok {
		return nil
	}

	if err := sameType(src.Entry(), entry); err != nil {
		return err
	}

	for i := range src.Len() {
		into.Append(src.Item(i))
	}

	return nil
}

// LoadOutbox implements StateSource: it copies the messages of the view's outbox of the same
// name, or nothing when the view has no such outbox.
func (v StateView) LoadOutbox(entry *SchemaEntry, into *OutboxLoader) error {
	src, ok := v.OutboxByName(entry.Name)
	if !ok {
		return nil
	}

	if err := sameType(src.Entry(), entry); err != nil {
		return err
	}

	for i := range src.Len() {
		msg := src.Message(i)
		into.Append(msg.ID, msg.To, msg.Payload)
	}

	return nil
}

// LoadCustom implements StateSource: it saves the view's snapshotter of the same name.
func (v StateView) LoadCustom(name string) (CustomSection, bool, error) {
	for _, c := range v.source().customs {
		if c.name == name {
			section, err := c.save()
			return section, err == nil, err
		}
	}

	return CustomSection{}, false, nil
}

func sameType(src, dst *SchemaEntry) error {
	if src.Type != dst.Type || src.Kind != dst.Kind {
		return errorf(ErrInvalidState, "%s %s holds %s in the source, a %s", dst.Kind, dst.Name, src.Type, src.Kind)
	}

	return nil
}
