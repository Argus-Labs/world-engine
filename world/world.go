package world

import (
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"time"

	json "github.com/goccy/go-json"

	"github.com/argus-labs/world-engine/world/msgpack"
)

// TickResult is returned by [World.Tick]. Slices inside TickResult remain valid only until the
// next call to [World.Tick].
type TickResult struct {
	Tick    TickNum
	Reset   bool
	Replies []Reply
	Events  []EmittedEvent
}

// World owns one authoritative simulation instance, its registered sync stores, command/input
// queues, event log, and lifecycle hooks. World is not safe for concurrent use: drive it from a
// single tick-loop goroutine.
type World struct {
	game     Game
	schema   *msgpack.Schema
	interval time.Duration
	log      *slog.Logger
	now      func() time.Time

	tick        TickNum
	nextID      ID
	initPending bool
	writable    bool
	closed      bool

	resetRequested bool

	syncMaps    []syncMapInternal
	syncVars    []syncVarInternal
	syncPlayers []syncPlayerInternal

	cmds      []cmdQueueInternal
	cmdByID   map[uint32]cmdQueueInternal
	cmdByName map[string]cmdQueueInternal
	cmdByType map[reflect.Type]cmdQueueInternal

	inputs      []inputQueueInternal
	inputByID   map[uint32]inputQueueInternal
	inputByType map[reflect.Type]inputQueueInternal

	eventByType      map[reflect.Type]*eventEntry
	broadcastTargets func() []Identity
	seenTargets      map[Identity]struct{}
	emitsSuppressed  bool

	onCommand    []func(*Context, Identity, any) string
	admittedCmds []admittedCmd

	onRestore []func(*Context)
	onReset   []func(*Context)
	onCommit  []func()

	replies         []Reply
	events          []EmittedEvent
	eventPayloadBuf []byte
	eventOrder      uint32
	auditBuf        []byte
	auditEnabled    bool
	tickCtx         Context
}

// New constructs a new [World] by invoking factory with a fresh [Registry].
func New(factory Factory, opts ...Options) (*World, error) {
	if factory == nil {
		return nil, fmt.Errorf("%w: nil factory", ErrInvalidConfig)
	}

	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}

	rate := opt.TickRate
	if rate == 0 {
		rate = DefaultTickRate
	}

	if rate < 0 {
		return nil, fmt.Errorf("%w: tick rate %d must be positive", ErrInvalidConfig, rate)
	}

	logger := opt.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	nowFn := opt.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	w := &World{
		interval:    time.Second / time.Duration(rate),
		log:         logger,
		now:         nowFn,
		initPending: true,
		cmdByID:     make(map[uint32]cmdQueueInternal),
		cmdByName:   make(map[string]cmdQueueInternal),
		cmdByType:   make(map[reflect.Type]cmdQueueInternal),
		inputByID:   make(map[uint32]inputQueueInternal),
		inputByType: make(map[reflect.Type]inputQueueInternal),
		eventByType: make(map[reflect.Type]*eventEntry),
	}

	reg := &Registry{w: w}
	w.game = factory(reg)

	if reg.err != nil {
		return nil, reg.err
	}

	if w.game == nil {
		return nil, fmt.Errorf("%w: factory returned nil Game", ErrInvalidConfig)
	}

	schema, err := msgpack.BuildSchema(reg.regs, msgpack.SchemaOptions{
		IDType:          reflect.TypeFor[ID](),
		NestedOverrides: reg.nestedOverrides,
	})
	if err != nil {
		return nil, fmt.Errorf("world: build schema: %w", err)
	}

	w.schema = schema

	return w, nil
}

// Game returns the root game instance created by the factory.
func (w *World) Game() Game { return w.game }

// Schema returns the canonical public wire [msgpack.Schema] for this world.
func (w *World) Schema() *msgpack.Schema { return w.schema }

// TickNum returns the number of the last committed tick (0 before tick 1).
func (w *World) TickNum() TickNum { return w.tick }

// NextID returns the last allocated [ID] counter (0 before any NextID call).
func (w *World) NextID() ID { return w.nextID }

// Interval returns the duration of one simulation tick.
func (w *World) Interval() time.Duration { return w.interval }

// TickRate returns the simulation tick rate in Hz.
func (w *World) TickRate() int { return int(time.Second / w.interval) }

// InitPending reports whether Init will run at the start of the next tick.
func (w *World) InitPending() bool { return w.initPending }

// HasSnapshotter reports whether the root Game implements [Snapshotter].
func (w *World) HasSnapshotter() bool {
	_, ok := w.game.(Snapshotter)
	return ok
}

// EnableAliasingAudit turns on automatic pre/post-tick aliased mutation checks (used by worldtest).
func (w *World) EnableAliasingAudit() {
	w.auditEnabled = true
	w.captureAudit()
}

