package rampagesim

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

// The public tables, as M0 experiment 2 modelled them: each holds exactly what one of Rampage's
// hand-built sync events carries today. Field names and Go types are Rampage's, so that a
// component recorded in a trace decodes into its table row by field name.

// Vec2 is a point or a direction on the ground plane.
type Vec2 struct {
	X float64
	Y float64
}

// Transform2D is where an entity is. Movement table.
type Transform2D struct {
	Position Vec2
	Rotation float64
}

// Velocity2D is how an entity moves. Movement table.
type Velocity2D struct {
	Linear  Vec2
	Angular float64
}

// Altitude is an entity's height above the ground. Movement table.
type Altitude struct {
	Height float64
}

// EnemyFacing is the direction an enemy steers in: two of enemy_stuck_state's 22 fields. Movement
// table.
type EnemyFacing struct {
	AppliedDirX float64
	AppliedDirZ float64
}

// PlayerInputAck is the last input of a player the shard has run: one of playerinput's 4 fields.
type PlayerInputAck struct {
	LastProcessedInputSeq uint32
}

// PlayerTag names a player.
type PlayerTag struct {
	Nickname    string
	PlayerID    string
	CharacterID string
	VisualPetID string
}

// EnemyTag names an enemy's kind.
type EnemyTag struct {
	Type            string
	Role            string
	IsElite         bool
	IsBoss          bool
	DebugXPOverride int
}

// Health is an entity's hit points.
type Health struct {
	HP        int
	MaxHP     int
	BaseMaxHP int
}

// Projectile is what a client needs of a flying projectile: two of projectile_state's 19 fields.
type Projectile struct {
	OwnerEntityID cardinal.Entity
	CurrentScale  float32
}

// ProjectileKind is what a projectile is: two of projectile_config's 44 fields.
type ProjectileKind struct {
	ProjectileID string
	AbilityID    string
}

// CoopPacing is the co-op round state: four of coop_pacing_state's 9 fields. Rampage keeps it on
// one entity, and so does this fixture: SyncEvery is a component option.
type CoopPacing struct {
	Round                int
	Phase                string
	ElapsedFightingTicks uint64
	FeaturedEnemyID      cardinal.Entity
}

// Tables the experiment did not model. The benchmarks use them so that a tick has state for one
// identity and state for nobody, as a game's tick does.

// Cooldowns is an Owner table: a player's own ability cooldowns, in ticks.
type Cooldowns struct {
	Remaining [4]uint32
}

// Brain is a Private table: what a mob is doing, which no client is told.
type Brain struct {
	Target cardinal.Entity
	Timer  uint32
}

// Hit is an event about the entity it damaged.
type Hit struct {
	Target cardinal.Entity
	Source cardinal.Entity
	Amount int
	Crit   bool
}

// Notice is an event to one viewer.
type Notice struct {
	Dst  uint32
	Code uint32
}

// Move is the fixture's one command. The shard accepts it and does nothing: the systems that
// would act on it are not what the fixture is for.
type Move struct {
	X   float64
	Y   float64
	Seq uint32
}

// viewerNames holds the names Viewer returns, four bytes each.
const viewerNames = "p:00p:01p:02p:03p:04p:05p:06p:07p:08p:09p:10p:11p:12p:13p:14p:15"

// Viewers is how many identities Viewer knows.
const Viewers = len(viewerNames) / 4

// Viewer returns the identity of viewer i. It does not allocate: a To function runs for every
// event sent.
func Viewer(i uint32) cardinal.Identity {
	i %= uint32(Viewers)

	return cardinal.Identity(viewerNames[i*4 : i*4+4])
}
