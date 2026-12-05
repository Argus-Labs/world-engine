package cardinal

import (
	"fmt"
	"reflect"
)

// Part is one entry in a module manifest.
type Part interface {
	part()
	register(s *Shard, modName string) error
	isSystem() bool
}

// ModuleDef is a named bundle of state, messages, and systems.
type ModuleDef struct {
	Name  string
	parts []Part
}

// Module declares a module. Its name namespaces every table, singleton, command, and event.
func Module(name string, parts ...Part) ModuleDef {
	return ModuleDef{
		Name:  name,
		parts: parts,
	}
}

func validateValueType(t reflect.Type, kind string) error {
	if t == nil {
		return fmt.Errorf("%w: %s type is nil", ErrInvalidType, kind)
	}

	if t.Kind() == reflect.Pointer {
		return fmt.Errorf("%w: %s %s must be a value type, not a pointer", ErrInvalidType, kind, t.String())
	}

	if t.Name() == "" {
		return fmt.Errorf("%w: %s %s must be a named type", ErrInvalidType, kind, t.String())
	}

	return nil
}

func extractVisibility(opts []Option) Visibility {
	vis := Private

	for _, opt := range opts {
		if v, ok := opt.(Visibility); ok {
			vis = v
		}
	}

	return vis
}

// componentPart registers a Component[T] table.
type componentPart[T any] struct {
	vis Visibility
}

func (componentPart[T]) part()          {}
func (componentPart[T]) isSystem() bool { return false }

func (p componentPart[T]) register(s *Shard, modName string) error {
	goType := reflect.TypeFor[T]()
	if err := validateValueType(goType, "component"); err != nil {
		return err
	}

	wireName := modName + "." + goType.Name()
	if err := s.claimType(goType, wireName); err != nil {
		return err
	}

	tbl := newTable[T](wireName, p.vis, s.entities)
	s.tables = append(s.tables, tbl)
	s.tablesByType[goType] = tbl

	return nil
}

// Component declares a table keyed by Entity. Rows die with their entity.
func Component[T any](opts ...Option) Part {
	return componentPart[T]{vis: extractVisibility(opts)}
}

// singletonPart registers a Singleton[T] single-row table.
type singletonPart[T any] struct {
	vis Visibility
}

func (singletonPart[T]) part()          {}
func (singletonPart[T]) isSystem() bool { return false }

func (p singletonPart[T]) register(s *Shard, modName string) error {
	goType := reflect.TypeFor[T]()
	if err := validateValueType(goType, "singleton"); err != nil {
		return err
	}

	wireName := modName + "." + goType.Name()
	if err := s.claimType(goType, wireName); err != nil {
		return err
	}

	cell := newSingleton[T](wireName, p.vis)
	s.singletons = append(s.singletons, cell)
	s.singletonsByType[goType] = cell

	return nil
}

// Singleton declares a single-row table owned by a module (initialized to the zero value of T).
func Singleton[T any](opts ...Option) Part {
	return singletonPart[T]{vis: extractVisibility(opts)}
}

// signalPart registers an intra-tick Signal[T] stream.
type signalPart[T any] struct{}

func (signalPart[T]) part()          {}
func (signalPart[T]) isSystem() bool { return false }

func (signalPart[T]) register(s *Shard, modName string) error {
	goType := reflect.TypeFor[T]()
	if err := validateValueType(goType, "signal"); err != nil {
		return err
	}

	wireName := modName + "." + goType.Name()
	if err := s.claimType(goType, wireName); err != nil {
		return err
	}

	sig := newSignal[T](wireName)
	s.signals = append(s.signals, sig)
	s.signalsByType[goType] = sig

	return nil
}

// Signal declares an intra-tick typed stream for system-to-system communication.
// Signals are ephemeral and cleared automatically at the end of every tick.
func Signal[T any]() Part {
	return signalPart[T]{}
}

// commandPart registers an inbound Command[T].
type commandPart[T any] struct{}

func (commandPart[T]) part()          {}
func (commandPart[T]) isSystem() bool { return false }

func (commandPart[T]) register(s *Shard, modName string) error {
	goType := reflect.TypeFor[T]()
	if err := validateValueType(goType, "command"); err != nil {
		return err
	}

	wireName := modName + "." + goType.Name()
	if err := s.claimType(goType, wireName); err != nil {
		return err
	}

	q := newCmdQueue[T](wireName)
	s.cmds = append(s.cmds, q)
	s.cmdsByType[goType] = q

	return nil
}

// Command declares an inbound message from clients.
func Command[T any](_ ...Option) Part {
	return commandPart[T]{}
}

// eventPart registers an outbound Event[T].
type eventPart[T any] struct {
	about func(T) Entity
}

func (eventPart[T]) part()          {}
func (eventPart[T]) isSystem() bool { return false }

func (p eventPart[T]) register(s *Shard, modName string) error {
	goType := reflect.TypeFor[T]()
	if err := validateValueType(goType, "event"); err != nil {
		return err
	}

	wireName := modName + "." + goType.Name()
	if err := s.claimType(goType, wireName); err != nil {
		return err
	}

	stream := newEventStream[T](wireName, p.about)
	s.events = append(s.events, stream)
	s.eventsByType[goType] = stream

	return nil
}

// Event declares an outbound message to clients.
func Event[T any](opts ...Option) Part {
	var about func(T) Entity

	for _, opt := range opts {
		if a, ok := opt.(aboutOption[T]); ok {
			about = a.fn
		}
	}

	return eventPart[T]{about: about}
}

// systemPart registers a struct system S.
type systemPart[S interface{ Run(Tick) }] struct {
	templates []S
}

func (systemPart[S]) part()          {}
func (systemPart[S]) isSystem() bool { return true }

func (p systemPart[S]) register(s *Shard, modName string) error {
	if len(p.templates) > 1 {
		return fmt.Errorf("%w: System accepts at most one template value, got %d", ErrInvalidSystem, len(p.templates))
	}

	var instance S
	if len(p.templates) == 1 {
		instance = p.templates[0]
	}

	return registerSystemValue(s, modName, instance)
}

// System registers a system whose struct fields declare its dependencies and access set.
// Optional single init value preserves non-framework read-only configuration fields (e.g. catalogs).
// Systems run in manifest order; non-conflicting adjacent systems may run in parallel.
func System[S interface{ Run(Tick) }](init ...S) Part {
	return systemPart[S]{templates: init}
}
