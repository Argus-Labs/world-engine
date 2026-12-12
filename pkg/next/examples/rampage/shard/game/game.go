// Package game is what the Rampage example shard is made of, apart from its main function: its
// modules, its wire lock and codecs, and its configuration. The shard binary in the directory
// above is a few lines over it, and the full-stack tests build the same game in process to check
// the binary against.
//
// # The lock
//
// cardinal.lock in this directory pins the whole shard: combat's types, the arena's, and the
// session signals of the framework's transport module. `world gen` does not write it. Run on this
// package it would pin the types of the modules included here, but it writes Go codecs only for
// the packages it is run on and codes the included ones by reflection; and run on all three it
// would take combat's own lock, which its clients and its parity tests are generated from, from
// under it. So each game package keeps the lock and the codecs `world gen` gives it alone, and
// the shard's lock is put together from theirs: the types of both, as their own locks number
// them, and then whatever else the shard declares, numbered as `world gen` numbers a type that
// is added.
//
// A generated codec is tied to the type ID its lock gave the type, so the two packages must not
// hand out the same ID. Each numbers its types in a block of its own: combat from 1, the arena
// from [ArenaFirstID] (its lock starts with a retired ID just below, which `world gen` never
// hands out again and counts on from), and what the shard adds from [ShardFirstID]. A client
// generated from combat's lock alone can therefore read this shard's frames: combat's types have
// the numbers it knows, and it skips the rest.
//
// The shard's protocol epoch goes up when either package's does.
//
// The lock keeps its history as a lock `world gen` writes does: each derivation continues the
// history of the checked-in lock, adds a revision only when what the lock pins changed, and fails
// unless the result descends from the checked-in lock. A client generated from an earlier version
// of the shard's lock is then one of its ancestors', which the shard serves.
//
// The lock is checked in, and a test fails when it is not what the code gives. After `world gen`
// changed a package's lock, rewrite it with:
//
//	go test ./pkg/next/examples/rampage/shard/game -run TestLockIsCurrent -update
package game

import (
	"cmp"
	_ "embed"
	"fmt"
	"slices"
	"strings"

	"github.com/caarlos0/env/v11"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/arena"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

//go:embed cardinal.lock
var wireLock string

// WireLock returns the text of the shard's cardinal.lock.
func WireLock() string {
	return wireLock
}

// WireCodecs returns the generated codecs of every package the shard is built from.
func WireCodecs() []wire.Generated {
	return append(combat.WireCodecs(), arena.WireCodecs()...)
}

// Modules returns the game the shard runs, in run order: the session signals, the arena's systems
// that come before combat, combat with the arena's Field as its physics, combat's projectile stub,
// and the arena's systems that follow combat.
//
// Every call returns modules with a Field of their own: build each shard from its own call.
func Modules(cfg arena.Config) ([]cardinal.ModuleDef, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	field := arena.NewField(cfg)

	return []cardinal.ModuleDef{
		transport.Module(),
		arena.Module(cfg, field),
		combat.Module(combat.Config{Physics: field}),
		combat.ProjectileStub(),
		arena.AfterModule(cfg),
	}, nil
}

// The blocks of type IDs. Combat's lock numbers its types below ArenaFirstID, the arena's lock
// numbers its own from ArenaFirstID, and the types only the shard's lock pins, which are the
// framework's, are numbered from ShardFirstID.
const (
	ArenaFirstID = 1000
	ShardFirstID = 2000
)

// DeriveLock returns the text of the lock of a shard built from mods: the types of combat's
// checked-in lock and of the arena's, numbered as those locks number them, and the types the
// rest of the shard declares. Its history is the checked-in lock's, with one more revision when
// what the lock pins changed.
//
// It fails when a package's types are not what its own lock pins, which a change to the package
// that was not followed by `world gen` does, when a package's lock has left its block of type
// IDs, and when the result does not descend from the checked-in lock.
func DeriveLock(mods []cardinal.ModuleDef) (string, error) {
	return deriveLock(WireLock(), mods)
}

// deriveLock is DeriveLock from the lock text previous instead of the checked-in lock. An empty
// previous, a shard with no lock yet, starts the history.
func deriveLock(previous string, mods []cardinal.ModuleDef) (string, error) {
	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mods...)
	if err != nil {
		return "", fmt.Errorf("game: build the shard: %w", err)
	}

	schema, err := wire.Reflect(shard.Schema())
	if err != nil {
		return "", fmt.Errorf("game: read the shard's schema: %w", err)
	}

	both, err := packageLocks()
	if err != nil {
		return "", err
	}

	_, findings := both.Update(schema)

	// Nothing the packages pin may differ from the code, and what is new is the framework's: a
	// new type of combat or of the arena belongs in that package's lock, with a number of its
	// block, before it is in this one.
	for _, f := range findings {
		if _, pinned := both.Type(f.Type); pinned || f.Change != wire.TypeAdded || ownedByAPackage(f.Type) {
			return "", fmt.Errorf("game: a package's lock is stale (run `world gen` on the package): %s", f)
		}
	}

	whole, err := continueLock(previous, both, schema)
	if err != nil {
		return "", err
	}

	return string(whole.Format()), nil
}