// SyncMaps returns read accessors for all registered [SyncMap] stores.
func (w *World) SyncMaps() []SyncMapReader {
	out := make([]SyncMapReader, len(w.syncMaps))
	for i, s := range w.syncMaps {
		out[i] = s
	}

	return out
}

// SyncVars returns read accessors for all registered [SyncVar] stores.
func (w *World) SyncVars() []SyncVarReader {
	out := make([]SyncVarReader, len(w.syncVars))
	for i, s := range w.syncVars {
		out[i] = s
	}

	return out
}

// SyncPlayers returns read accessors for all registered [SyncPlayer] stores.
func (w *World) SyncPlayers() []SyncPlayerReader {
	out := make([]SyncPlayerReader, len(w.syncPlayers))
	for i, s := range w.syncPlayers {
		out[i] = s
	}

	return out
}

// DecodeCommand decodes a MessagePack command payload by wire TypeID.
func (w *World) DecodeCommand(typeID uint32, payload []byte) (any, error) {
	q, ok := w.cmdByID[typeID]
	if !ok {
		return nil, fmt.Errorf("%w: typeId %#x", ErrUnknownCommand, typeID)
	}

	return q.Coder().DecodeAny(payload)
}

// DecodeCommandJSON decodes a JSON command body by wire name (for HTTP /debug/command).
func (w *World) DecodeCommandJSON(name string, raw []byte) (uint32, any, error) {
	q, ok := w.cmdByName[name]
	if !ok {
		return 0, nil, fmt.Errorf("%w: %q", ErrUnknownCommand, name)
	}

	ptr := reflect.New(q.Coder().Type())
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, ptr.Interface()); err != nil {
			return 0, nil, fmt.Errorf("world: decode command %q JSON: %w", name, err)
		}
	}

	return q.TypeID(), ptr.Elem().Interface(), nil
}

// Do runs fn inside a writable context outside a tick (intended for test setup).
func (w *World) Do(fn func(ctx *Context)) {
	if w.closed {
		panic("world: Do called on closed world")
	}

	ctx := Context{Tick: w.tick, Log: w.log, w: w, wallTime: w.now()}
	w.writable = true

	defer func() {
		w.writable = false
		w.emitsSuppressed = false
	}()

	fn(&ctx)
	w.commitAll()

	if w.auditEnabled {
		w.captureAudit()
	}
}

// Tick advances the world by one tick, delivering inputs, running Init (if pending) and Update,
// committing tombstone compactions and resets, and returning the tick's replies and ordered events.
//
// Sync stores remain dirty after Tick returns so the caller (sync builder) can read deltas for the
// tick; [World.ClearDirty] or the next [World.Tick] clears dirty marks before the next tick runs.
func (w *World) Tick(inputs ...InputItem) (TickResult, error) {
	if w.closed {
		return TickResult{}, ErrClosed
	}

	w.clearDirty()
	w.resetTickScratch()

	w.tick++
	w.tickCtx = Context{Tick: w.tick, Log: w.log, w: w, wallTime: w.now()}
	ctx := &w.tickCtx

	w.admitInputs(inputs)

	w.writable = true

	if w.initPending {
		w.initPending = false
		if initer, ok := w.game.(Initializer); ok {
			initer.Init(ctx)
		}
	}

	if len(w.onCommand) > 0 {
		w.runCommandGates(ctx)
	}

	w.game.Update(ctx)

	for _, q := range w.cmds {
		q.finalizeUnhandled()
	}

	reset := w.resetRequested
	if reset {
		w.resetRequested = false
		w.applyReset(ctx)
	}

	w.writable = false
	w.emitsSuppressed = false

	var auditErr error
	if w.auditEnabled && !reset {
		auditErr = w.checkAudit()
	}

	for _, fn := range w.onCommit {
		fn()
	}

	if w.auditEnabled {
		w.captureAudit()
	}

	return TickResult{
		Tick:    w.tick,
		Reset:   reset,
		Replies: w.replies,
		Events:  w.events,
	}, auditErr
}

// ClearDirty resets dirty flags and compacts tombstones on all sync stores after deltas have been
// encoded for the committed tick. Calling it is optional; the next [World.Tick] calls it as well.
func (w *World) ClearDirty() {
	w.clearDirty()
}

