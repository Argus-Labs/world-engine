package server

import (
	"slices"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// Define captures deployment settings for one generated game. Only stage
// order is needed to inspect the schedule in memory. The server applies the
// deployment clock and opens the journal when it runs.
func Define(
	mods []world.ModuleDef, lock string, codecs []wire.Generated, configure ...func(*Options),
) world.Definition {
	opts := FromEnv()
	opts.Lock, opts.Codecs = lock, slices.Clone(codecs)

	for _, apply := range configure {
		apply(&opts)
	}

	opts.Stages = slices.Clone(opts.Stages)

	return world.Define(world.Options{Stages: opts.Stages}, mods, func(all ...world.ModuleDef) {
		Main(opts, all...)
	}).WithRunner(func(all ...world.ModuleDef) error {
		return Run(opts, all...)
	})
}
