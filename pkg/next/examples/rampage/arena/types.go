package arena

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// --- Components ---

// Hero is what the arena keeps for a hero beside combat's rows: its seat and when its attacks are
// ready again. Only the hero's own player is sent it, so the one row a client holds is its hero's.
type Hero struct {
	// Seat is the hero's number in the run, from 0, in the order the heroes were seated.
	Seat uint32
	// CastReadyAt and SwingReadyAt are the first ticks at which the hero may cast and swing again.
	CastReadyAt  cardinal.TickNum
	SwingReadyAt cardinal.TickNum
	// Casts and Swings count the hero's casts and swings. A swing's count is its sequence number.
	Casts  uint32
	Swings uint32
}

// Intent is where a hero's player wants it to go: the last Move command, a vector no longer than
// one. A hero whose identity has no session is away: it stands still and no mob walks at it.
type Intent struct {
	X    float64
	Y    float64
	Away bool
}

// Heading is the direction an entity moved in on its last step, a unit vector, or zero when it
// stood. Clients turn their models by it and need it less often than the position.
type Heading struct {
	X float32
	Y float32
}

// Mob is a mob's own mind: the hero it walks at, how far it walks in a tick, and how near the
// hero's centre it gets, which is where the two touch.
type Mob struct {
	Target cardinal.Entity
	Speed  float64
	Reach  float64
}

// --- Singletons ---

// Wave is the run's scoreboard.
type Wave struct {
	// Run numbers the shard's runs from 1.
	Run uint32
	// StartedAt is the tick the run's first tick was.
	StartedAt cardinal.TickNum
	// Seated says the run's first tick has seated the identities that were connected.
	Seated bool
	// Spawned and Slain count the run's mobs, the bosses among them.
	Spawned uint64
	Slain   uint64
	// BossAlive says a boss is in the arena. When none is, the next one comes at BossDueAt.
	BossAlive bool
	BossDueAt cardinal.TickNum
	BossSlain uint32
}

// Director holds the spawner's random numbers: the two words of a cardinal.RNG. They are state, so
// a restored or replayed run draws the numbers the first run drew.
type Director struct {
	Hi uint64
	Lo uint64
}

// Roster is who is connected, in the order they connected, and how many runs the shard has
// finished. It belongs to the shard, not to the run: the heroes of a new run are seated from it.
type Roster struct {
	Present cardinal.List[cardinal.Identity]
	Runs    uint32
}

// --- Commands ---

// Move points the sender's hero: it walks along (X, Y) until told otherwise. A vector longer than
// one is shortened to one; the zero vector stops the hero.
type Move struct {
	X float64
	Y float64
}

// Cast fires hook Slot of the hero's ability at Target, a mob in range and in sight.
type Cast struct {
	Slot   uint32
	Target cardinal.Entity
}

// Swing swings the hero's weapon along (X, Y): an arc, or with Thrust a jab.
type Swing struct {
	X      float64
	Y      float64
	Thrust bool
}

// Trip panics in an arena built with Config.Chaos, which aborts the tick. In any other arena it is
// rejected.
type Trip struct{}

// --- Events ---

// Welcome tells an identity which hero is its own, when the hero is seated.
type Welcome struct {
	Identity cardinal.Identity
	Hero     cardinal.Entity
	Seat     uint32
}

// HeroRevived says a hero that was down is on its feet again.
type HeroRevived struct {
	Hero cardinal.Entity
	HP   int
}

// RunOver says the run has ended, in the tick that resets it.
type RunOver struct {
	Run   uint32
	Slain uint64
}