// EncodeEngineState writes the engine-owned snapshot section (tick, nextID, initPending, and all
// registered SyncMap, SyncVar, and SyncPlayer stores) to wOut.
func (w *World) EncodeEngineState(wOut io.Writer) error {
	var buf []byte

	buf = msgpack.AppendArrayHeader(buf, 6)
	buf = msgpack.AppendUint(buf, uint64(w.tick))
	buf = msgpack.AppendUint(buf, uint64(w.nextID))
	buf = msgpack.AppendBool(buf, w.initPending)

	buf = msgpack.AppendArrayHeader(buf, len(w.syncMaps))
	for _, m := range w.syncMaps {
		buf = msgpack.AppendArrayHeader(buf, 2)
		buf = msgpack.AppendUint(buf, uint64(m.TypeID()))
		buf = msgpack.AppendBytes(buf, m.AppendBaseline(nil))
	}

	buf = msgpack.AppendArrayHeader(buf, len(w.syncVars))
	for _, v := range w.syncVars {
		buf = msgpack.AppendArrayHeader(buf, 2)
		buf = msgpack.AppendUint(buf, uint64(v.TypeID()))
		buf = msgpack.AppendBytes(buf, v.AppendValue(nil))
	}

	buf = msgpack.AppendArrayHeader(buf, len(w.syncPlayers))
	for _, p := range w.syncPlayers {
		buf = msgpack.AppendArrayHeader(buf, 2)
		buf = msgpack.AppendUint(buf, uint64(p.TypeID()))
		buf = msgpack.AppendBytes(buf, p.AppendAllSnapshot(nil))
	}

	_, err := wOut.Write(buf)

	return err
}

// DecodeEngineState restores the engine-owned snapshot section from raw bytes, then runs
// [Registry.OnRestore] hooks and [Restorer.OnRestore]. If userRestore is non-nil it runs after
// engine state is loaded and before OnRestore hooks. On any failure or panic, engine stores and
// metadata are reset back to a clean uninitialized state so a half-restored world never runs.
func (w *World) DecodeEngineState(raw []byte, userRestore func() error) error {
	r := msgpack.NewReader(raw)

	n, err := r.ReadArrayLen()
	if err != nil || n != 6 {
		return fmt.Errorf("%w: bad engine section header", ErrCorruptSnapshot)
	}

	tick, err := r.ReadUint()
	if err != nil {
		return fmt.Errorf("%w: tick: %w", ErrCorruptSnapshot, err)
	}

	nextID, err := r.ReadUint()
	if err != nil {
		return fmt.Errorf("%w: nextID: %w", ErrCorruptSnapshot, err)
	}

	initPending, err := r.ReadBool()
	if err != nil {
		return fmt.Errorf("%w: initPending: %w", ErrCorruptSnapshot, err)
	}

	committed := false
	defer func() {
		if !committed {
			w.resetFreshEngineState()
		}
	}()

	if err := decodeSnapshotSections(&r, "syncMaps", w.syncMaps); err != nil {
		return err
	}

	if err := decodeSnapshotSections(&r, "syncVars", w.syncVars); err != nil {
		return err
	}

	if err := decodeSnapshotSections(&r, "syncPlayers", w.syncPlayers); err != nil {
		return err
	}

	w.tick = TickNum(tick)
	w.nextID = ID(nextID)
	w.initPending = initPending

	if userRestore != nil {
		if err := userRestore(); err != nil {
			return err
		}
	}

	w.runRestoreHooks()

	if w.auditEnabled {
		w.captureAudit()
	}

	committed = true

	return nil
}

func (w *World) resetFreshEngineState() {
	for _, m := range w.syncMaps {
		m.reset()
	}

	for _, v := range w.syncVars {
		v.reset()
		v.commit()
	}

	for _, p := range w.syncPlayers {
		p.reset()
	}

	w.tick = 0
	w.nextID = 0
	w.initPending = true
}

// Close closes the world and calls [Closer.Close] if the root Game implements it.
func (w *World) Close() error {
	if w.closed {
		return nil
	}

	w.closed = true

	if closer, ok := w.game.(Closer); ok {
		return closer.Close()
	}

	return nil
}

func (w *World) checkWritable(op string) {
	if !w.writable {
		panic("world: " + op + " called outside a tick, Do, or restore hook")
	}
}

func (w *World) resetTickScratch() {
	for _, q := range w.cmds {
		q.clear()
	}

	for _, q := range w.inputs {
		q.clear()
	}

	clear(w.admittedCmds)
	w.admittedCmds = w.admittedCmds[:0]

	w.replies = w.replies[:0]
	w.events = w.events[:0]
	w.eventPayloadBuf = w.eventPayloadBuf[:0]
	w.eventOrder = 0
	w.emitsSuppressed = false
}