// continueLock returns the shard's lock for schema: the packages' types as both pins them, and
// the shard's own types as the lock text previous numbered them, with a new number from
// [ShardFirstID] on for each type it did not pin and a retired one for each it pinned that is
// gone. Its history is previous's, with one more revision when what it pins differs. An empty
// previous starts the history.
func continueLock(previous string, both *wire.Lock, schema wire.Schema) (*wire.Lock, error) {
	// Only Update extends a lock's history, from the history of the lock it is called on, and it
	// numbers what is new after the largest number that lock ever handed out. So the shard's lock
	// is the update, to the shard's schema, of a lock that holds previous's history and its own
	// types, and the packages' types as they pin them now.
	base := wire.Lock{Epoch: both.Epoch, Types: both.Types, Retired: both.Retired}

	var before *wire.Lock

	if previous != "" {
		parsed, err := wire.ParseLock(previous)
		if err != nil {
			return nil, fmt.Errorf("game: the checked-in lock: %w", err)
		}

		before = parsed
		base = *parsed
		base.Epoch = max(parsed.Epoch, both.Epoch)
		base.Types = slices.Clone(both.Types)
		base.Retired = slices.Clone(both.Retired)

		for _, t := range parsed.Types {
			if _, pinned := both.Type(t.Name); !pinned && !ownedByAPackage(t.Name) {
				base.Types = append(base.Types, t)
			}
		}

		for _, r := range parsed.Retired {
			if !slices.ContainsFunc(base.Retired, func(have wire.Retired) bool { return have.ID == r.ID }) {
				base.Retired = append(base.Retired, r)
			}
		}

		slices.SortFunc(base.Types, func(x, y wire.Type) int { return strings.Compare(x.Name, y.Name) })
		slices.SortFunc(base.Retired, func(x, y wire.Retired) int { return cmp.Compare(x.ID, y.ID) })
	}

	next, _ := base.Update(schema)

	if before != nil {
		if err := next.CheckLineage(before); err != nil {
			return nil, fmt.Errorf("game: the shard's lock would not descend from the checked-in lock: %w", err)
		}
	}

	return next, nil
}

// ownedByAPackage reports whether a wire name is one a game package's own lock should pin.
func ownedByAPackage(name string) bool {
	return strings.HasPrefix(name, "combat.") || strings.HasPrefix(name, arena.ModuleName+".")
}

// packageLocks returns combat's lock and the arena's as one lock, which hands out its next type
// ID at ShardFirstID.
func packageLocks() (*wire.Lock, error) {
	fromCombat, err := wire.ParseLock(combat.WireLock())
	if err != nil {
		return nil, fmt.Errorf("game: parse combat's lock: %w", err)
	}

	fromArena, err := wire.ParseLock(arena.WireLock())
	if err != nil {
		return nil, fmt.Errorf("game: parse the arena's lock: %w", err)
	}

	if err := inBlock(fromCombat, "combat", 1, ArenaFirstID); err != nil {
		return nil, err
	}

	if err := inBlock(fromArena, "the arena", ArenaFirstID, ShardFirstID); err != nil {
		return nil, err
	}

	both := &wire.Lock{
		// Each epoch starts at 1, so the sum goes up by one when either does.
		Epoch:   fromCombat.Epoch + fromArena.Epoch - 1,
		Types:   slices.Concat(fromCombat.Types, fromArena.Types),
		Retired: slices.Concat(fromCombat.Retired, fromArena.Retired),
	}

	// The marker the shard's own block counts on from, as the arena's lock has one.
	both.Retired = append(both.Retired, wire.Retired{ID: ShardFirstID - 1, Name: "game.TypeIDsStartAt2000"})

	slices.SortFunc(both.Types, func(x, y wire.Type) int { return strings.Compare(x.Name, y.Name) })
	slices.SortFunc(both.Retired, func(x, y wire.Retired) int { return cmp.Compare(x.ID, y.ID) })

	// Parsing its text is what checks a lock: no name and no number twice.
	checked, err := wire.ParseLock(string(both.Format()))
	if err != nil {
		return nil, fmt.Errorf("game: combat's lock and the arena's do not go together: %w", err)
	}

	return checked, nil
}

