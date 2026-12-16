package world

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
)

// StageName names a stage. Stages give a world-wide run order that cuts across modules.
type StageName string

// Stage assigns the systems among parts to a named stage. A world that uses stages lists them, in
// run order, in Options.Stages; every system then runs by stage, then module, then manifest
// order. Parts that are not systems are declared as if Stage were not there.
func Stage(name StageName, parts ...Part) Part {
	return stagePart{name: name, parts: slices.Clone(parts)}
}

type stagePart struct {
	name  StageName
	parts []Part
}

func (stagePart) part() {}

func (p stagePart) install(b *worldBuilder, module moduleRef, stage *StageName) error {
	if stage != nil {
		return fmt.Errorf("%w: stage %q is nested inside stage %q", ErrInvalidSystem, p.name, *stage)
	}

	for _, part := range p.parts {
		if part == nil {
			return fmt.Errorf("%w: nil part in stage %q", ErrInvalidOption, p.name)
		}

		if err := part.install(b, module, &p.name); err != nil {
			return err
		}
	}

	return nil
}

// ScheduledSystem describes one system in a world's schedule.
type ScheduledSystem struct {
	// Name is "<module>.<TypeName>".
	Name   string
	Module string
	Stage  StageName
	Type   reflect.Type

	// The system's access set, as wire names.
	Reads    []string
	Writes   []string
	Sends    []string
	Recvs    []string
	Commands []string
	Emits    []string
	// Pushes and Drains are the queues the system pushes to and drains.
	Pushes []string
	Drains []string
	// Posts are the outboxes the system posts to.
	Posts []string
	// Resources are the derived resources the system holds.
	Resources []string
	// Entities is set when the system can spawn and destroy.
	Entities bool
	// Reset is set when the system can request a reset of the run.
	Reset bool

	// Wave groups adjacent systems whose access sets do not conflict. The world runs systems one
	// after another whatever the wave; this is an analysis of what could run side by side.
	Wave int
}

// Schedule returns the systems in the order Tick runs them, with their stages and access sets.
func (s *World) Schedule() []ScheduledSystem {
	return describeSystems(s.systems)
}

// InitSchedule returns the Init systems in execution order.
func (s *World) InitSchedule() []ScheduledSystem {
	return describeSystems(s.inits)
}

func names(entries []*SchemaEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}

	return out
}

func describeSystems(systems []*registeredSystem) []ScheduledSystem {
	out := make([]ScheduledSystem, len(systems))
	wave, waveStart := 0, 0

	for i, sys := range systems {
		for _, earlier := range systems[waveStart:i] {
			if earlier.access.conflicts(&sys.access) {
				wave++
				waveStart = i

				break
			}
		}

		out[i] = ScheduledSystem{
			Name:     sys.name,
			Module:   sys.module,
			Stage:    sys.stage,
			Type:     sys.typ,
			Reads:    names(sys.access.reads),
			Writes:   names(sys.access.writes),
			Sends:    names(sys.access.sends),
			Recvs:    names(sys.access.recvs),
			Commands: names(sys.access.cmds),
			Emits:    names(sys.access.emits),
			Pushes:   names(sys.access.pushes),
			Drains:   names(sys.access.drains),
			Posts:    names(sys.access.posts),
			// A copy, like the lists above: the caller may keep and change what it is given.
			Resources: slices.Clone(sys.access.resources),
			Entities:  sys.access.entities,
			Reset:     sys.access.reset,
			Wave:      wave,
		}
	}

	return out
}

// accessSet is what a system's handle fields say it touches.
type accessSet struct {
	reads  []*SchemaEntry // components and singletons it reads
	writes []*SchemaEntry // components and singletons it writes
	sends  []*SchemaEntry
	recvs  []*SchemaEntry
	cmds   []*SchemaEntry
	emits  []*SchemaEntry
	pushes []*SchemaEntry
	drains []*SchemaEntry
	posts  []*SchemaEntry
	// resources are the names of the derived resources it holds.
	resources []string
	entities  bool
	reset     bool
}

func addEntry(list []*SchemaEntry, entry *SchemaEntry) []*SchemaEntry {
	if slices.Contains(list, entry) {
		return list
	}

	return append(list, entry)
}

func (a *accessSet) addRead(e *SchemaEntry)  { a.reads = addEntry(a.reads, e) }
func (a *accessSet) addWrite(e *SchemaEntry) { a.writes = addEntry(a.writes, e) }
func (a *accessSet) addSend(e *SchemaEntry)  { a.sends = addEntry(a.sends, e) }
func (a *accessSet) addRecv(e *SchemaEntry)  { a.recvs = addEntry(a.recvs, e) }
func (a *accessSet) addCmd(e *SchemaEntry)   { a.cmds = addEntry(a.cmds, e) }
func (a *accessSet) addEmit(e *SchemaEntry)  { a.emits = addEntry(a.emits, e) }
func (a *accessSet) addPush(e *SchemaEntry)  { a.pushes = addEntry(a.pushes, e) }
func (a *accessSet) addDrain(e *SchemaEntry) { a.drains = addEntry(a.drains, e) }
func (a *accessSet) addPost(e *SchemaEntry)  { a.posts = addEntry(a.posts, e) }