func (w *World) admitInputs(items []InputItem) {
	if cap(w.replies) < len(items) {
		w.replies = make([]Reply, 0, len(items))
	}

	for _, item := range items {
		if item.Host {
			w.admitHostInput(item)
			continue
		}

		replyIdx := len(w.replies)
		w.replies = append(w.replies, Reply{
			Sender: item.Sender,
			ConnID: item.ConnID,
			Seq:    item.Seq,
			Code:   ReplyOK,
		})
		reply := &w.replies[replyIdx]

		q := w.lookupCommand(item)
		if q == nil {
			reply.Code = ReplyBadRequest
			reply.Message = "unknown or invalid command"

			continue
		}

		captureBody := len(w.onCommand) > 0

		body, ok := q.enqueue(item, reply, w, w.tick, captureBody)
		if !ok {
			reply.Code = ReplyBadRequest
			reply.Message = "unknown or invalid command"

			continue
		}

		if captureBody {
			w.admittedCmds = append(w.admittedCmds, admittedCmd{
				sender:   item.Sender,
				body:     body,
				replyIdx: replyIdx,
			})
		}
	}
}

func (w *World) admitHostInput(item InputItem) {
	var q inputQueueInternal
	if item.TypeID != 0 {
		q = w.inputByID[item.TypeID]
	}

	if q == nil && item.Body != nil {
		t := reflect.TypeOf(item.Body)
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}

		q = w.inputByType[t]
	}

	if q == nil {
		w.log.Warn("world: unregistered host input dropped",
			"type_id", item.TypeID,
			"go_type", fmt.Sprintf("%T", item.Body),
		)

		return
	}

	q.enqueue(item.Body)
}

func (w *World) lookupCommand(item InputItem) cmdQueueInternal {
	if item.TypeID != 0 {
		if q, ok := w.cmdByID[item.TypeID]; ok {
			return q
		}
	}

	if item.Body != nil {
		t := reflect.TypeOf(item.Body)
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}

		return w.cmdByType[t]
	}

	return nil
}

func (w *World) applyReset(ctx *Context) {
	for _, m := range w.syncMaps {
		m.reset()
	}

	for _, v := range w.syncVars {
		v.reset()
	}

	for _, p := range w.syncPlayers {
		p.reset()
	}

	for _, fn := range w.onReset {
		fn(ctx)
	}

	if resetter, ok := w.game.(Resetter); ok {
		resetter.OnReset(ctx)
	}

	w.initPending = true
}

func (w *World) runRestoreHooks() {
	ctx := Context{Tick: w.tick, Log: w.log, w: w, wallTime: w.now()}
	w.writable = true

	defer func() {
		w.writable = false
		w.emitsSuppressed = false
	}()

	for _, fn := range w.onRestore {
		fn(&ctx)
	}

	if restorer, ok := w.game.(Restorer); ok {
		restorer.OnRestore(&ctx)
	}

	w.commitAll()
}

func (w *World) clearDirty() {
	for _, m := range w.syncMaps {
		m.commit()
	}

	for _, v := range w.syncVars {
		v.commit()
	}

	for _, p := range w.syncPlayers {
		p.commit()
	}
}

func (w *World) commitAll() {
	w.clearDirty()

	for _, fn := range w.onCommit {
		fn()
	}
}

func (w *World) checkAudit() error {
	for _, m := range w.syncMaps {
		var err error

		w.auditBuf, err = m.snapshotAudit(w.auditBuf)
		if err != nil {
			return err
		}
	}

	for _, v := range w.syncVars {
		var err error

		w.auditBuf, err = v.snapshotAudit(w.auditBuf)
		if err != nil {
			return err
		}
	}

	for _, p := range w.syncPlayers {
		var err error

		w.auditBuf, err = p.snapshotAudit(w.auditBuf)
		if err != nil {
			return err
		}
	}

	return nil
}

func (w *World) captureAudit() {
	for _, m := range w.syncMaps {
		m.captureAudit()
	}

	for _, v := range w.syncVars {
		v.captureAudit()
	}

	for _, p := range w.syncPlayers {
		p.captureAudit()
	}
}

type snapshotDecodable interface {
	TypeID() uint32
	DecodeSnapshot(r *msgpack.Reader) error
}

func decodeSnapshotSections[S snapshotDecodable](r *msgpack.Reader, label string, stores []S) error {
	n, err := r.ReadArrayLen()
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrCorruptSnapshot, label, err)
	}

	byID := make(map[uint32]S, len(stores))
	for _, s := range stores {
		byID[s.TypeID()] = s
	}

	for range n {
		if pair, err := r.ReadArrayLen(); err != nil || pair != 2 {
			return fmt.Errorf("%w: %s pair", ErrCorruptSnapshot, label)
		}

		tid, err := r.ReadUint()
		if err != nil {
			return fmt.Errorf("%w: %s typeID: %w", ErrCorruptSnapshot, label, err)
		}

		sec, err := r.ReadBytesView()
		if err != nil {
			return fmt.Errorf("%w: %s bytes: %w", ErrCorruptSnapshot, label, err)
		}

		if s, ok := byID[uint32(tid)]; ok { //nolint:gosec // G115: TypeID is uint32
			sr := msgpack.NewReader(sec)
			if err := s.DecodeSnapshot(&sr); err != nil {
				return err
			}
		}
	}

	return nil
}
