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
// replay --journal <dir> [--from N] [--to N] [--digests | --json] [--allow-unverified] replays
// the ticks from N to N of the journal in dir on a shard built from this binary, and checks each
// against the outcome the journal records: the digest of the state the tick left. The range
// defaults to everything the journal can replay: from the tick after its oldest snapshot to its
// last. The genesis is read from the journal's host.json, and the tick rate and the stages from
// the environment, as when serving. The directory must not be in use by a serving shard.
//
// Every tick replayed is counted once, by how it was checked: verified, when this build wrote it
// and reached the digest the journal records; reconstructed, when the journal ends before the
// tick's outcome, because the shard that wrote it stopped in that tick (a crash or a kill) or is
// running it; or unverified, when another build wrote it (see Builds and upgrades) and its
// digests are not this build's to compare. Only a replay that verified every tick checked the
// journal.
//
// It prints, with --digests, one line per tick replayed:
//
//	tick=<number> digest=<16 hex digits>
//
// then, when the range ends at a tick whose outcome the journal does not hold, one line for it:
//
//	open tail tick=<number> reason="<text>"
//
// then, when a tick's outcome is not the logged one, one line for it, the first such tick:
//
//	divergence tick=<number> want=<16 hex digits> got=<16 hex digits> reason="<text>"
//
// and last a summary, one of:
//
//	replay ok journal=<dir> from=<number> to=<number> <counts> digest=<16 hex digits>
//	replay unverified journal=<dir> from=<number> to=<number> <counts> digest=<16 hex digits>
//	replay ok journal=<dir> ticks=0
//	replay unverified journal=<dir> ticks=0
//	replay diverged journal=<dir> from=<number> to=<number> <counts> first_divergence=<number>
//
// where <counts> is
//
//	ticks=<count> verified=<count> reconstructed=<count> unverified=<count>
//
// ticks counts the ticks that reproduced, the three counts after it add up to it, digest is the
// last one's, the third form is a journal with nothing to replay, and the fourth a range whose
// only tick is an open tail that aborted (see below). "replay ok" means that every tick was
// verified; "replay unverified" that none diverged and some were reconstructed or unverified, or
// that the range ended at an open tail that aborted.
//
// A shard stopped while it ran a tick leaves that tick's record as the last of its journal, with
// nothing that says how the tick ended: the open tail. When the tick commits in the replay it is
// counted as reconstructed. When it aborts, that is not a divergence, since the journal says
// nothing the replay contradicts: the open tail line's reason names the abort, the range ends at
// the tick before it, the last that reproduced, the tick is counted in none of the counts, and
// the summary is "replay unverified", in the fourth form when no tick before it is in the range.
// The shard's next start runs that tick again and logs how it ends.
//
// With --json it prints none of those lines, and one JSON object instead, with the keys in this
// order: result ("ok", "unverified" or "diverged"), journal, from, to, ticks, verified,
// reconstructed, unverified, digest (left out when no tick reproduced), open_tail (an object with
// tick and reason, left out when there is none) and divergence (an object with tick, want, got and
// reason, left out when there is none).
//
// It exits with ExitOK when every tick was verified, with ExitFailed on a divergence, and with
// ExitUnverified when none diverged and some were reconstructed or unverified, or the range ended
// at an open tail that aborted; --allow-unverified makes that last case ExitOK.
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
// client can talk to it, and its simulation version, which decides what history it may recover,
// or the one WORLD_SIM_VERSION pins (see Builds and upgrades):
//
//	protocol_epoch=<number>
//	schema_hash=<64 hex digits>
//	sim_version=<64 hex digits>
//
// # Environment
//
// [FromEnv] reads these variables. All are optional.
//
//	WORLD_PROJECT             name of the project, for logs and telemetry
//	WORLD_SHARD_ID            name of the shard, for logs and telemetry
//	WORLD_TICK_RATE           ticks per second, a whole number up to 1000000000, a tick a
//	                             nanosecond (world.MaxTickRate) (default 20)
//	WORLD_GENESIS             simulated time of tick 0, RFC 3339 (default: the first start)
//	WORLD_LISTEN              TCP address to serve on (default ":5000")
//	WORLD_JOURNAL_DIR         journal directory (default "journal")
//	WORLD_SNAPSHOT_RATE       ticks between snapshots (default 600)
//	WORLD_SNAPSHOT_KEEP       snapshots to keep; negative keeps all (default 3)
//	WORLD_JOURNAL_SYNC        "batch" syncs every batch of ticks, "none" leaves it to the
//	                             operating system (default "batch"); a shard with links, or one
//	                             that declares a durable command, does not start with "none"
//	                             unless WORLD_UNSYNCED_EFFECTS is "true"
//	WORLD_UNSYNCED_EFFECTS    "true" lets a shard's external effects, what its links publish
//	                             and acknowledge and its replies to durable commands, run with
//	                             "none", and a crash of the machine take back ticks they acted
//	                             on (default false)
//	WORLD_OUTBOX_MESSAGES     messages the outboxes may hold for one destination (default 0,
//	                             no limit)
//	WORLD_OUTBOX_BYTES        bytes of messages the outboxes may hold for one destination, as
//	                             Options.Outbox.Size measures them (default 0, no limit)
//	WORLD_OUTBOX_MESSAGE_BYTES
//	                             bytes of the largest message the shard may post, as
//	                             Options.Outbox.Size measures it (default 0, no limit)
//	WORLD_MANAGEMENT_LISTEN   TCP address of the management listener, which serves the
//	                             operators' services (default "127.0.0.1:5001"); one that is not
//	                             a loopback address needs WORLD_MANAGEMENT_TOKEN
//	WORLD_MANAGEMENT_TOKEN    bearer token every request to the management listener must
//	                             carry (default none)
//	WORLD_DEBUG               "true" serves the debug service on the management listener
//	                             (default false)
//	WORLD_DEBUG_STATE_LIMIT   bytes one GetState may render (default 16777216)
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
//	WORLD_SIM_VERSION         the simulation version, 64 hexadecimal digits: a last resort to
//	                             recover history another build logged (see Builds and upgrades)
//	                             (default: derived from the executable and the config hash)
//
// A variable of the same name under CARDINAL_, the name it had before the framework was called
// World, is not read. When one is set and its WORLD_ name is not, or is set to another value, the
// host refuses to start and names both: a deployment that still sets only CARDINAL_AUTH_MODE=ARGUS
// would otherwise run with DEV auth.
//
// WORLD_AUTH_MODE is never guessed. Set and empty, it is refused. Absent, it means DEV only on a
// loopback address: a host that serves on any other address in DEV mode says so with
// WORLD_AUTH_MODE=DEV, as world start does.
//
// Telemetry is configured by the variables package telemetry reads (OTEL_EXPORTER_OTLP_ENDPOINT,
// LOG_LEVEL and the rest).
//
// # Booting
//
// [New] first checks the options, before anything is opened or bound. A tick rate whose tick
// would be shorter than a nanosecond is refused. So is a shard with links on a journal that does
// not sync, unless [Options.UnsyncedEffects] accepts it: a link publishes a tick's messages, and
// acknowledges the deliveries it admitted, once the journal says the tick is durable, which
// without a sync a crash of the machine can take back. It opens the journal directory, which
// locks it: one process serves a journal at a time, and a second is refused with
// [ErrJournalInUse]. It builds the shard, and refuses one that declares a durable command
// (world.Durable) on a journal that does not sync, unless [Options.UnsyncedEffects] accepts it,
// for the same reason: the reply to a durable command is sent once its tick is durable. This check
// needs the shard, and runs before anything is written to the directory. It checks the shard's
// schema against the wire lock, so a binary whose lock is stale does not serve. It then recovers
// the shard from the journal and logs what the recovery found: how many ticks were replayed and
// how many of them were verified, reconstructed and unverified (as in the replay mode), whether
// the last tick was run again, how many torn bytes were dropped, whether the snapshot was
// migrated. A last tick that had aborted twice is logged as an error and counted, its inputs are
// dropped, and the shard goes on from the tick before it.
//
// The recovery also brings back what the session service remembers of its clients' commands
// ([transport.Memory]): for every identity, the sequence space its numbers are counted in and its
// last numbers with the replies they were given. The memory is stored with every snapshot, in
// the snapshot's host section, as of the snapshot's tick, and each tick the recovery runs again
// adds its replies, the log's last record among them, which is run as a live tick when the log
// has no commit record for it. So a command that ran in a tick the journal kept is known to the
// process that comes next, whichever process ran it: sent again, it is answered with the reply it
// had, and does not run. A snapshot from before the memory was stored, or one whose section does
// not decode, which is logged, starts the memory empty: every client is then told that its
// sequence space is gone.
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
// # Builds and upgrades
//
// The journal records which build wrote each tick: its simulation version, by default the SHA-256
// of the running executable and of the journal's config hash ([Options.SimVersion] sets one
// instead). The schema and the configuration cannot tell two builds apart whose systems compute
// different things; the executable can. The version is in the recovery's log line (sim_version,
// and snapshot_sim_version for the snapshot it started from) and in the version mode's output.
//
// The config hash covers [Options.ModuleConfig] and the outbox limits, [Options.Outbox]: a limit
// decides whether a post is accepted, which is what a tick computes. A change of limits, by
// WORLD_OUTBOX_MESSAGES, WORLD_OUTBOX_BYTES or WORLD_OUTBOX_MESSAGE_BYTES or in code, is
// therefore a change of simulation version, with the same binary: it is an upgrade like a new
// build, and the steps below apply to it. A shard with no limits has the config hash it had
// before limits existed.
//
// A start replays only the history its own version wrote. History is what the journal holds after
// its last snapshot, and a clean stop leaves none: it writes a snapshot that the next start, of any
// version, starts from. Only a crash or a kill leaves some. When a binary finds history another
// version logged, another binary's or its own under another configuration, it does not start:
// [New] returns an error that names the tick and both versions, and [Main] exits with ExitUsage.
// The upgrade then goes the same way a clean one does:
//
//  1. start the binary that wrote the journal on the same directory, with the configuration it
//     wrote it under, and let it recover;
//  2. stop it with SIGINT or SIGTERM, which writes the snapshot;
//  3. start the new binary.
//
// In the development loop every rebuild is a new version. A stop with Ctrl-C, SIGINT or SIGTERM,
// and `world reload`, which stops the shard that way, leave nothing to replay, and the rebuilt
// binary starts from the snapshot. A crash, a SIGKILL, or a container stop that runs out of its
// grace period and kills the shard, leaves history that only the old binary may replay: run it
// once more and stop it cleanly, or remove the journal directory to start the shard afresh.
//
// When the binary that wrote the history is gone, a last resort is to pin the new binary to its
// version: WORLD_SIM_VERSION set to the 64 hexadecimal digits of the logged version, which the
// refusal prints whole ([Options.SimVersion] in code). The pinned binary then replays that
// history as its own and serves what it computes. That is sound only for the binary that logged
// the history, or one whose simulation is unchanged from it: the same systems computing the same
// results from the same inputs. Any other binary serves outcomes the logged ones never had, which
// a digest that still matches does not show: a command answered otherwise may change no state.
// The replies to durable commands are the exception: the journal holds each with its tick, and a
// pinned binary that answers one otherwise does not start, the recovery diverging at that tick.
// The configuration must be the logged one too, outbox limits included: under the logged config
// hash each replayed tick's digest and durable replies are checked, and under another the ticks
// are replayed unchecked, as another build's, a durable command keeps the reply the journal holds
// for it, and the limits decide anew what the history's posts were. Remove the pin once
// the binary has recovered and stopped cleanly, or it keeps naming every later build that
// version. A pin replaces the whole version, the executable's part and the config hash's; the
// version mode prints it.
//
// The replay mode replays history of any version, and counts the ticks another version wrote as
// unverified.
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
// The fifth step is not only a tick boundary's. The journal's writer wakes the loop when a batch of
// the log is written and synced, and the loop runs the step then, between two ticks. A tick is
// durable once its commit record is, and that record goes to storage with the next tick's record
// (see package journal, "Durability"): a durable reply waits up to about a tick interval, which at
// twenty ticks a second is fifty milliseconds, and the sync of that batch, and not for the boundary
// after the sync as well, which would be another interval. The step also runs right after a tick,
// before the tick's own bookkeeping, and first thing at a boundary, before the tick's clock starts.
//
// So a session is sent a tick's state, its events and the replies to commands that are not
// durable as soon as the tick has run, and the reply to a durable command only once the journal
// has the tick. A process that is killed may have sent its clients ticks the next process does
// not have: it comes back at the last tick its journal has, which can be lower than what a client
// saw, and the client's state is replaced by the baseline of its next stream. A reply a client
// holds to a durable command is of a command the journal says ran, and is the reply the journal
// holds: the tick's commit record carries it, and the memory a recovery rebuilds of the sessions'
// commands takes it from there, so a client that sends the command again after a restart is told
// the same. A reply to another command can be of a lost tick, a lost acknowledgement (see package
// transport, "Only durable replies wait for the journal"). No command runs twice either way. With
// WORLD_JOURNAL_SYNC=none the watermark is what is written, not what is synced: enough against
// a kill of the process, not against a loss of power, which is why a shard that declares a durable
// command does not start on such a journal unless told to accept that (see Booting).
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
//	world.sessions.goodbyes    {session} sessions the shard ended with a goodbye, and the
//	                                       streams it waited for after one, by
//	                                       world.goodbye.outcome (below)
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
// The outcomes of world.sessions.goodbyes: said, a goodbye the shard sent or meant to send as
// the last message of a session it ended; then, for each stream it waited for after one, answered
// (the client closed its half), gone (the client reset or lost the stream), unanswered (the wait
// ran out), cut (it was not waited for to the end) or unwritten (the goodbye could not be
// written), as [transport.GoodbyeStats] counts them.
//
// Each tick is a span, world.tick, with a child span per system named after the system, one
// for the commit, world.commit, and one for the frames, world.events.dispatch.
//
// A link records metrics of its own, with the meter the game gives it when it builds the link:
// the host's meter provider, as package isc's documentation shows. An inter-shard link (isc)
// records, among others, the two an operator watches for what waits on them:
//
//	world.isc.outbox.parked              {destination} destinations whose oldest message the
//	                                                      broker refuses for good, until an
//	                                                      operator retries or drops it
//	world.isc.inbox.dead_letters_owed    {message}     dead letters the shard's state owes and
//	                                                      the broker has not yet accepted
//
// # Management and debugging
//
// The operators' services have a listener of their own, the management listener, at
// [Options.ManagementListen]: the session listener, which players reach, never serves them,
// whatever the player authentication is. The host binds it when it has a service to put on it:
// the debug service, with [Options.Debug], and the link service, when a link in [Options.Links]
// is an [OperableLink], as the inter-shard link is. Otherwise nothing listens there.
//
// The default, [DefaultManagementListen], is 127.0.0.1:5001, on the loopback interface: on a
// developer's machine the CLI reaches it and nothing else does. Two shards on one machine each
// need their own WORLD_MANAGEMENT_LISTEN, as they need their own WORLD_LISTEN; port 0 picks
// a free one. The "the shard is serving" log line carries the listener's address as
// management_address, and [Host.ManagementAddr] returns it.
//
// Off the loopback interface the listener needs the operator's authorization: the host does not
// start with a WORLD_MANAGEMENT_LISTEN that is not a loopback address (an empty host as in
// ":5001", 0.0.0.0, a host name) unless WORLD_MANAGEMENT_TOKEN is set. With a token, on any
// address, every request to every service on the listener must carry it in an
// "Authorization: Bearer <token>" header, and one that does not is refused with
// CodeUnauthenticated before it is read. Use a long random secret.
//
// The link service (link.proto): Parked lists the destinations the shard's links have parked,
// because the broker refuses their oldest message for good (a message larger than it takes), with
// the broker's reason, the refused message's outbox ID, when it was parked and what waits behind
// it. Retry makes the link send to one again, from the refused message, once the broker has been
// made to take it; Drop dead-letters the refused message and goes on with the ones behind it. An
// address no link has parked is CodeNotFound. Each call runs between two ticks, like the debug
// service's, and a stopping shard answers CodeUnavailable. An operator's Retry and Drop are
// logged. A parked destination is also in the link's metrics (see Telemetry).
//
// The debug service: Pause stops the loop at a tick boundary and keeps the sessions, Step runs
// ticks on a paused shard, Resume starts the loop again, GetState reads the shard's state between
// two ticks, Introspect describes its schema and schedule, and Reset ends the run when the game
// includes [DebugModule]. A tick's commit record goes to storage with the next tick's record, and
// a paused shard runs no next tick: Pause, and Step after its last tick, hand that record to the
// journal's writer, so that the last tick becomes durable, and its held replies to durable
// commands go out and the links are told so when the writer wakes the loop.
//
// Every debug request runs between two ticks, on the tick loop's goroutine. A GetState renders at
// most WORLD_DEBUG_STATE_LIMIT bytes of values and their JSON; a larger state is refused with
// CodeResourceExhausted, as soon as the rendering passes the limit, and is read in parts by naming
// a few types in the request, or with omit_json and omit_entities. A Step runs at most 10,000
// ticks.
//
// A tool that drives an operator's service, such as the world CLI's debugger or an operator's
// console for parked destinations, connects to the management listener and not to the session
// address, and sends the token when there is one:
//
//   - A shard the CLI runs as a process on the developer's machine listens on the default, or on
//     the address the CLI gives it in WORLD_MANAGEMENT_LISTEN, and needs no token.
//   - A shard in a container (world start): the container's loopback interface is not the host
//     machine's, so a management listener on 127.0.0.1 inside it cannot be reached from the CLI.
//     The CLI sets WORLD_MANAGEMENT_LISTEN=0.0.0.0:5001 inside the container, generates a token
//     for each run and sets it in WORLD_MANAGEMENT_TOKEN, publishes the container's port 5001 on
//     the host machine's loopback interface only (127.0.0.1:<host port>:5001, never 0.0.0.0), and
//     sends the token with every request. A local edge that routes debug requests to the shards
//     sends them to that port, not to the session port.
//   - A hosted shard keeps the default, or serves the management listener on a private network
//     with a token from the deployment's secrets. It is never exposed on the public ingress.
package host
