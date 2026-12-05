package cardinal

import (
	"fmt"
	"reflect"
)

type resourceKind uint8

const (
	resComponent resourceKind = iota
	resSingleton
	resSignal
	resCommand
)

type resourceKey struct {
	kind resourceKind
	typ  reflect.Type
}

// accessSet records every state/signal/command resource a system reads or writes.
type accessSet struct {
	reads       map[resourceKey]struct{}
	writes      map[resourceKey]struct{}
	signalSends map[reflect.Type]struct{}
	exclusive   bool
}

func newAccessSet() accessSet {
	return accessSet{
		reads:       make(map[resourceKey]struct{}),
		writes:      make(map[resourceKey]struct{}),
		signalSends: make(map[reflect.Type]struct{}),
	}
}

func (a *accessSet) addRead(k resourceKey) {
	a.reads[k] = struct{}{}
}

func (a *accessSet) addWrite(k resourceKey) {
	a.writes[k] = struct{}{}
}

func (a *accessSet) addSignalSend(t reflect.Type) {
	a.signalSends[t] = struct{}{}
}

// conflicts reports whether systems with access sets a and b cannot safely run in parallel.
// Note: two systems that both Send[S] (and neither Recv[S]) do NOT conflict because each writes
// to its own per-system send buffer merged in manifest order at wave end.
func (a *accessSet) conflicts(b *accessSet) bool {
	if a.exclusive || b.exclusive {
		return true
	}

	for k := range a.writes {
		if _, ok := b.writes[k]; ok {
			return true
		}

		if _, ok := b.reads[k]; ok {
			return true
		}
	}

	for k := range b.writes {
		if _, ok := a.reads[k]; ok {
			return true
		}
	}

	for t := range a.signalSends {
		if _, ok := b.reads[resourceKey{kind: resSignal, typ: t}]; ok {
			return true
		}
	}

	for t := range b.signalSends {
		if _, ok := a.reads[resourceKey{kind: resSignal, typ: t}]; ok {
			return true
		}
	}

	return false
}

// fieldBinder is implemented by every Cardinal handle type (Read, Write, Cmds, Emit, Entities,
// ReadSingleton, WriteSingleton, Send, Recv).
type fieldBinder interface {
	bindField(b *systemBinder, field reflect.Value) error
}

// systemExecCtx holds the narrow write-set handles for one system so per-command savepoints
// touch only the tables/singletons/signals/events this system can write, with zero allocations.
type systemExecCtx struct {
	entities        *entityStore
	hasEntities     bool
	writeTables     []anyTable
	writeSingletons []anySingleton
	signalOuts      []anySignalOut
	emitOuts        []anyEmitOut

	// Reusable savepoint buffers (zero allocs per command once initialized).
	entityMark    entityMark
	tableMarks    []tableMark
	singletonMark []int
	signalMarks   []int
	emitMarks     []int
}

func (c *systemExecCtx) initMarks() {
	c.tableMarks = make([]tableMark, len(c.writeTables))
	c.singletonMark = make([]int, len(c.writeSingletons))
	c.signalMarks = make([]int, len(c.signalOuts))
	c.emitMarks = make([]int, len(c.emitOuts))
}

func (c *systemExecCtx) beginSavepoint() {
	if c.hasEntities {
		c.entityMark = c.entities.mark()
	}

	for i, tbl := range c.writeTables {
		c.tableMarks[i] = tbl.savepointMark()
	}

	for i, cell := range c.writeSingletons {
		c.singletonMark[i] = cell.savepointMark()
	}

	for i, sig := range c.signalOuts {
		c.signalMarks[i] = sig.savepointMark()
	}

	for i, ev := range c.emitOuts {
		c.emitMarks[i] = ev.savepointMark()
	}
}

func (c *systemExecCtx) rollbackSavepoint() {
	for i, tbl := range c.writeTables {
		tbl.rollbackTo(c.tableMarks[i])
	}

	for i, cell := range c.writeSingletons {
		cell.rollbackTo(c.singletonMark[i])
	}

	for i, sig := range c.signalOuts {
		sig.rollbackTo(c.signalMarks[i])
	}

	for i, ev := range c.emitOuts {
		ev.rollbackTo(c.emitMarks[i])
	}

	if c.hasEntities {
		c.entities.rollbackTo(c.entityMark)
	}
}

func (c *systemExecCtx) flush(allTables []anyTable) {
	for _, tbl := range c.writeTables {
		tbl.flushSystem()
	}

	if c.hasEntities {
		c.entities.flushSystem(allTables)
	}

	for _, sig := range c.signalOuts {
		sig.flushToSignal()
	}

	for _, ev := range c.emitOuts {
		ev.flushToStream()
	}
}

func (c *systemExecCtx) discardOutputs() {
	for _, sig := range c.signalOuts {
		sig.discard()
	}

	for _, ev := range c.emitOuts {
		ev.discard()
	}
}

