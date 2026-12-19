// Package server runs a World Engine v3 simulation as a shard. It builds the simulation from the
// game's factory, restores the latest valid snapshot, serves client sessions, coordinates
// inter-shard links, writes snapshots asynchronously off the tick loop, and advances the world at
// a fixed tick rate.
//
// # Custom server settings
//
// The generated game.Definition function supplies the game factory, wire lock and codecs together.
// Pass a configuration function to customize deployment.
//
//	def := game.Definition(func(opts *server.Options) {
//		opts.Listen = "127.0.0.1:5000"
//	})
//	world.Main(def)
//
// To manage the server lifecycle yourself, use [Run] or [New] and [Server.Serve].
//
// # Modes
//
// Main reads its mode from the command line. Its exit code is [ExitOK], [ExitFailed] when a
// serving shard halted on its own (panic or snapshot write failure), or [ExitUsage] when the shard
// could not start as configured.
//
// With no mode, Main serves the shard. With --json it sends logs to stderr and prints one JSON
// line after the first successful tick containing event ("ready"), address, tick_rate, snapshots
// and, when set, project, shard and management_address.
//
// version prints the protocol epoch and schema hash of this build:
//
//	protocol_epoch=<number>
//	schema_hash=<64 hex digits>
//
// # Environment
//
// [FromEnv] reads these variables. All are optional.
//
//	WORLD_PROJECT               name of the project, for logs and telemetry
//	WORLD_SHARD_ID              name of the shard, for logs and telemetry
//	WORLD_TICK_RATE             ticks per second, up to world.MaxTickRate (default 20)
//	WORLD_GENESIS               simulated time of tick 0, RFC 3339 (default: first start)
//	WORLD_LISTEN                TCP address to serve on (default ":5000")
//	WORLD_SNAPSHOT_DIR          snapshot directory (default "snapshots")
//	WORLD_SNAPSHOT_RATE         ticks between periodic snapshots; 0 disables periodic snapshots
//	                               (default 600)
//	WORLD_SNAPSHOT_KEEP         snapshot files to retain on disk (default 2)
//	WORLD_ALLOW_NEWER_SNAPSHOT  permit restoring a snapshot from a newer schema revision
//	                               (rollback deploy, default false)
//	WORLD_MAX_HALTS             panics from the same snapshot tick before refusing boot with
//	                               snapshot.ErrCrashLoop (default 3)
//	WORLD_OUTBOX_MESSAGES       max queued outbox messages per destination (default 0, unlimited)
//	WORLD_OUTBOX_BYTES          max queued outbox bytes per destination (default 0, unlimited)
//	WORLD_OUTBOX_MESSAGE_BYTES  max bytes per single outbox message (default 0, unlimited)
//	WORLD_MANAGEMENT_LISTEN     management listener address (default "127.0.0.1:5001")
//	WORLD_MANAGEMENT_TOKEN      bearer token required on the management listener
//	WORLD_DEBUG                 "true" serves DebugService on the management listener
//	WORLD_DEBUG_STATE_LIMIT     max bytes rendered by GetState (default 16777216)
//	WORLD_AUTH_MODE             "DEV" or "ARGUS" (default "DEV" on loopback)
//	WORLD_ARGUS_AUTH_URL        Argus Auth URL, for ARGUS
//	WORLD_ARGUS_AUTH_GAME_ID    game ID for Argus tokens, for ARGUS
//	WORLD_MAX_SESSIONS          connected identities allowed at once (default 0, unlimited)
//	WORLD_MAX_PENDING           pending commands per session (default 1024)
//	WORLD_MAX_MESSAGE_BYTES     bytes per inbound message (default 1048576)
//	WORLD_COMMAND_RATE          commands per second per identity (default 120)
//	WORLD_COMMAND_BURST         command burst per identity (default 240)
//	WORLD_LAG_LIMIT             max frame wait before dropping a slow client (default 5s)
//	WORLD_QUEUE_BYTES           max queued frame bytes per client (default 4194304)
//	WORLD_SHUTDOWN_TIMEOUT      bound on clean shutdown (default 15s)
//
// # Boot, recovery and crash-loop protection
//
// [New] validates options, sets up player authentication, acquires an exclusive directory lock on
// SnapshotDir ([ErrSnapshotDirInUse]), builds the world, binds its schema strictly against Lock
// and Codecs, and loads the latest valid snapshot via snapshot.Latest (falling back past corrupt
// files). It restores session.Memory, calls sim.Load(snap), re-applies the bumped stream epoch,
// and checks halt.json via snapshot.CheckHalt. If the shard has panicked MaxHaltsPerSnapshot times
// from the same snapshot tick, boot refuses with snapshot.ErrCrashLoop. Otherwise, commands from
// halt.json are poisoned in session.Memory (answering REPLY_CODE_INTERNAL) and link message IDs
// are passed to Link.Recovered so links dead-letter them.
//
// # Crash-only halt and graceful shutdown
//
// If game code panics during World.TickAt, the shard does NOT write a shutdown snapshot. It logs
// the phase, panic value and stack trace, stops the snapshot writer, writes halt.json with the
// fatal tick's in-flight commands and link message IDs, closes sessions and links, and exits
// non-zero ([ExitFailed]). An async snapshot writer failure also halts the shard fatally.
//
// On graceful shutdown (SIGINT/SIGTERM or context cancellation), the host stops session intake and
// drains final frames with GOODBYE_REASON_STOPPING, encodes and fsyncs the final snapshot
// (including latest session.Memory), notifies links Durable(finalTick), calls Link.Flush, then
// calls Link.Close and World.Close.
package server
