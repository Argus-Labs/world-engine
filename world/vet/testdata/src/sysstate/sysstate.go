// Package sysstate is the fixture of the sysstate analyzer.
package sysstate

import "github.com/argus-labs/world-engine/world"

type Health struct{ HP int }

type Damage struct{ Amount int }

type tuning struct {
	Scale  int
	Limits [4]int
}

// handles groups handles the way a large system does; the framework binds through it.
type handles struct {
	Health world.Write[Health]
	Hits   world.Send[Damage]
}

// RegenSystem has a pointer receiver, so every write to a plain field outlives the tick.
type RegenSystem struct {
	Health world.Write[Health]
	Hits   world.Send[Damage]
	handles

	Rate    int
	Tuning  tuning
	scratch []world.Entity
	seen    map[world.Entity]bool
	ticks   int
	last    *Health
}

func (s *RegenSystem) Run(t world.Tick) {
	s.ticks++                        // want `system field ticks is written by a method of the system; non-handle fields are immutable config`
	s.Rate = int(t.Number)           // want `system field Rate is written by a method of the system`
	s.Tuning.Scale = 2               // want `system field Tuning is written by a method of the system`
	s.Tuning.Limits[1] = 3           // want `system field Tuning is written by a method of the system`
	s.scratch = s.scratch[:0]        // want `system field scratch is written by a method of the system`
	s.scratch = append(s.scratch, 1) // want `system field scratch is written by a method of the system`
	s.seen[1] = true                 // want `system field seen is written by a method of the system`
	delete(s.seen, 1)                // want `system field seen is written by a method of the system`
	clear(s.seen)                    // want `system field seen is written by a method of the system`
	clear(s.scratch)                 // want `system field scratch is written by a method of the system`
	for s.ticks = range 3 {          // want `system field ticks is written by a method of the system`
	}
	for _, s.Rate = range []int{1} { // want `system field Rate is written by a method of the system`
	}
	s.last.HP, s.Rate = 1, 2         // want `system field last is written` `system field Rate is written`
	(*s).ticks += 2                  // want `system field ticks is written by a method of the system`

	// Handles are the framework's to bind and the system's to use: no diagnostics.
	s.Health.Set(1, Health{HP: s.Rate})
	s.Hits.Send(Damage{Amount: 1})
	s.handles.Hits.Send(Damage{Amount: 2})

	// Locals are scratch space.
	local := s.Tuning
	local.Scale = 9
	count := 0
	count++

	_ = local
	_ = count
}

// A helper method of a system is still a method of the system.
func (s *RegenSystem) reset() {
	s.ticks = 0 // want `system field ticks is written by a method of the system`
}

// ValueSystem has a value receiver: a write to a field changes a copy, unless it lands in memory
// the copies share.
type ValueSystem struct {
	Health  world.Read[Health]
	Rate    int
	Limits  [4]int
	scratch []int
	seen    map[world.Entity]bool
	last    *Health
}

func (s ValueSystem) Run(world.Tick) {
	// These change the copy only: no diagnostics.
	s.Rate = 3
	s.Limits[0] = 1
	s.scratch = nil

	s.scratch[0] = 1   // want `system field scratch is written by a method of the system`
	s.seen[2] = true   // want `system field seen is written by a method of the system`
	delete(s.seen, 2)  // want `system field seen is written by a method of the system`
	clear(s.seen)      // want `system field seen is written by a method of the system`
	clear(s.scratch)   // want `system field scratch is written by a method of the system`
	for s.scratch[0] = range 2 { // want `system field scratch is written by a method of the system`
	}
	for s.Rate = range 2 {
	}
	s.last.HP = 4      // want `system field last is written by a method of the system`
	*s.last = Health{} // want `system field last is written by a method of the system`
}

// Deeply nested handle groups (>4 levels) and recursive structs are traversed without depth cutoff
// or infinite recursion.
type (
	deep5 struct {
		Health world.Read[Health]
		Rate   int
	}
	deep4 struct{ L5 deep5 }
	deep3 struct{ L4 deep4 }
	deep2 struct{ L3 deep3 }
	deep1 struct{ L2 deep2 }
)

type recursiveNode struct {
	Next *recursiveNode
	Val  int
}

type DeepSystem struct {
	L1   deep1
	Node *recursiveNode
}

func (s *DeepSystem) Run(world.Tick) {
	s.L1.L2.L3.L4.L5.Rate = 1 // want `system field L1.L2.L3.L4.L5.Rate is written by a method of the system`
	s.Node.Val = 2            // want `system field Node is written by a method of the system`

	// Replacing the handle-bearing struct itself is allowed.
	s.L1 = deep1{}
}

// group bundles handles with plain fields, the way a large system does. The plain fields are
// configuration like any other.
type group struct {
	Health  world.Write[Health]
	Weights []int
	Rate    int
	*limits
}

type limits struct{ Max int }

// GroupSystem embeds one handle group and names another.
type GroupSystem struct {
	group

	Named group
}

func (s GroupSystem) Run(world.Tick) {
	s.Weights[0]++         // want `system field group.Weights is written by a method of the system`
	s.Named.Weights[1] = 2 // want `system field Named.Weights is written by a method of the system`
	s.Max = 3              // want `system field group.limits is written by a method of the system`

	// These change the copy only: no diagnostics.
	s.Rate = 4
	s.Weights = nil
	s.Named.Rate = 5
}

// PointerGroupSystem writes the same kind of fields through a pointer receiver, and fields of
// framework value types: an Entity or a List in a system is configuration, not a handle.
type PointerGroupSystem struct {
	group

	Target world.Entity
	Seen   world.List[world.Entity]
}

func (s *PointerGroupSystem) Run(world.Tick) {
	s.Rate = 1                          // want `system field group.Rate is written by a method of the system`
	s.Target = 2                        // want `system field Target is written by a method of the system`
	s.Seen = world.List[world.Entity]{} // want `system field Seen is written by a method of the system`

	// Handles, and a whole group of them, are the framework's to bind: no diagnostics.
	s.Health = world.Write[Health]{}
	s.group = group{}
}

// NotASystem has no Run(world.Tick): its methods may write its fields.
type NotASystem struct{ count int }

func (n *NotASystem) Run()      { n.count++ }
func (n *NotASystem) Add(d int) { n.count += d }

// A function that is not a method writes whatever it likes.
func configure(s *RegenSystem) { s.Rate = 5 }

// The escape hatch.
type CachedSystem struct {
	Health world.Read[Health]
	buf    []int
}

func (s *CachedSystem) Run(world.Tick) {
	s.buf = s.buf[:0] //world:allow sysstate scratch buffer, emptied at the start of every tick
}
