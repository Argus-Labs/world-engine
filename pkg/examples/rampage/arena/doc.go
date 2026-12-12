// Package arena is the small game around Rampage's combat port: the part of a shard that decides
// who fights whom, so that combat can run with nothing fed to it from outside the shard.
//
// The combat port leaves three things to its host: spawning what there is to hit, answering the
// physics queries of a melee swing, and raising the hooks and contacts of the players' attacks.
// Tests of the port do them between ticks or inject them as host signals. Here each is a system,
// reading state and the players' commands, so a journal of the shard's inputs is a journal of the
// whole run and a replay reproduces every digest.
//
// # What happens in an arena
//
// An identity that opens a session is seated: it gets a hero, which it keeps for the run. A hero
// moves where its player's Move command points, casts one of its ability's hooks at a mob with
// Cast, and swings its weapon with Swing. Mobs come in from the rim, each walking at the nearest
// hero that is on its feet, until Config.Mobs of them are alive; a boss stands in the middle and
// comes back a while after it dies. A mob that touches a hero hurts it through combat's contact
// damage. A hero that goes down is put back on its feet after a few seconds, and a run that has
// lasted Config.RunTicks ticks is reset: every entity goes, and the heroes of the identities still
// connected are seated again.
//
// Nothing in it reads a clock or draws randomness that is not state. The spawn points come from an
// RNG kept in a singleton; everything else is arithmetic on tables.
//
// # The modules
//
// Modules returns the whole game in run order: the session signals, the arena's systems that run
// before combat (the lobby, the commands, the spawner, movement, the broad phase), combat itself,
// its projectile stub, and the systems that follow combat (the tally of deaths and the medic).
// Field answers combat's physics queries from the positions in the tables: the broad phase
// rebuilds it every tick before combat asks.
//
// # What clients see
//
// Positions, health and the rest of combat's tables are declared by the port. Of the arena's own:
// Hero is Owner, so a client holds exactly one row of it, its own hero's, and reads its cooldowns
// there; Heading is Public and sent at most every fourth tick, except a hero's, which is marked
// urgent whenever it turns; Intent and Mob never leave the shard; Wave is a public singleton.
//
// # The lock
//
// cardinal.lock, arena.proto and wire.gen.go are written by `world gen` run on this package alone.
// The lock was started by hand with one line, a retired type ID 999, so that `world gen`, which
// never hands out a number at or below one it has retired, numbers the arena's types from 1000:
// a shard that holds this package and combat needs the two to have different type IDs. Package
// game, beside the shard binary, puts the two locks together.
package arena