func addName(list []string, name string) []string {
	if slices.Contains(list, name) {
		return list
	}

	return append(list, name)
}

func overlaps(a, b []*SchemaEntry) bool {
	for _, e := range a {
		if slices.Contains(b, e) {
			return true
		}
	}

	return false
}

// conflicts reports whether two systems could not run at the same time: one writes what the other
// reads or writes, one receives a signal the other sends, both send one signal or emit one event
// (a stream's order is schedule order), both touch one queue or one derived resource, both post
// messages (a tick numbers its posts across every outbox), or either spawns and destroys.
func (a *accessSet) conflicts(b *accessSet) bool {
	return a.entities || b.entities || (len(a.posts) > 0 && len(b.posts) > 0) ||
		overlaps(a.writes, b.writes) || overlaps(a.writes, b.reads) || overlaps(b.writes, a.reads) ||
		overlaps(a.sends, b.recvs) || overlaps(b.sends, a.recvs) ||
		overlaps(a.sends, b.sends) || overlaps(a.emits, b.emits) ||
		overlaps(a.pushes, b.pushes) || overlaps(a.pushes, b.drains) || overlaps(b.pushes, a.drains) ||
		slices.ContainsFunc(a.resources, func(name string) bool { return slices.Contains(b.resources, name) })
}

// pendingSystem is a system waiting for every type to be registered before it is bound.
type pendingSystem struct {
	module   moduleRef
	manifest int
	stage    StageName
	staged   bool
	init     bool
	bind     func(s *World, module string) (*registeredSystem, error)
}

// bindSystems binds the pending systems now that every type is known, orders them by stage, then
// module, then manifest position, and runs the startup checks.
func (b *worldBuilder) bindSystems(stages []StageName) error {
	s := b.world

	for _, p := range b.pending {
		sys, err := p.bind(s, p.module.name)
		if err != nil {
			return err
		}

		sys.stage = p.stage
		sys.moduleIdx, sys.manifestIdx = p.module.index, p.manifest

		switch {
		case p.staged:
			sys.stageIdx = slices.Index(stages, p.stage)
			if sys.stageIdx < 0 {
				return fmt.Errorf(
					"%w: %q, used by %s, is not in Options.Stages",
					ErrUnknownStage,
					p.stage,
					sys.name,
				)
			}
		case len(stages) > 0:
			return fmt.Errorf("%w: %s", ErrUnstagedSystem, sys.name)
		}

		if p.init {
			s.inits = append(s.inits, sys)
		} else {
			s.systems = append(s.systems, sys)
		}
	}

	for _, q := range s.cmds {
		if !q.hasHandler() {
			return fmt.Errorf("%w: %s", ErrCommandWithoutHandler, q.schema().Name)
		}
	}

	for _, q := range s.queues {
		if base := q.base(); !base.drained {
			return fmt.Errorf("%w: %s", ErrQueueWithoutDrainer, base.entry.Name)
		}
	}

	slices.SortStableFunc(s.systems, compareSystems)
	slices.SortStableFunc(s.inits, compareSystems)

	return checkSignals(s.systems)
}

func compareSystems(a, b *registeredSystem) int {
	return cmp.Or(
		cmp.Compare(a.stageIdx, b.stageIdx),
		cmp.Compare(a.moduleIdx, b.moduleIdx),
		cmp.Compare(a.manifestIdx, b.manifestIdx),
	)
}

// checkSignals enforces the two rules that make a lost signal a startup error: a system that
// sends a signal must have a receiver scheduled after it, and a system that receives one must
// have a sender scheduled before it unless the host may inject the signal.
func checkSignals(systems []*registeredSystem) error {
	for i, sys := range systems {
		for _, sig := range sys.access.sends {
			if !slices.ContainsFunc(systems[i+1:], func(later *registeredSystem) bool {
				return slices.Contains(later.access.recvs, sig)
			}) {
				return fmt.Errorf("%w: %s sent by %s", ErrSignalNeverRead, sig.Name, sys.name)
			}
		}

		for _, sig := range sys.access.recvs {
			if sig.External {
				continue
			}

			if !slices.ContainsFunc(systems[:i], func(earlier *registeredSystem) bool {
				return slices.Contains(earlier.access.sends, sig)
			}) {
				return fmt.Errorf("%w: %s received by %s", ErrSignalNeverSent, sig.Name, sys.name)
			}
		}
	}

	return nil
}