type systemBinder struct {
	shard           *Shard
	access          accessSet
	ctx             *systemExecCtx
	hasEntities     bool
	writeTables     []anyTable
	writeTableSeen  map[anyTable]struct{}
	writeSingletons []anySingleton
	writeSingSeen   map[anySingleton]struct{}
	signalOuts      []anySignalOut
	emitOuts        []anyEmitOut
}

func (b *systemBinder) addWriteTable(tbl anyTable) {
	if _, ok := b.writeTableSeen[tbl]; ok {
		return
	}

	b.writeTableSeen[tbl] = struct{}{}
	b.writeTables = append(b.writeTables, tbl)
}

func (b *systemBinder) addWriteSingleton(cell anySingleton) {
	if _, ok := b.writeSingSeen[cell]; ok {
		return
	}

	b.writeSingSeen[cell] = struct{}{}
	b.writeSingletons = append(b.writeSingletons, cell)
}

type registeredSystem struct {
	name   string
	access accessSet
	ctx    *systemExecCtx
	run    func(Tick)
}

type wave struct {
	systems []*registeredSystem
}

func registerSystemValue[S interface{ Run(Tick) }](s *Shard, modName string, template S) error {
	sysType := reflect.TypeFor[S]()
	if sysType.Kind() != reflect.Struct {
		return fmt.Errorf("%w: system %s must be a struct", ErrInvalidSystem, sysType.String())
	}

	sysName := modName + "." + sysType.Name()
	if sysType.Name() == "" {
		sysName = modName + ".<anonymous>"
	}

	ctx := &systemExecCtx{entities: s.entities}
	binder := &systemBinder{
		shard:          s,
		access:         newAccessSet(),
		ctx:            ctx,
		writeTableSeen: make(map[anyTable]struct{}),
		writeSingSeen:  make(map[anySingleton]struct{}),
	}

	// Copy template into an addressable reflect.Value so we bind every handle field once.
	boundPtr := reflect.New(sysType)
	boundPtr.Elem().Set(reflect.ValueOf(template))

	if err := bindStructFields(binder, sysName, boundPtr.Elem()); err != nil {
		return err
	}

	ctx.hasEntities = binder.hasEntities
	ctx.writeTables = binder.writeTables
	ctx.writeSingletons = binder.writeSingletons
	ctx.signalOuts = binder.signalOuts
	ctx.emitOuts = binder.emitOuts
	ctx.initMarks()

	boundVal, ok := reflect.TypeAssert[S](boundPtr.Elem())
	if !ok {
		return fmt.Errorf("%w: failed to finalize system %s", ErrInvalidSystem, sysName)
	}

	s.systems = append(s.systems, &registeredSystem{
		name:   sysName,
		access: binder.access,
		ctx:    ctx,
		run:    func(t Tick) { boundVal.Run(t) },
	})

	return nil
}

func bindStructFields(b *systemBinder, sysName string, structVal reflect.Value) error {
	binderIface := reflect.TypeFor[fieldBinder]()
	structType := structVal.Type()

	for i := range structType.NumField() {
		sf := structType.Field(i)
		fv := structVal.Field(i)

		if sf.Type.Implements(binderIface) {
			if !sf.IsExported() {
				return fmt.Errorf("%w: %s.%s (%s)", ErrUnexportedField, sysName, sf.Name, sf.Type.String())
			}

			zeroHandle, ok := reflect.TypeAssert[fieldBinder](reflect.Zero(sf.Type))
			if !ok {
				return fmt.Errorf("%w: %s.%s", ErrInvalidSystem, sysName, sf.Name)
			}

			if err := zeroHandle.bindField(b, fv); err != nil {
				return fmt.Errorf("system %s field %s: %w", sysName, sf.Name, err)
			}

			continue
		}

		// Recursively bind embedded helper structs that bundle Cardinal handle fields.
		if sf.Anonymous && sf.Type.Kind() == reflect.Struct {
			if err := bindStructFields(b, sysName, fv); err != nil {
				return err
			}
		}
	}

	return nil
}

// buildWaves partitions systems into adjacent non-conflicting waves preserving manifest semantics.
func buildWaves(systems []*registeredSystem) []wave {
	var waves []wave

	for _, sys := range systems {
		if len(waves) == 0 {
			waves = append(waves, wave{systems: []*registeredSystem{sys}})
			continue
		}

		cur := &waves[len(waves)-1]
		conflict := false

		for _, existing := range cur.systems {
			if existing.access.conflicts(&sys.access) {
				conflict = true
				break
			}
		}

		if conflict {
			waves = append(waves, wave{systems: []*registeredSystem{sys}})
		} else {
			cur.systems = append(cur.systems, sys)
		}
	}

	return waves
}
