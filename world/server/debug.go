package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"
	"unsafe"

	"connectrpc.com/connect"

	worldv3 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v3/worldv3connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// maxStep bounds one Step call, which holds the tick loop for as long as it runs.
const maxStep = 10_000

// debugService is the v3 debug service: it steers the tick loop and reads the shard's state. It is
// served when Options.Debug is set, on the management listener (see openManagement).
type debugService struct {
	host *Server
}

var _ worldv3connect.DebugServiceHandler = (*debugService)(nil)

// between runs f between two ticks and maps a loop that is gone to a status.
func (d *debugService) between(ctx context.Context, f func()) error {
	return d.host.serveBetween(ctx, f)
}

// serveBetween runs f between two ticks for a request of an operator's service, and maps a loop
// that is gone to CodeUnavailable and a request that ended first to CodeCanceled.
func (h *Server) serveBetween(ctx context.Context, f func()) error {
	if err := h.between(ctx, f); err != nil {
		if errors.Is(err, errStopped) {
			return connect.NewError(connect.CodeUnavailable, err)
		}

		return connect.NewError(connect.CodeCanceled, err)
	}

	return nil
}

// Introspect implements the debug service.
func (d *debugService) Introspect(
	context.Context, *connect.Request[worldv3.IntrospectRequest],
) (*connect.Response[worldv3.IntrospectResponse], error) {
	h := d.host
	hash := h.catalog.SchemaHash()

	// The schema and wire catalog are immutable once the shard is built, so no tick boundary is
	// needed to read them.
	resp := &worldv3.IntrospectResponse{
		TickRate:      uint32(h.opts.TickRate), //nolint:gosec // a tick rate
		ProtocolEpoch: h.catalog.Epoch(),
		SchemaHash:    hash[:],
		Lock:          h.catalog.LockText(),
		StreamEpoch:   h.meta.StreamEpoch,
	}

	schema := h.world.Schema()
	resp.Types = make([]*worldv3.DebugType, 0, len(schema))

	for i := range schema {
		entry := &schema[i]

		typ := &worldv3.DebugType{
			Name:     entry.Name,
			Kind:     string(entry.Kind),
			PerWorld: entry.PerWorld,
		}

		if entry.Kind == world.KindTable || entry.Kind == world.KindVar {
			typ.Visibility = entry.Visibility.String()
		}

		if entry.Kind == world.KindCommand || entry.Kind == world.KindInput {
			typ.Senders = senderNames(entry.Senders)
		}

		if bound, ok := h.catalog.ByName(entry.Name); ok {
			typ.TypeId = bound.ID
		}

		resp.Types = append(resp.Types, typ)
	}

	// debug.proto: the registered types, in ascending type-ID order.
	slices.SortStableFunc(resp.GetTypes(), func(a, b *worldv3.DebugType) int {
		return cmp.Compare(a.GetTypeId(), b.GetTypeId())
	})

	return connect.NewResponse(resp), nil
}

func senderNames(from world.Senders) []string {
	var out []string

	if from&world.Players != 0 {
		out = append(out, "players")
	}

	if from&world.Shards != 0 {
		out = append(out, "shards")
	}

	if from&world.Host != 0 {
		out = append(out, "host")
	}

	return out
}

// Pause implements the debug service.
func (d *debugService) Pause(
	ctx context.Context, _ *connect.Request[worldv3.PauseRequest],
) (*connect.Response[worldv3.PauseResponse], error) {
	h := d.host

	var (
		tick          world.TickNum
		alreadyPaused bool
		snapErr       error
	)

	if err := d.between(ctx, func() {
		if h.loop.paused {
			alreadyPaused = true
			return
		}

		h.loop.paused = true
		h.health.playing.Store(false)
		tick = h.world.TickNum()

		// Make the paused tick durable right away so links can flush pending messages while paused.
		if tick > 0 && tick > h.loop.lastSubmitted {
			snapErr = h.submitSnapshot(ctx, tick)
		}
	}); err != nil {
		return nil, err
	}

	switch {
	case alreadyPaused:
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the shard is already paused"))
	case snapErr != nil:
		return nil, connect.NewError(connect.CodeInternal, snapErr)
	}

	h.log.Info().Uint64("tick", uint64(tick)).Msg("the shard was paused by the debug service")

	return connect.NewResponse(&worldv3.PauseResponse{TickHeight: uint64(tick)}), nil
}

