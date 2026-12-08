// Package sysstate is the fixture of the sysstate analyzer.
package sysstate

import "cardinal"

type Health struct{ HP int }

type Damage struct{ Amount int }

type tuning struct {
	Scale  int
	Limits [4]int
}

// handles groups handles the way a large system does; the framework binds through it.
type handles struct {
	Health cardinal.Write[Health]
	Hits   cardinal.Send[Damage]
}

// RegenSystem has a pointer receiver, so every write to a plain field outlives the tick.
type RegenSystem struct {
	Health cardinal.Write[Health]
	Hits   cardinal.Send[Damage]
	handles

	Rate    int
	Tuning  tuning
	scratch []cardinal.Entity
	seen    map[cardinal.Entity]bool
	ticks   int
	last    *Health
}

func (s *RegenSystem) Run(t cardinal.Tick) {
	s.ticks++                        // want `system field ticks is written by a method of the system; non-handle fields are immutable config`
	s.Rate = int(t.Number)           // want `system field Rate is written by a method of the system`
	s.Tuning.Scale = 2               // want `system field Tuning is written by a method of the system`
	s.Tuning.Limits[1] = 3           // want `system field Tuning is written by a method of the system`
	s.scratch = s.scratch[:0]        // want `system field scratch is written by a method of the system`
	s.scratch = append(s.scratch, 1) // want `system field scratch is written by a method of the system`
	s.seen[1] = true                 // want `system field seen is written by a method of the system`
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
	Health  cardinal.Read[Health]
	Rate    int
	Limits  [4]int
	scratch []int
	seen    map[cardinal.Entity]bool
	last    *Health
}

func (s ValueSystem) Run(cardinal.Tick) {
	// These change the copy only: no diagnostics.
	s.Rate = 3
	s.Limits[0] = 1
	s.scratch = nil

	s.scratch[0] = 1   // want `system field scratch is written by a method of the system`
	s.seen[2] = true   // want `system field seen is written by a method of the system`
	s.last.HP = 4      // want `system field last is written by a method of the system`
	*s.last = Health{} // want `system field last is written by a method of the system`
}

// NotASystem has no Run(cardinal.Tick): its methods may write its fields.
type NotASystem struct{ count int }

func (n *NotASystem) Run()      { n.count++ }
func (n *NotASystem) Add(d int) { n.count += d }

// A function that is not a method writes whatever it likes.
func configure(s *RegenSystem) { s.Rate = 5 }

// The escape hatch.
type CachedSystem struct {
	Health cardinal.Read[Health]
	buf    []int
}

func (s *CachedSystem) Run(cardinal.Tick) {
	s.buf = s.buf[:0] //cardinal:allow sysstate scratch buffer, emptied at the start of every tick
}
