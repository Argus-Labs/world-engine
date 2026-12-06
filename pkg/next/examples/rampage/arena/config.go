package arena

import (
	"fmt"
)

// MaxSeats bounds Config.Seats.
const MaxSeats = 64

// Wall is an axis-aligned block that hides what is behind it: a cast or a swing whose line to its
// target crosses one is blocked. Mobs and heroes walk through walls; only lines of sight stop.
type Wall struct {
	MinX, MinY, MaxX, MaxY float64
}

// Config sizes an arena. It is fixed for the life of a journal: a replay must be given the Config
// the run was recorded with, which is why a host puts Encode in its module configuration.
type Config struct {
	// Seats is how many heroes a run admits. An identity that connects when every seat is taken
	// watches, and its commands are rejected.
	Seats int
	// Mobs is how many mobs the arena keeps alive, the boss not counted.
	Mobs int
	// SpawnsPerTick bounds how many mobs one tick spawns.
	SpawnsPerTick int
	// HalfExtent is half the side of the arena, a square about the origin. Mobs spawn on the
	// circle of that radius.
	HalfExtent float64
	// RunTicks is how many ticks a run lasts before it is reset. Zero is a run that never ends.
	RunTicks int
	// Seed seeds the spawner's random numbers.
	Seed uint64
	// DebugCommands switches on combat's two debug commands, AttackPlayerCommand and
	// InflictStatusEffectCommand.
	DebugCommands bool
	// Chaos makes the Trip command panic, which aborts its tick. It is for tests of what a host
	// does with a tick that aborts; without it Trip is rejected.
	Chaos bool
	// Walls are the arena's walls.
	Walls []Wall
}

// TierS is the scale the tick budget is measured at: 4 heroes and about 200 mobs alive.
func TierS() Config {
	return Config{
		Seats: 4, Mobs: 200, SpawnsPerTick: 4, HalfExtent: 30, Seed: 0x52414d50,
		DebugCommands: true,
		Walls:         []Wall{{MinX: -1, MinY: 7, MaxX: 1, MaxY: 9}},
	}
}

// TierR is Rampage's own scale: 16 heroes and 2,000 entities.
func TierR() Config {
	return Config{
		Seats: 16, Mobs: 1984, SpawnsPerTick: 16, HalfExtent: 90, Seed: 0x52414d50,
		DebugCommands: true,
		Walls:         []Wall{{MinX: -1, MinY: 7, MaxX: 1, MaxY: 9}, {MinX: 20, MinY: -22, MaxX: 24, MaxY: -18}},
	}
}

// Validate reports a Config an arena cannot be built from.
func (c Config) Validate() error {
	switch {
	case c.Seats < 1 || c.Seats > MaxSeats:
		return fmt.Errorf("arena: %d seats: want 1 to %d", c.Seats, MaxSeats)
	case c.Mobs < 0:
		return fmt.Errorf("arena: %d mobs", c.Mobs)
	case c.SpawnsPerTick < 1:
		return fmt.Errorf("arena: %d spawns per tick: want at least 1", c.SpawnsPerTick)
	case !(c.HalfExtent >= minHalfExtent && c.HalfExtent <= maxHalfExtent):
		return fmt.Errorf(
			"arena: half extent %g: want %g to %g", c.HalfExtent, float64(minHalfExtent), float64(maxHalfExtent))
	case c.RunTicks < 0:
		return fmt.Errorf("arena: a run of %d ticks", c.RunTicks)
	}

	for i, w := range c.Walls {
		if !(w.MinX < w.MaxX && w.MinY < w.MaxY) {
			return fmt.Errorf("arena: wall %d is empty or not a number: %+v", i, w)
		}
	}

	return nil
}

// Encode returns the Config as text, the same for the same Config: what a host hands the journal
// as its modules' configuration, so that a log is not replayed under another arena unnoticed.
func (c Config) Encode() []byte {
	out := fmt.Appendf(nil, "arena seats=%d mobs=%d spawns=%d half=%x run=%d seed=%d debug=%t chaos=%t",
		c.Seats, c.Mobs, c.SpawnsPerTick, c.HalfExtent, c.RunTicks, c.Seed, c.DebugCommands, c.Chaos)

	for _, w := range c.Walls {
		out = fmt.Appendf(out, " wall=%x,%x,%x,%x", w.MinX, w.MinY, w.MaxX, w.MaxY)
	}

	return out
}
