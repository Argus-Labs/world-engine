package server

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"
	"unsafe"

	"connectrpc.com/connect"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2/worldv2connect"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// maxStep bounds one Step call, which holds the tick loop for as long as it runs.
const maxStep = 10_000

// DebugModuleName is the module name of DebugModule, the prefix of its type's wire name.
const DebugModuleName = "debug"

// ResetRequested is the signal the debug service's Reset sends the shard.
type ResetRequested struct{}

// ResetSystem ends the run when the debug service asked for it.
type ResetSystem struct {
	Requests world.Recv[ResetRequested]
	Reset    world.Reset
}

// Run implements the system.
func (s ResetSystem) Run(world.Tick) {
	if s.Requests.Len() > 0 {
		s.Reset.Request()
	}
}

// DebugModule returns the module a game includes to let the debug service's Reset end its run:
// one host-injected signal, and the system that answers it by requesting a reset, as a system of
// the game's own would. Without the module Reset answers that it is not implemented. The signal
// is part of the game's wire schema and needs an entry in its world.lock.
func DebugModule() world.ModuleDef {
	return world.Module(DebugModuleName,
		world.Signal[ResetRequested](world.External),
		world.System(ResetSystem{}),
	)
}

// debugService is the v2 debug service: it steers the tick loop and reads the shard's state. It is
// served when Options.Debug is set, on the management listener (see openManagement).
type debugService struct {
	host *Server
}

