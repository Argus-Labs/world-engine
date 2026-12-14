// Command arena serves the same race to browser and Unity clients.
package main

import (
	"github.com/argus-labs/world-engine/examples/arena/server/game"
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/replica"
	"github.com/argus-labs/world-engine/pkg/world/server"
	"github.com/argus-labs/world-engine/pkg/world/session"
)

func main() {
	world.Main(game.Definition(func(opts *server.Options) {
		opts.Interest = func(w *world.World) replica.Interest { return &track{world: w} }
	}))
}

type track struct {
	world   *world.World
	visible replica.EntitySet
}

// Only nearby racers are public. The private seat and shared prize don't need filtering.
func (t *track) Visible(viewer world.Identity) replica.EntitySet {
	t.visible.Clear()
	roster, _ := world.GetSingleton[session.Roster](t.world)
	// A reconnect baseline precedes the next Connected signal during the grace period.
	root, _ := roster.Members.Get(viewer)

	me, joined := world.Get[game.Racer](t.world, root)
	if joined {
		for _, e := range roster.Members.All() {
			other, ok := world.Get[game.Racer](t.world, e)
			if ok && other.X >= me.X-6 && other.X <= me.X+6 {
				t.visible.Add(e)
			}
		}
	}

	return t.visible
}
