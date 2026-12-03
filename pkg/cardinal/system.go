package cardinal

import (
	"fmt"
	"reflect"
	"runtime"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/telemetry/trace"
	"github.com/rotisserie/eris"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// System is a unit of game logic that runs once per tick phase. Run receives the world it was
// registered with; component, command, event, and system-event handles live as fields on the
// implementing struct (or are captured by functions registered with World.AddSystem).
type System interface {
	Run(w *World)
}

// -------------------------------------------------------------------------------------------------
// Phases & system metadata
// -------------------------------------------------------------------------------------------------

// Phase is the stage of the update cycle a system runs in. Systems in a phase run in the order
// they were registered.
type Phase uint8

// SystemHook is the former name of Phase.
//
// Deprecated: Use Phase.
type SystemHook = Phase

const (
	// PreUpdate runs before the main update.
	PreUpdate Phase = 0
	// Update runs during the main update phase.
	Update Phase = 1
	// PostUpdate runs after the main update.
	PostUpdate Phase = 2
	// Init runs once during world initialization.
	Init Phase = 3
)

type systemMetadata struct {
	name string
	fn   func()
}

type systemInfo struct {
	id   int
	name string
}

type scheduleInfo struct {
	phase   Phase
	systems []systemInfo
}

// -------------------------------------------------------------------------------------------------
// Options
// -------------------------------------------------------------------------------------------------

// systemConfig holds all configurable options for system registration.
type systemConfig struct {
	// The phase of the update cycle the system runs in.
	phase Phase
	// Optional explicit system name (useful for closures constructed by a factory).
	name string
}

// SystemOption is a function that configures a systemConfig.
type SystemOption func(*systemConfig)

// WithPhase sets the phase a system runs in. Systems without it run in Update.
func WithPhase(phase Phase) SystemOption {
	return func(cfg *systemConfig) { cfg.phase = phase }
}

// WithName overrides the system name recorded in scheduler introspection and traces.
// Useful with World.AddSystem when a factory registers multiple closures from the same function.
func WithName(name string) SystemOption {
	return func(cfg *systemConfig) { cfg.name = name }
}

// WithHook is the former name of WithPhase.
//
// Deprecated: Use WithPhase.
func WithHook(phase Phase) SystemOption {
	return WithPhase(phase)
}

// -------------------------------------------------------------------------------------------------
// Registration
// -------------------------------------------------------------------------------------------------

func (w *World) registerSystemFn(name string, phase Phase, fn func()) error {
	switch phase {
	case Init, PreUpdate, Update, PostUpdate:
		assert.That(int(phase) < len(w.systems), "invalid system phase index")
		w.systems[phase] = append(w.systems[phase], systemMetadata{name: name, fn: fn})
	default:
		return eris.Errorf("invalid system phase %d", phase)
	}

	return nil
}

func (w *World) schedules() []scheduleInfo {
	out := make([]scheduleInfo, 4)
	for phase := range 4 {
		systems := make([]systemInfo, len(w.systems[phase]))
		for i, sys := range w.systems[phase] {
			systems[i] = systemInfo{
				id:   i,
				name: sys.name,
			}
		}

		out[phase] = scheduleInfo{phase: Phase(phase), systems: systems}
	}

	return out
}

// RegisterSystem registers a system for the phase in opts (Update by default). Register the
// components, commands, events, and system events a system uses before RegisterSystem.
//
// Any zero-valued exported handle or query field on *S (Component, Singleton, Command, Event,
// SystemEvent, RemoteCommand, EntityQuery, PairQuery, TripleQuery, QuadQuery) is populated
// automatically from w at registration time, including exported fields of structs that S holds by
// value (embedded or named) or through a non-nil embedded pointer. Named pointer fields are not
// followed. Query fields accept the struct tag `cardinal:"exact"` to apply Exact(), and any field
// accepts `cardinal:"-"` to opt out.
//
// Already-populated fields are preserved untouched, but RegisterSystem panics if one holds a handle
// or query from another world, if its struct tag is invalid, or if it is a query tagged
// `cardinal:"exact"` that is not Exact.
//
// RegisterSystem panics, naming the field, on a zero handle or query it cannot populate: one in an
// unexported field, in a slice, array, or map, behind a nil embedded pointer, or anywhere in a
// system passed by value. Populate such fields before registering, or tag them `cardinal:"-"`.
func (w *World) RegisterSystem(s System, opts ...SystemOption) {
	if w.started {
		panic(ErrWorldStarted)
	}
	// Reject a nil interface or typed nil pointer. Both would register under a valid name and then
	// dereference nil inside Run on the first tick, so registration rejects them while the caller
	// can still see which system it was.
	if v := reflect.ValueOf(s); s == nil || (v.Kind() == reflect.Pointer && v.IsNil()) {
		panic(eris.Errorf("system %T is nil; register a constructed instance", s))
	}

	bindSystem(w, s)

	cfg := systemConfig{phase: Update}
	for _, opt := range opts {
		opt(&cfg)
	}

	name := cfg.name
	if name == "" {
		name = fmt.Sprintf("%T", s)
	}

	phaseName := phaseToProto(cfg.phase).String()

	// The attributes are fixed per system, so they are built once here.
	attrs := oteltrace.WithAttributes(attrSystemName.String(name), attrSystemHook.String(phaseName))
	fn := func() { w.runSystemFn(name, attrs, s.Run) }

	if err := w.registerSystemFn(name, cfg.phase, fn); err != nil {
		panic(eris.Wrapf(err, "error registering system"))
	}
}

// AddSystem registers a system function for the phase in opts (Update by default). Use closures to
// capture typed component, command, event, and system-event handles directly. Pass WithName when
// registering multiple closures from the same factory function so each gets a distinct name.
func (w *World) AddSystem(fn func(*World), opts ...SystemOption) {
	if w.started {
		panic(ErrWorldStarted)
	}

	if fn == nil {
		panic(eris.New("system function is nil"))
	}

	cfg := systemConfig{phase: Update}
	for _, opt := range opts {
		opt(&cfg)
	}

	name := cfg.name
	if name == "" {
		name = funcName(fn)
	}

	phaseName := phaseToProto(cfg.phase).String()
	attrs := oteltrace.WithAttributes(attrSystemName.String(name), attrSystemHook.String(phaseName))
	wrapped := func() { w.runSystemFn(name, attrs, fn) }

	if err := w.registerSystemFn(name, cfg.phase, wrapped); err != nil {
		panic(eris.Wrapf(err, "error registering system"))
	}
}

func funcName(fn func(*World)) string {
	if f := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()); f != nil && f.Name() != "" {
		return f.Name()
	}

	return "func(*cardinal.World)"
}

// runSystemFn runs run as a child span of the current tick (or init) span, named after the system
// so trace views and per-span latency tell systems apart, and which run sees through Context while
// it runs. When the tick span is not recording (tracing disabled or the tick sampled out) the child
// would be discarded anyway, so it is skipped to keep the per-system cost minimal.
func (w *World) runSystemFn(name string, attrs oteltrace.SpanStartEventOption, run func(*World)) {
	if tickCtx := w.traceCtx; oteltrace.SpanFromContext(tickCtx).IsRecording() {
		ctx, span := trace.New(tickCtx, name, attrs)

		w.traceCtx = ctx
		defer func() { w.traceCtx = tickCtx }()
		defer span.End()
	}

	run(w)
}