var _ worldv2connect.DebugServiceHandler = (*debugService)(nil)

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
	context.Context, *connect.Request[worldv2.IntrospectRequest],
) (*connect.Response[worldv2.IntrospectResponse], error) {
	h := d.host
	hash := h.catalog.SchemaHash()

	// The schema and the schedule are fixed once the shard is built, so no tick boundary is
	// needed to read them.
	resp := &worldv2.IntrospectResponse{
		TickRate:      uint32(h.opts.TickRate), //nolint:gosec // a tick rate
		ProtocolEpoch: h.catalog.Epoch(),
		SchemaHash:    hash[:],
		Lock:          h.opts.Lock,
		StreamEpoch:   h.meta.StreamEpoch,
		InitSystems:   debugSystems(h.world.InitSchedule()),
		Systems:       debugSystems(h.world.Schedule()),
	}

	for _, stage := range h.opts.Stages {
		resp.Stages = append(resp.Stages, string(stage))
	}

	schema := h.world.Schema()
	for i := range schema {
		entry := &schema[i]

		typ := &worldv2.DebugType{
			Name:      entry.Name,
			Kind:      string(entry.Kind),
			SyncEvery: uint32(max(entry.SyncEvery, 0)), //nolint:gosec // a small interval
			Senders:   senderNames(entry.From),
			External:  entry.External,
			PerShard:  entry.PerWorld,
		}

		if entry.Kind == world.KindComponent || entry.Kind == world.KindSingleton {
			typ.Visibility = entry.Visibility.String()
		}

		if bound, ok := h.catalog.ByName(entry.Name); ok {
			typ.TypeId = bound.ID
		}

		resp.Types = append(resp.Types, typ)
	}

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

func debugSystems(systems []world.ScheduledSystem) []*worldv2.DebugSystem {
	out := make([]*worldv2.DebugSystem, len(systems))
	for i := range systems {
		sys := &systems[i]
		out[i] = &worldv2.DebugSystem{
			Name:      sys.Name,
			Module:    sys.Module,
			Stage:     string(sys.Stage),
			Reads:     sys.Reads,
			Writes:    sys.Writes,
			Sends:     sys.Sends,
			Receives:  sys.Recvs,
			Commands:  sys.Commands,
			Emits:     sys.Emits,
			Pushes:    sys.Pushes,
			Drains:    sys.Drains,
			Posts:     sys.Posts,
			Resources: sys.Resources,
			Entities:  sys.Entities,
			Reset_:    sys.Reset,
		}
	}

	return out
}

// Pause implements the debug service.
func (d *debugService) Pause(
	ctx context.Context, _ *connect.Request[worldv2.PauseRequest],
) (*connect.Response[worldv2.PauseResponse], error) {
	h := d.host

	var tick world.TickNum

	if err := d.between(ctx, func() {
		h.loop.paused = true
		h.health.playing.Store(false)
		tick = h.world.TickNum()
		// No tick follows to carry the last tick's commit record to storage: hand it over now,
		// so that the tick becomes durable, and its frames go out and the links are told when the
		// writer wakes the loop.
		h.driver.Flush()
	}); err != nil {
		return nil, err
	}

	h.log.Info().Uint64("tick", uint64(tick)).Msg("the shard was paused by the debug service")

	return connect.NewResponse(&worldv2.PauseResponse{TickHeight: uint64(tick)}), nil
}

// Resume implements the debug service.
func (d *debugService) Resume(
	ctx context.Context, _ *connect.Request[worldv2.ResumeRequest],
) (*connect.Response[worldv2.ResumeResponse], error) {
	h := d.host

	if err := d.between(ctx, func() { h.loop.paused = false }); err != nil {
		return nil, err
	}

	h.log.Info().Msg("the shard was resumed by the debug service")

	return connect.NewResponse(&worldv2.ResumeResponse{}), nil
}

// Step implements the debug service.
func (d *debugService) Step(
	ctx context.Context, req *connect.Request[worldv2.StepRequest],
) (*connect.Response[worldv2.StepResponse], error) {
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

		for range ticks {
			select {
			case <-h.loop.stopping:
				canceled = errStopped
			case <-ctx.Done():
				canceled = ctx.Err()
			default:
			}

			if canceled != nil {
				break
			}

			// Each stepped tick is a boundary like any other: the commands that arrived are taken.
			start := time.Now()

			h.sessions.Poll()
			h.tick(start)

			if failed = h.loop.failed; failed != nil {
				break
			}

			h.health.progress()
		}

		// The shard stays paused after the step: the last stepped tick's commit record goes to
		// storage now, not with a next tick.
		if failed == nil {
			h.driver.Flush()
		}

		tick = h.world.TickNum()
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

	return connect.NewResponse(&worldv2.StepResponse{TickHeight: uint64(tick)}), nil
}

// Reset implements the debug service.
func (d *debugService) Reset(
	ctx context.Context, _ *connect.Request[worldv2.ResetRequest],
) (*connect.Response[worldv2.ResetResponse], error) {
	h := d.host

	if !h.hasDebugModule {
		return nil, connect.NewError(connect.CodeUnimplemented,
			errors.New("the shard's manifest does not include server.DebugModule()"))
	}

	// The request is an input of the next tick, logged and replayed with it.
	if err := d.between(ctx, func() {
		h.loop.own = append(h.loop.own, world.Input{Sender: world.HostIdentity, Body: ResetRequested{}})
	}); err != nil {
		return nil, err
	}

	h.log.Info().Msg("a reset of the run was requested by the debug service")

	return connect.NewResponse(&worldv2.ResetResponse{}), nil
}

// GetState implements the debug service.
func (d *debugService) GetState(
	ctx context.Context, req *connect.Request[worldv2.GetStateRequest],
) (*connect.Response[worldv2.GetStateResponse], error) {
	var (
		resp   *worldv2.GetStateResponse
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

// hasDebugModule reports whether a shard's schema declares the debug module's signal.
func hasDebugModule(schema []world.SchemaEntry) bool {
	return slices.ContainsFunc(schema, func(entry world.SchemaEntry) bool {
		return entry.Type == reflect.TypeFor[ResetRequested]() && entry.External
	})
}

// -------------------------------------------------------------------------------------------------
// State
// -------------------------------------------------------------------------------------------------

// rowCost is what the state limit charges for one entity, row, singleton or item besides its
// bytes: its IDs, and the response's framing of it.
const rowCost = 16

// state renders the shard's state. It runs on the tick loop's goroutine, between ticks, and stops
// as soon as what it rendered passes Options.DebugStateLimit, which bounds how long it holds the
// loop.
func (h *Server) state(req *worldv2.GetStateRequest) (*worldv2.GetStateResponse, error) {
	view := h.world.View()
	render := stateRenderer{
		catalog: h.catalog, json: !req.GetOmitJson(), only: req.GetTypes(), limit: h.opts.DebugStateLimit,
	}

	resp := &worldv2.GetStateResponse{
		IsPaused:   h.loop.paused,
		TickHeight: uint64(view.Tick()),
		Digest:     h.world.Digest(),
	}

	if !req.GetOmitEntities() && !render.entities(view, resp) {
		return nil, render.err
	}

	if !render.tables(view, resp) || !render.singletons(view, resp) || !render.queues(view, resp) ||
		!render.outboxes(view, resp) {
		return nil, render.err
	}

	return resp, render.err
}

// entities renders every live entity. It reports false when the state is over the limit.
func (r *stateRenderer) entities(view world.StateView, resp *worldv2.GetStateResponse) bool {
	for i := range view.EntitySlots() {
		slot := view.EntitySlot(i)
		if !slot.Alive {
			continue
		}

		resp.Entities = append(resp.Entities, &worldv2.DebugEntity{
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

// tables renders the component tables asked for. It reports false when the state is over the
// limit.
func (r *stateRenderer) tables(view world.StateView, resp *worldv2.GetStateResponse) bool {
	for i := range view.Tables() {
		table := view.Table(i)

		entry, ok := r.wants(table.Entry())
		if !ok {
			continue
		}

		out := &worldv2.DebugTable{
			TypeId: entry.ID, Name: entry.Name, Visibility: table.Entry().Visibility.String(),
		}

		for row := range table.Len() {
			entity, ptr := table.Row(row)
			payload, text := r.value(entry, ptr)
			out.Rows = append(out.Rows, &worldv2.DebugRow{Entity: uint64(entity), Payload: payload, Json: text})

			if !r.spend(rowCost + len(payload) + len(text)) {
				return false
			}
		}

		resp.Tables = append(resp.Tables, out)
	}

	return true
}

// singletons renders the singletons asked for. It reports false when the state is over the limit.
func (r *stateRenderer) singletons(view world.StateView, resp *worldv2.GetStateResponse) bool {
	for i := range view.Singletons() {
		schema, ptr := view.Singleton(i)

		entry, ok := r.wants(schema)
		if !ok {
			continue
		}

		payload, text := r.value(entry, ptr)
		resp.Singletons = append(resp.Singletons, &worldv2.DebugSingleton{
			TypeId: entry.ID, Name: entry.Name, Payload: payload, Json: text, Visibility: schema.Visibility.String(),
		})

		if !r.spend(rowCost + len(payload) + len(text)) {
			return false
		}
	}

	return true
}

// queues renders the queues asked for. It reports false when the state is over the limit.
func (r *stateRenderer) queues(view world.StateView, resp *worldv2.GetStateResponse) bool {
	for i := range view.Queues() {
		queue := view.Queue(i)

		entry, ok := r.wants(queue.Entry())
		if !ok {
			continue
		}

		out := &worldv2.DebugQueue{TypeId: entry.ID, Name: entry.Name}

		for item := range queue.Len() {
			payload, text := r.value(entry, queue.Item(item))
			out.Items = append(out.Items, &worldv2.DebugItem{Payload: payload, Json: text})

			if !r.spend(rowCost + len(payload) + len(text)) {
				return false
			}
		}

		resp.Queues = append(resp.Queues, out)
	}

	return true
}

// outboxes renders the outboxes asked for. It reports false when the state is over the limit.
func (r *stateRenderer) outboxes(view world.StateView, resp *worldv2.GetStateResponse) bool {
	for i := range view.Outboxes() {
		outbox := view.Outbox(i)

		entry, ok := r.wants(outbox.Entry())
		if !ok {
			continue
		}

		out := &worldv2.DebugOutbox{TypeId: entry.ID, Name: entry.Name}

		for at := range outbox.Len() {
			msg := outbox.Message(at)
			payload, text := r.value(entry, msg.Body)
			out.Messages = append(out.Messages, &worldv2.DebugOutboxMessage{
				Tick: uint64(msg.ID.Tick), Seq: msg.ID.Seq, To: string(msg.To), Payload: payload, Json: text,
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