// Resume implements the debug service.
func (d *debugService) Resume(
	ctx context.Context, _ *connect.Request[worldv3.ResumeRequest],
) (*connect.Response[worldv3.ResumeResponse], error) {
	h := d.host

	var paused bool

	if err := d.between(ctx, func() {
		paused = h.loop.paused
		if paused {
			h.loop.paused = false
		}
	}); err != nil {
		return nil, err
	}

	if !paused {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the shard is not paused"))
	}

	h.log.Info().Msg("the shard was resumed by the debug service")

	return connect.NewResponse(&worldv3.ResumeResponse{}), nil
}

// Step implements the debug service.
func (d *debugService) Step(
	ctx context.Context, req *connect.Request[worldv3.StepRequest],
) (*connect.Response[worldv3.StepResponse], error) {
	h := d.host

	ticks := max(req.Msg.GetTicks(), 1)
	if ticks > maxStep {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("a step is at most %d ticks, and %d were asked for", maxStep, ticks))
	}

	var (
		tick     world.TickNum
		paused   bool
		failed   error
		canceled error
	)

	if err := d.between(ctx, func() {
		paused = h.loop.paused
		if !paused {
			return
		}

		tick, failed, canceled = h.stepPaused(ctx, ticks)
	}); err != nil {
		return nil, err
	}

	switch {
	case !paused:
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the shard is not paused"))
	case failed != nil:
		return nil, connect.NewError(connect.CodeInternal, failed)
	case errors.Is(canceled, errStopped):
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the shard is stopping"))
	case canceled != nil:
		return nil, connect.NewError(connect.CodeCanceled, canceled)
	}

	return connect.NewResponse(&worldv3.StepResponse{TickHeight: uint64(tick)}), nil
}

func (h *Server) stepPaused(ctx context.Context, ticks uint32) (world.TickNum, error, error) {
	var failed, canceled error

	for range ticks {
		canceled = h.stepCanceled(ctx)
		if canceled != nil {
			break
		}

		// Each stepped tick is a boundary like any other: drain writer notifications and poll
		// arriving session commands.
		start := h.drainWriter(ctx, time.Now())
		if failed = h.loop.failed; failed != nil {
			break
		}

		h.sessions.Poll()
		h.tick(start)

		if failed = h.loop.failed; failed != nil {
			break
		}

		h.health.progress()
	}

	tick := h.world.TickNum()

	// The shard stays paused after the step: snapshot the last stepped tick if not already
	// submitted so links can see it become durable.
	if failed == nil && tick > 0 && tick > h.loop.lastSubmitted {
		if err := h.submitSnapshot(ctx, tick); err != nil {
			failed = err
			h.loop.failed = err
		}
	}

	return tick, failed, canceled
}

