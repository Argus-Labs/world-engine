// Package world runs game simulations: a fixed-rate tick loop over engine-managed stores whose
// state replicates to clients and survives restarts through snapshots.
//
// A game is a plain Go value implementing [Game]. A [Factory] registers its stores and messages
// with a [Registry], each under an explicit wire name, and returns it:
//
//	func NewGame(reg *world.Registry) *Match {
//		return &Match{
//			Players: world.NewTable[Player](reg, "match.Player", world.Public),
//			Phase:   world.NewVar[Phase](reg, "match.Phase"),
//			Moves:   world.NewCommand[Move](reg, "match.Move"),
//			Hits:    world.NewEvent[Hit](reg, "match.Hit"),
//		}
//	}
//
// [New] builds a [World] from the factory, and [World.Tick] advances it: it delivers the tick's
// inputs, calls Init when it is pending and then Update, and commits. Update calls the game's
// features in whatever order it likes, as plain Go, and [Context.Phase] names the steps for the
// host's timing and for panic reports.
//
// # State
//
// State lives in stores: [Table] (rows keyed by [Entity]), [Var] (one value), [Timers] (messages
// due at a later tick), durable [Outbox] messages, and custom [Snapshotter] sections. Store types
// are wire-encodable: bools, numbers, strings, fixed arrays, structs of exported fields, slices,
// and maps keyed by integers or strings, all the way down. Anything else a game keeps (a physics
// world, a script VM, caches) is ephemeral: it lives in plain Go fields, and the hooks registered
// with [Registry.OnRestore], [Registry.OnReset] and [Registry.OnDestroy] keep it in step with the
// stores.
//
// Public and Owner tables and Public vars replicate: each tick's [ChangeSet] lists what changed.
// Private ones are never diffed.
//
// # Runs
//
// [Context.Reset] ends the run when the tick commits: every entity is destroyed (generations keep
// counting, so old IDs never name new entities), every table is emptied, and every var, timer
// store and snapshotter that is not [PerWorld] is cleared. Outboxes survive. The next tick runs
// Init before Update.
//
// # Commands and inputs
//
// Players send [Command] values; hosts, platform links and other shards send [Input] values. A
// command is accepted once a typed reader visits it with All and nobody rejected it; its first
// verdict ([Cmd.Reject], [Cmd.Fail]) is final, and one nobody visited is replied to with
// [CodeUnhandled]. [Context.ForEachPlayerCommand] runs a check over every player command without
// visiting it.
//
// # Durability
//
// The world keeps no journal: a host snapshots the state through [World.View] and restores it with
// [World.Load]. A tick that posts a durable message, admits a durable input or calls
// [Context.RequestSnapshot] sets [TickResult.SnapshotNeeded]. A panic in game code halts the
// world, which the host restarts from its last snapshot.
package world
