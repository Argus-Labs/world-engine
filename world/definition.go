package world

import (
	"errors"
	"slices"
)

// ErrWorldStarted means that serving would discard an in-memory simulation.
var ErrWorldStarted = errors.New("world: cannot serve a world already started in memory")

// Manifest is the input to New and worldtest.New. A single [ModuleDef]
// supplies default settings. A generated [Definition] supplies the whole game.
type Manifest interface {
	manifest()
}

func (ModuleDef) manifest()  {}
func (Definition) manifest() {}

// Definition describes a runnable game independently of its simulation state.
type Definition struct {
	modules []ModuleDef
	options Options
	run     func(...ModuleDef)
}

// Define binds a server to the complete game. Generated games provide this
// binding so modules can be shared between games and used in isolation.
func Define(opts Options, modules []ModuleDef, run func(...ModuleDef)) Definition {
	opts.Stages = slices.Clone(opts.Stages)

	return Definition{modules: slices.Clone(modules), options: opts, run: run}
}

// Modules returns a copy of the manifest in execution order.
func (d Definition) Modules() []ModuleDef { return slices.Clone(d.modules) }

// SimulationConfig returns independent settings and modules for a local
// simulation. Use [New] unless you need to override settings before startup.
func SimulationConfig(m Manifest) (Options, []ModuleDef, error) {
	def, err := resolve(m)
	if err != nil {
		return Options{}, nil, err
	}

	opts := def.options
	opts.Stages = slices.Clone(opts.Stages)

	return opts, def.Modules(), nil
}

func resolve(m Manifest) (Definition, error) {
	switch v := m.(type) {
	case ModuleDef:
		return Definition{modules: []ModuleDef{v}}, nil
	case *ModuleDef:
		if v != nil {
			return resolve(*v)
		}
	case Definition:
		if v.run != nil {
			return v, nil
		}
	case *Definition:
		if v != nil {
			return resolve(*v)
		}
	}

	return Definition{}, errors.New("world: missing module or game definition")
}

// Main runs a game binary. Its server chooses the command-line mode and
// the journal's genesis before building the simulation, and owns the process
// exit status. Use [New] for inspection or in-memory simulation.
func Main(def Definition) {
	if def.run == nil {
		panic("world.Main requires a generated game definition")
	}

	def.run(def.Modules()...)
}