func (h *Server) stepCanceled(ctx context.Context) error {
	select {
	case <-h.loop.stopping:
		return errStopped
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

// Reset implements the debug service.
func (d *debugService) Reset(
	ctx context.Context, _ *connect.Request[worldv3.ResetRequest],
) (*connect.Response[worldv3.ResetResponse], error) {
	h := d.host

	var paused bool

	if err := d.between(ctx, func() {
		paused = h.loop.paused
		if paused {
			h.world.RequestReset()
		}
	}); err != nil {
		return nil, err
	}

	if !paused {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("the shard is not paused"))
	}

	h.log.Info().Msg("a reset of the run was requested by the debug service")

	return connect.NewResponse(&worldv3.ResetResponse{}), nil
}

// GetState implements the debug service.
func (d *debugService) GetState(
	ctx context.Context, req *connect.Request[worldv3.GetStateRequest],
) (*connect.Response[worldv3.GetStateResponse], error) {
	var (
		resp   *worldv3.GetStateResponse
		failed error
	)

	if err := d.between(ctx, func() { resp, failed = d.host.state(req.Msg) }); err != nil {
		return nil, err
	}

	switch {
	case errors.Is(failed, errStateTooLarge):
		return nil, connect.NewError(connect.CodeResourceExhausted, failed)
	case failed != nil:
		return nil, connect.NewError(connect.CodeInternal, failed)
	}

	return connect.NewResponse(resp), nil
}

// -------------------------------------------------------------------------------------------------
// State
// -------------------------------------------------------------------------------------------------

// rowCost is what the state limit charges for one entity, row, var, timer or outbox item besides
// its bytes: its IDs, and the response's framing of it.
const rowCost = 16

// state renders the shard's state. It runs on the tick loop's goroutine, between ticks, and stops
// as soon as what it rendered passes Options.DebugStateLimit, which bounds how long it holds the
// loop.
func (h *Server) state(req *worldv3.GetStateRequest) (*worldv3.GetStateResponse, error) {
	view := h.world.View()
	render := stateRenderer{
		catalog: h.catalog, json: !req.GetOmitJson(), only: req.GetTypes(), limit: h.opts.DebugStateLimit,
	}

	resp := &worldv3.GetStateResponse{
		IsPaused:   h.loop.paused,
		TickHeight: uint64(view.Tick()),
	}

	if !req.GetOmitEntities() && !render.entities(view, resp) {
		return nil, render.err
	}

	if !render.tables(view, resp) || !render.vars(view, resp) || !render.timers(view, resp) ||
		!render.outboxes(view, resp) {
		return nil, render.err
	}

	return resp, render.err
}

// entities renders every live entity. It reports false when the state is over the limit.
func (r *stateRenderer) entities(view world.StateView, resp *worldv3.GetStateResponse) bool {
	for i := range view.EntitySlots() {
		slot := view.EntitySlot(i)
		if !slot.Alive {
			continue
		}

		resp.Entities = append(resp.Entities, &worldv3.DebugEntity{
			Id:     uint64(world.EntityFromSlot(uint32(i), slot.Generation)),
			Owner:  string(slot.Owner),
			Parent: uint64(slot.Parent),
		})

		if !r.spend(rowCost + len(slot.Owner)) {
			return false
		}
	}

	return true
}

// tables renders the tables asked for. It reports false when the state is over the limit.
func (r *stateRenderer) tables(view world.StateView, resp *worldv3.GetStateResponse) bool {
	for i := range view.Tables() {
		table := view.Table(i)

		entry, ok := r.wants(table.Entry())
		if !ok {
			continue
		}

		out := &worldv3.DebugTable{
			TypeId: entry.ID, Name: entry.Name, Visibility: table.Entry().Visibility.String(),
		}

		for row := range table.Len() {
			entity, ptr := table.Row(row)
			payload, text := r.value(entry, ptr)
			out.Rows = append(out.Rows, &worldv3.DebugRow{Entity: uint64(entity), Payload: payload, Json: text})

			if !r.spend(rowCost + len(payload) + len(text)) {
				return false
			}
		}

		resp.Tables = append(resp.Tables, out)
	}

	return true
}

// vars renders the vars (singletons) asked for. It reports false when the state is over the limit.
func (r *stateRenderer) vars(view world.StateView, resp *worldv3.GetStateResponse) bool {
	for i := range view.Vars() {
		v := view.Var(i)
		schema := v.Entry()

		entry, ok := r.wants(schema)
		if !ok {
			continue
		}

		payload, text := r.value(entry, v.Ptr())
		resp.Singletons = append(resp.Singletons, &worldv3.DebugSingleton{
			TypeId: entry.ID, Name: entry.Name, Payload: payload, Json: text, Visibility: schema.Visibility.String(),
		})

		if !r.spend(rowCost + len(payload) + len(text)) {
			return false
		}
	}

	return true
}

// timers renders the timer stores asked for. It reports false when the state is over the limit.
func (r *stateRenderer) timers(view world.StateView, resp *worldv3.GetStateResponse) bool {
	for i := range view.TimerStores() {
		store := view.TimerStore(i)

		entry, ok := r.wants(store.Entry())
		if !ok {
			continue
		}

		out := &worldv3.DebugTimers{TypeId: entry.ID, Name: entry.Name}

		for at := range store.Len() {
			item := store.Item(at)
			payload, text := r.payloadValue(entry, item.Payload)
			out.Items = append(out.Items, &worldv3.DebugTimerItem{
				FireTick: uint64(item.FireTick),
				Seq:      item.Seq,
				Payload:  payload,
				Json:     text,
			})

			if !r.spend(rowCost + len(payload) + len(text)) {
				return false
			}
		}

		resp.Timers = append(resp.Timers, out)
	}

	return true
}

// outboxes renders the outboxes asked for. It reports false when the state is over the limit.
func (r *stateRenderer) outboxes(view world.StateView, resp *worldv3.GetStateResponse) bool {
	for i := range view.Outboxes() {
		outbox := view.Outbox(i)

		entry, ok := r.wants(outbox.Entry())
		if !ok {
			continue
		}

		out := &worldv3.DebugOutbox{TypeId: entry.ID, Name: entry.Name}

		for at := range outbox.Len() {
			msg := outbox.Message(at)
			payload, text := r.payloadValue(entry, msg.Payload)
			out.Messages = append(out.Messages, &worldv3.DebugOutboxMessage{
				Epoch:   msg.ID.Epoch,
				Tick:    uint64(msg.ID.Tick),
				Seq:     msg.ID.Seq,
				To:      string(msg.To),
				Payload: payload,
				Json:    text,
			})

			if !r.spend(rowCost + len(msg.To) + len(payload) + len(text)) {
				return false
			}
		}

		resp.Outboxes = append(resp.Outboxes, out)
	}

	return true
}

// stateRenderer encodes values for a state response: each as its wire bytes, which are exact, and
// as JSON, which is for reading: see appendJSON.
type stateRenderer struct {
	catalog *wire.Catalog
	json    bool
	// only lists the wire names asked for. Empty means every type.
	only []string
	// limit is the most the response may hold, in bytes, and spent what it holds so far.
	limit, spent int
	err          error
}

// spend charges n bytes to the response, and reports false once they pass the limit, with the
// error that says so.
func (r *stateRenderer) spend(n int) bool {
	r.spent += n
	if r.spent <= r.limit {
		return true
	}

	if !errors.Is(r.err, errStateTooLarge) {
		r.err = errors.Join(r.err, fmt.Errorf(
			"%w (WORLD_DEBUG_STATE_LIMIT, %d bytes): name fewer types in GetStateRequest.types, "+
				"or set omit_json or omit_entities",
			errStateTooLarge, r.limit,
		))
	}

	return false
}

// wants returns the catalog entry of a type the response should include.
func (r *stateRenderer) wants(schema *world.SchemaEntry) (wire.Entry, bool) {
	if len(r.only) > 0 && !slices.Contains(r.only, schema.Name) {
		return wire.Entry{}, false
	}

	entry, ok := r.catalog.ByName(schema.Name)
	if !ok {
		r.err = errors.Join(r.err, fmt.Errorf("host: %s is not in the wire catalog", schema.Name))

		return wire.Entry{}, false
	}

	return entry, true
}

func (r *stateRenderer) value(entry wire.Entry, ptr unsafe.Pointer) ([]byte, string) {
	payload := entry.Codec.Append(nil, ptr)

	if !r.json {
		return payload, ""
	}

	text, err := appendJSON(nil, reflect.NewAt(entry.Type, ptr).Elem())
	if err != nil {
		r.err = errors.Join(r.err, fmt.Errorf("host: render a %s as JSON: %w", entry.Name, err))

		return payload, ""
	}

	return payload, string(text)
}

func (r *stateRenderer) payloadValue(entry wire.Entry, payload []byte) ([]byte, string) {
	wireBytes := bytes.Clone(payload)
	if !r.json {
		return wireBytes, ""
	}

	val := reflect.New(entry.Type)
	if err := entry.Codec.Decode(payload, val.UnsafePointer()); err != nil {
		r.err = errors.Join(r.err, fmt.Errorf("host: decode a %s for JSON: %w", entry.Name, err))

		return wireBytes, ""
	}

	text, err := appendJSON(nil, val.Elem())
	if err != nil {
		r.err = errors.Join(r.err, fmt.Errorf("host: render a %s as JSON: %w", entry.Name, err))

		return wireBytes, ""
	}

	return wireBytes, string(text)
}
