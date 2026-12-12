// Package host makes a shard a running server: it builds the shard from a game's modules, opens
// its journal, serves its sessions, and ticks it at a fixed rate until it is told to stop.
//
// # A game's main
//
// A game's binary registers the wire lock and codecs its generated code returns, and hands its
// modules to [Main]:
//
//	func main() {
//		host.Wire(game.WireLock(), game.WireCodecs()...)
//		host.Main(game.Module())
//	}
//
// What is decided in code and not in the environment, the stages, the links, an interest
// provider, is set by a function registered with [Configure] before Main:
//
//	host.Configure(func(o *host.Options) { o.Stages = game.Stages })
//
// A program that embeds a shard instead builds [Options] itself and calls [Run], or [New] and
// [Host.Serve].
//
// # Modes
//
// Main reads its mode from the command line, with the flag package's rules (-flag and --flag are
// the same). Its exit code is [ExitOK], [ExitFailed] when the mode ran and its answer is no, or
// [ExitUsage] when it could not run. What is listed here goes to standard output, is stable, and
// is the whole of it: errors and usage go to standard error, and logs go where telemetry sends
// them.
//
// With no mode, Main serves the shard: Run(FromEnv(), mods...). It prints nothing, and exits with
// ExitOK after a clean stop on SIGINT or SIGTERM, with ExitUsage when the shard could not start,
// and with ExitFailed when it started and stopped by itself, which a shard that halted does.
//
// replay --journal <dir> [--from N] [--to N] [--digests] replays the ticks from N to N of the
// journal in dir on a shard built from this binary, and checks each against the digest the
// journal records. The range defaults to everything the journal can replay: from the tick after
// its oldest snapshot to its last. The genesis is read from the journal's host.json, and the tick
// rate and the stages from the environment, as when serving. The directory must not be in use by
// a serving shard. It prints, with --digests, one line per tick replayed:
//
//	tick=<number> digest=<16 hex digits>
//
// then, when a tick's outcome is not the logged one, one line for it, the first such tick:
//
//	divergence tick=<number> want=<16 hex digits> got=<16 hex digits> reason="<text>"
//
// and last a summary, one of:
//
//	replay ok journal=<dir> from=<number> to=<number> ticks=<count> digest=<16 hex digits>
//	replay ok journal=<dir> ticks=0
//	replay diverged journal=<dir> from=<number> to=<number> ticks=<count> first_divergence=<number>
//
// where ticks counts the ticks that reproduced, digest is the last one's, and the second form is
// a journal with nothing to replay. It exits with ExitFailed on a divergence.
//
// Every tick is checked against the digest the journal records. A record written by a build with
// another wire lock or module configuration cannot be checked, and the mode refuses it with an
// error instead of counting it as reproduced: replay such a journal with the build that wrote it.
//
// A shard that was stopped while it ran a tick leaves that tick's record as the last of its log,
// with nothing that says how the tick ended. When such a tick aborts in the replay, that is not a
// divergence: the summary is "replay ok" for the ticks before it, and the line before the summary
// names the tick:
//
//	open tail tick=<number> reason="<text>"
//
// The shard's next start runs that tick again and logs how it ends.
//
// schedule [--json] prints the order the shard runs its systems in. Without --json it prints one
// line per system, the Init systems first:
//
//	<init|tick> <index> stage=<stage or -> wave=<number> <name> [<access>=<names,...>]... [entities] [reset]
//
// With --json it prints one indented JSON object, with the keys in this order: tick_rate, stages,
// init and systems, the last two lists of objects with the keys name, module, stage, wave, reads,
// writes, sends, receives, commands, emits, pushes, drains, posts, resources (lists of wire
// names), entities and reset (booleans).
//
// version prints the protocol epoch and the schema hash of the build, which decide whether a
// client can talk to it:
//
//	protocol_epoch=<number>
//	schema_hash=<64 hex digits>
//
// # Environment
//
// [FromEnv] reads these variables. All are optional.
//
//	WORLD_PROJECT             name of the project, for logs and telemetry
//	WORLD_SHARD_ID            name of the shard, for logs and telemetry
//	WORLD_TICK_RATE           ticks per second, a whole number (default 20)
//	WORLD_GENESIS             simulated time of tick 0, RFC 3339 (default: the first start)
//	WORLD_LISTEN              TCP address to serve on (default ":5000")
//	WORLD_JOURNAL_DIR         journal directory (default "journal")
//	WORLD_SNAPSHOT_RATE       ticks between snapshots (default 600)
//	WORLD_SNAPSHOT_KEEP       snapshots to keep; negative keeps all (default 3)
//	WORLD_JOURNAL_SYNC        "batch" syncs every batch of ticks, "none" leaves it to the
//	                             operating system (default "batch")
//	WORLD_DEBUG               "true" mounts the debug service, unauthenticated (default false)
//	WORLD_AUTH_MODE           "DEV" trusts the X-Player-Id header, "ARGUS" verifies Argus ID
//	                             player tokens (default "DEV")
//	WORLD_ARGUS_AUTH_URL      Argus Auth URL, for ARGUS
//	WORLD_ARGUS_AUTH_GAME_ID  game the tokens are issued for, for ARGUS
//	WORLD_COMMAND_RATE        commands per second an identity may send (default 120)
//	WORLD_COMMAND_BURST       commands an identity may send at once (default 240)
//	WORLD_LAG_LIMIT           how long a frame may wait for a client, a duration (default 5s)
//	WORLD_QUEUE_BYTES         bytes of frames that may wait for a client (default 4194304)
//	WORLD_HELD_BYTES          bytes of replies to durable commands that may wait for the
//	                             journal (default 67108864)
//	WORLD_SHUTDOWN_TIMEOUT    bound on each part of a clean shutdown, a duration (default 15s)
//
// A variable of the same name under CARDINAL_, the name it had before the framework was called
// World, is not read. When one is set and its WORLD_ name is not, the host refuses to start and
// names both: a deployment that still sets only CARDINAL_AUTH_MODE=ARGUS would otherwise run with
// DEV auth.
//
// Telemetry is configured by the variables package telemetry reads (OTEL_EXPORTER_OTLP_ENDPOINT,
// LOG_LEVEL and the rest).
//
// # Booting
//
// [New] opens the journal directory, which locks it: one process serves a journal at a time, and
// a second is refused with [ErrJournalInUse]. It builds the shard and checks its schema against
// the wire lock, so a binary whose lock is stale does not serve. It then recovers the shard from
// the journal and logs what the recovery found: how many ticks were replayed and how many of them
// unverified, whether the last tick was run again, how many torn bytes were dropped, whether the
// snapshot was migrated. A last tick that had aborted twice is logged as an error and counted,
// its inputs are dropped, and the shard goes on from the tick before it.
//
// The recovery also brings back what the session service remembers of its clients' commands
// ([transport.Memory]): for every identity, the sequence space its numbers are counted in and its
// last numbers with the replies they were given. The memory is stored with every snapshot, in
// the snapshot's host section, as of the snapshot's tick, and each tick the recovery runs again
// adds its replies, the log's last record among them, which is run as a live tick. So a command
// that ran in a tick the journal kept is known to the process that comes next, whichever process
// ran it: sent again, it is answered with the reply it had, and does not run. A snapshot from
// before the memory was stored, or one whose section does not decode, which is logged, starts the
// memory empty: every client is then told that its sequence space is gone.
//
// Beside the journal the host keeps a file, host.json, with what the journal does not record:
//
//   - the genesis, the simulated time of tick 0, which is WORLD_GENESIS or the time of the
//     journal's first start, and is the journal's for life;
//   - the history, a random number drawn when the journal is started from nothing, which names
//     this journal to the shard's peers ([Link]): a journal wiped and started again is another
//     history, whose messages must not be taken for repeats of the first one's. A journal that
//     has a log and has lost its host.json is not started;
//   - the stream epoch of the newest start. Every start takes a higher one: a client that sees
//     a new stream epoch knows that the shard is another process, drops its state and takes a
//     baseline, and learns from the reconnect token whether its sequence space came through;
//   - the lowest sequence space number that is not reserved yet. The session service numbers a
//     sequence space when a client instance starts, and the host reserves the numbers in blocks
//     of 4096, writing the end of the block here, durably, before a number of it is handed out.
//     The number of a space that was lost with its process, which no log mentions, is therefore
//     never given to another, and the token a client still holds for it never comes to name
//     someone else's space.
//
// # The tick loop
//
// One goroutine owns the shard. At every tick boundary, on a fixed schedule, it:
//
//  1. takes what the session service received, in arrival order: sessions that opened get their
//     baselines, commands are decoded and deduplicated and rate-limited, and the ones that pass
//     become inputs, with the session signals of [transport.Module] among them;
//  2. asks every [Link], in order, for its inputs, which follow the sessions';
//  3. runs the tick through the journal's driver, which logs it first. A tick that aborts is run
//     again without its commands; one that aborts twice halts the shard, and Serve returns an
//     error that matches world.ErrShardHalted;
//  4. hands the session service the replies to its own inputs, which takes out and holds the
//     replies to durable commands (world.Durable), builds the tick's frames from the rest and
//     gives them to the session service, which queues them for the sessions at once, and hands
//     each link its replies;
//  5. lets go of what the journal has made durable: the session service queues the held replies
//     to durable commands of every tick up to the journal's watermark for their sessions, and the
//     links are told the watermark.
//
// The fifth step is not only a tick boundary's. The journal's writer wakes the loop when a batch
// of the log is written and synced, and the loop runs the step then, between two ticks: a durable
// reply waits for the disk, which is milliseconds, and not for the next tick, which at twenty
// ticks a second is fifty. It also runs right after a tick, before the tick's own bookkeeping, and
// first thing at a boundary, before the tick's clock starts.
//
// So a session is sent a tick's state, its events and the replies to commands that are not
// durable as soon as the tick has run, and the reply to a durable command only once the journal
// has the tick. A process that is killed may have sent its clients ticks the next process does
// not have: it comes back at the last tick its journal has, which can be lower than what a client
// saw, and the client's state is replaced by the baseline of its next stream. A reply a client
// holds to a durable command is of a command the journal says ran; a reply to another command
// can be of a lost tick, a lost acknowledgement (see package transport, "Only durable replies
// wait for the journal"). No command runs twice either way. With WORLD_JOURNAL_SYNC=none the
// watermark is what is written, not what is synced: enough against a kill of the process, not
// against a loss of power.
//
// Nothing in the loop waits for a client or for the disk: frames are queued for writers of their
// own, and the journal writes behind the loop's back. A journal that falls behind makes the held
// replies grow, up to WORLD_HELD_BYTES; then the sessions they are for are ended, as stalled,
// and come back to send their durable commands again and be answered from memory. The sessions
// with no durable reply waiting are not touched. A loop that falls behind runs its ticks back to
// back until it has caught up, up to [Options.MaxCatchUp] ticks; beyond that the schedule slips,
// and the slip is counted.
//
// When Serve's context ends, the loop stops between two ticks. Everything that ran is synced, the
// links are told so and closed, every session is written the frames still queued for it and then
// the end of its stream, and the journal takes a last snapshot, so that the next start has
// nothing to replay. [Options.ShutdownTimeout] bounds the first two steps, and then the last two.
// The snapshot keeps a third of that second bound for itself: a session still writing when the
// rest has run out is cut off, and a client that does not read cannot keep the journal from its
// snapshot.
//
// # Telemetry
//
// The host records these metrics, through the process's meter provider:
//
//	world.tick.duration        s        each tick, from admission to its frames being queued
//	world.tick.phase.duration  s        its parts, by world.tick.phase (below)
//	world.system.duration      s        each run of a system, by world.system.name
//	world.commit.duration      s        each tick's commit
//	world.tick.overruns        {tick}   ticks that took longer than the tick interval
//	world.tick.behind          {tick}   ticks the loop is behind its schedule now
//	world.tick.slipped         {tick}   ticks the schedule gave up making up for
//	world.tick.aborts          {tick}   ticks that aborted
//	world.shard.halts          {halt}   ticks that aborted twice, by world.halt.phase
//	world.tick.commands        {command} commands handed to ticks
//	world.inputs.admitted      {input}  inputs handed to ticks, by world.input.source
//	world.inputs.rejected      {input}  commands not handed to a tick, by world.input.reason
//	world.sessions             {session} open sessions
//	world.sessions.dropped     {session} sessions the shard ended, by world.session.reason
//	world.session.frame.size   By       each frame built for a session
//	world.tick.frame.size      By       all the frames of a tick together
//	world.replies.held.duration s       each batch of replies to durable commands, from the
//	                                       tick that answered them to being let go: the wait for
//	                                       the journal
//	world.replies.held         {reply}  replies to durable commands held for the journal
//	world.replies.released     {reply}  held replies queued for their sessions; the others
//	                                       wait, or were dropped with a session that ended
//	world.journal.lag.ticks    {tick}   ticks that ran and are not durable yet
//	world.journal.lag.bytes    By       log waiting for the journal's writer
//	world.snapshot.duration    s        each snapshot's write to storage
//	world.snapshot.size        By       each snapshot written
//
// The phases of a tick are what the tick loop's own goroutine spends on it, and add up to its
// duration: admit (taking what the sessions received and asking the links), tick (the shard's
// systems and commit; both runs of a tick that aborted), journal (the rest of the driver's call:
// encoding the tick's record and handing it to the writer, and on a snapshot tick encoding the
// snapshot), build (the frames), and write (copying each session's frame to its queue and
// handing out the replies). The writes to the sockets and to the disk are not in them: the
// sessions' and the journal's own goroutines do those. Taking out and holding the replies to
// durable commands is in build, which begins with it.
//
// A sixth value of world.tick.phase is no part of a tick, and not in its duration: release,
// the loop's work each time the journal's watermark has moved, which is queueing the held replies
// to durable commands for their sessions and telling the links. One release can be for several
// ticks, when one sync covered them, so there are at most as many as ticks.
//
// The reasons a session is dropped for are superseded, lagged, flooded and stalled: the last is a
// session whose replies to durable commands waited for the journal until WORLD_HELD_BYTES was
// reached.
//
// Each tick is a span, world.tick, with a child span per system named after the system, one
// for the commit, world.commit, and one for the frames, world.events.dispatch.
//
// # Debugging
//
// With [Options.Debug] the host also serves the v2 debug service, with no authentication: Pause
// stops the loop at a tick boundary and keeps the sessions, Step runs ticks on a paused shard,
// Resume starts the loop again, GetState reads the shard's state between two ticks, Introspect
// describes its schema and schedule, and Reset ends the run when the game includes [DebugModule].
package host
