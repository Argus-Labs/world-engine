package server

import (
	"slices"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// Define captures deployment settings for one generated game. The returned [world.Definition] can
// be opened in memory by tests via [world.NewDefinition] or executed as a server process via
// [world.Main].
func Define(
	factory world.Factory, lock string, codecs []wire.Generated, configure ...func(*Options),
) world.Definition {
	opts := FromEnv()
	opts.Lock, opts.Codecs = lock, slices.Clone(codecs)

	for _, apply := range configure {
		apply(&opts)
	}

	return world.Define(factory, world.Options{
		TickRate: opts.TickRate,
		Genesis:  opts.Genesis,
		Outbox:   opts.Outbox,
	}, func(def world.Definition) {
		Main(opts, def.Factory())
	})
}