// inBlock checks that every type ID a package's lock has handed out is in [first, end).
func inBlock(lock *wire.Lock, whose string, first, end uint32) error {
	check := func(id uint32, name string) error {
		if id < first || id >= end {
			return fmt.Errorf("game: the lock of %s gives %s the type ID %d, outside its block of %d to %d",
				whose, name, id, first, end-1)
		}

		return nil
	}

	for i := range lock.Types {
		if t := &lock.Types[i]; t.Kind.Registered() {
			if err := check(t.ID, t.Name); err != nil {
				return err
			}
		}
	}

	for _, r := range lock.Retired {
		// The arena's own marker sits just below its block.
		if r.ID == first-1 {
			continue
		}

		if err := check(r.ID, r.Name); err != nil {
			return err
		}
	}

	return nil
}

// Bind builds a shard from mods and returns it with its wire catalog, bound to the checked-in
// lock: what a host does when it boots, for a program that wants the shard without the host.
func Bind(opts cardinal.ShardOptions, mods []cardinal.ModuleDef) (*cardinal.Shard, *wire.Catalog, error) {
	shard, err := cardinal.NewShard(opts, mods...)
	if err != nil {
		return nil, nil, fmt.Errorf("game: build the shard: %w", err)
	}

	catalog, err := wire.BindText(shard.Schema(), WireLock(), WireCodecs()...)
	if err != nil {
		return nil, nil, fmt.Errorf("game: the shard's schema does not match its wire lock: %w", err)
	}

	return shard, catalog, nil
}

// envConfig is what the environment says about the arena. Zero leaves the tier's value.
type envConfig struct {
	// "S" (the default) or "R".
	Tier     string `env:"RAMPAGE_TIER"      envDefault:"S"`
	Seats    int    `env:"RAMPAGE_SEATS"`
	Mobs     int    `env:"RAMPAGE_MOBS"`
	RunTicks int    `env:"RAMPAGE_RUN_TICKS"`
	Seed     uint64 `env:"RAMPAGE_SEED"`
	Chaos    bool   `env:"RAMPAGE_CHAOS"`
}

// ConfigFromEnv returns the arena the environment asks for:
//
//	RAMPAGE_TIER       "S" for 4 seats and 200 mobs, "R" for 16 and 1,984 (default "S")
//	RAMPAGE_SEATS      heroes a run admits, instead of the tier's
//	RAMPAGE_MOBS       mobs kept alive, instead of the tier's
//	RAMPAGE_RUN_TICKS  ticks after which a run is reset (default: a run never ends)
//	RAMPAGE_SEED       seed of the spawner's random numbers, instead of the tier's
//	RAMPAGE_CHAOS      "true" lets the Trip command abort a tick (default false)
//
// A journal belongs to the arena it was recorded in: replay it under the same variables.
func ConfigFromEnv() (arena.Config, error) {
	var from envConfig
	if err := env.Parse(&from); err != nil {
		return arena.Config{}, fmt.Errorf("game: read the RAMPAGE_ variables: %w", err)
	}

	var cfg arena.Config

	switch strings.ToUpper(from.Tier) {
	case "S":
		cfg = arena.TierS()
	case "R":
		cfg = arena.TierR()
	default:
		return arena.Config{}, fmt.Errorf("game: RAMPAGE_TIER is %q: want S or R", from.Tier)
	}

	if from.Seats != 0 {
		cfg.Seats = from.Seats
	}

	if from.Mobs != 0 {
		cfg.Mobs = from.Mobs
	}

	if from.Seed != 0 {
		cfg.Seed = from.Seed
	}

	cfg.RunTicks, cfg.Chaos = from.RunTicks, from.Chaos

	if err := cfg.Validate(); err != nil {
		return arena.Config{}, err
	}

	return cfg, nil
}

// Configure returns the function a main registers with host.Configure for an arena: it records
// the arena's configuration with the journal, so that a log recorded in one arena is not taken
// for a log of another.
func Configure(cfg arena.Config) func(*host.Options) {
	return func(opts *host.Options) {
		opts.ModuleConfig = cfg.Encode()
	}
}
