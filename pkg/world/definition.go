package world

import (
	"errors"
	"slices"
)

// ErrWorldStarted means that serving would discard an in-memory simulation.
var ErrWorldStarted = errors.New("world: cannot serve a world already started in memory")

// Definition describes a game independently of any running simulation.
// A generated definition can be reused to construct multiple worlds.
type Definition struct {
	modules []ModuleDef
	options Options
	run     func(...ModuleDef)
}

// Define binds a server to the complete game. Server adapters supply this
// binding so the simulation never needs to import networking packages.
func Define(opts Options, modules []ModuleDef, run func(...ModuleDef)) Definition {
	opts.Stages = slices.Clone(opts.Stages)

	return Definition{modules: slices.Clone(modules), options: opts, run: run}
}

// Modules returns a copy of the manifest, in execution order.
func (d Definition) Modules() []ModuleDef {
	return slices.Clone(d.modules)
}

// Main runs a game binary. Its server chooses the command-line mode and
// the journal's genesis before building the simulation, and owns the process
// exit status. Use [New] for inspection or in-memory simulation.
func Main(def Definition) {
	def.run(def.Modules()...)
}
