// Package transport is a shard's session service: the v2 protocol of
// proto/worldengine/cardinal/v2/session.proto, served over Connect. One handler speaks Connect,
// gRPC and gRPC-Web, so a browser, a Unity client and a Go program reach the same shard.
//
// # A session
//
// A session is one stream. SessionService.Open is bidirectional: the client sends a ClientHello
// and then its commands, and the shard sends a ServerHello, a baseline, and one frame per tick. A
// client that cannot send on the stream it reads opens the same session with Subscribe, a server
// stream, and sends its commands with Send, a unary call.
//
// The hello is answered at once. A client the shard cannot serve gets a ServerHello with
// HELLO_STATUS_UPDATE_REQUIRED, whose message says why, and the stream ends: one built against
// another protocol epoch, or whose schema hash is neither that of the shard's cardinal.lock nor of
// an ancestor of it at that epoch (wire.Catalog.AcceptsClient), such as a client of a sibling lock
// that gives the shard's type IDs to other types. The baseline
// is taken at the next tick boundary, and from then on the session gets the frame of every tick,
// in order, with no gap and no repeat. A command's reply is in the frame of the tick that ran it,
// unless the game declared the command durable (cardinal.Durable): that reply travels in a
// ReplyBatch, once the journal has the tick, and in no frame. The baseline and the frames do not
// wait for the journal: see "Only durable replies wait for the journal".
//
// An identity has one live session. Opening another replaces the first, whose stream ends with
// CodeAborted ("superseded"), so a client that reconnects does not have to wait for the server to
// notice that its old connection died.
//
// # The tick loop's side
//
// The handlers never touch the shard or the [replica.Builder]. They put what arrives in an inbox,
// and the goroutine that ticks the shard drives the rest, through five methods, in this order
// around each tick:
//
//	server.Poll()                         // at every boundary, tick or no tick
//	inputs = server.Inputs(inputs[:0])    // what the next tick runs
//	result, err := driver.Tick(inputs)
//	result.Replies = server.Committed(result.Tick, result.Replies[:n]) // holds the durable ones
//	frames, err := builder.Build(result)
//	server.Publish(result.Tick, frames)   // copies, queues, never blocks
//	server.Release(journal.Durable())     // whenever the watermark has moved
//
// Committed comes before Build. A command is handed to the shard under a number that carries its
// sequence space above the client's own number (see [Memory]), and the shard's replies come back
// under it: Committed remembers them and puts the client's number back, and only then do the
// frames carry the reply a client waits for. It also takes out the replies to durable commands,
// which it holds itself, and returns the replies the frames are to carry: the frames are built
// from what it returns. Publish panics for a tick whose replies Committed has not taken.
//
// Publish copies a tick's frames out of the builder's buffers once, however many sessions share a
// piece, and queues for each session slices of that copy. It does not wait for a client, and it
// does not wait for the journal.
//
// # Only durable replies wait for the journal
//
// The frames, with their state, their events and the replies to commands that are not durable,
// and the baselines go out as soon as their tick has run. A crash can take such a tick back: the
// shard comes back at the last tick its journal has, which can be lower than what a client holds.
// Its new stream epoch drops the client's state, and the baseline that follows replaces it. What
// a client cannot give back is a reply: a client that was told its command was accepted, from a
// tick that is gone, holds an acknowledgement of a command that is in no history of the shard. It
// does not send the command again, since it has its answer, and as far as the shard goes the
// command never ran: a lost acknowledgement. Nothing runs twice either way (see "Admission").
//
// A game that cannot have that declares the command durable. Every reply a tick gives such a
// command is held: accepted, rejected by the game, not handled, refused by the shard
// (REPLY_CODE_FORBIDDEN, REPLY_CODE_UNKNOWN), and REPLY_CODE_INTERNAL for every command of a tick
// that aborted, since each is what the journal will say of the command. It is held for the
// session its sender's identity has when the tick commits, in a ReplyBatch of that session's
// replies of the tick. [Server.Release] queues, for their sessions and in the order of their
// ticks, the batches of every tick up to the one the journal says is durable. A host calls Release
// whenever its journal's watermark has moved, which the journal's writer tells it
// (journal.Options.OnDurable), so a durable reply waits for the journal and not for the host's
// next look at it: up to about a tick interval and a sync with package journal, which writes a
// tick's commit record with the next tick's record. With a journal that only writes
// (journal.SyncNone) "durable" is "written", which a kill of the process cannot take back and a
// loss of power can; package host serves durable commands on such a journal only when told to
// (CARDINAL_UNSYNCED_EFFECTS). A server with no journal calls Release after every Publish: its
// durable replies follow the frame of their tick.
//
// A reply the transport gives without handing the command to a tick (REPLY_CODE_MALFORMED,
// REPLY_CODE_THROTTLED, REPLY_CODE_EXPIRED, and REPLY_CODE_UNKNOWN for a type ID the catalog does
// not have) is not held, for either kind of command: it goes in the session's next frame. No tick
// ran the command and no journal holds the refusal, so there is nothing a restart could take back;
// and the client, which has its answer, does not send that number again.
//
// The reply to a durable command that is sent again from memory, to a client that repeated the
// command on a new session, follows the same rule: it goes in a ReplyBatch of its own, at once
// when the tick that answered the command is durable, which every tick before the process started
// is, and held for that tick otherwise. After a restart it is the reply the journal holds: package
// journal writes a durable command's reply into its tick's commit record, which is durable before
// the reply leaves the shard, and a recovery hands that reply to [Memory.Replay] in place of any
// other the recovering build computes. A client that repeats the command is told what it was
// told. A batch is never queued ahead of its session's baseline, which is queued when the session
// attaches, before anything can be held for it. A held batch of a session that has ended is
// dropped: its client sends the commands again on its next session and is answered from memory
// then, or was told a new sequence space and has failed them.
//
// The tick loop never waits for the disk, so a journal that falls behind makes the held replies
// grow. They are bounded by [Options.HeldBytes]. When what is held has reached the bound and more
// is to be held, every session with a held batch is ended with CodeUnavailable ("stalled") and
// what was held is dropped: a client must not be left waiting for a reply that was dropped behind
// its back, and the shard cannot keep what it produces for as long as a disk may hang.
// [Stats.Stalled] counts them. Their clients come back like any client whose stream ended, send
// the commands again, and are answered from memory once the journal has the ticks. A session
// with no durable reply waiting is not touched by a stalled disk: it goes on receiving frames and
// the replies to its other commands. A client that waits for a durable reply while the disk hangs
// stops sending once its numbers have run the window ahead of that command (FRAME.md, rule 2).
// The default bound is [DefaultHeldBytes], sixty-four mebibytes; each batch is charged its size
// and a fixed overhead, so that is hundreds of thousands of batches. A disk that hangs for long
// also stops the tick loop through the journal's own bound on the log that waits for its writer
// (journal.Options.PendingBytes): which of the two is reached first depends on how much log a
// tick writes and how many of its replies are durable.
//
// [Stats.RepliesHeld] counts the replies that were held, and [Stats.RepliesReleased] the ones
// among them that were queued for their session; [Options.OnReleased] is told how long each
// batch was held. A batch's age, which [Options.LagLimit] bounds, is counted from its release: a
// client is behind when it does not read what it could have had.
//
// # A lost acknowledgement leaves a hole
//
// A client that was answered for number N from a tick that was lost goes on with N+1, and does
// not send N again. The shard that comes back has a memory of the client's space that ends below
// N: the journal has no trace of N. That is safe, and loses nothing but the acknowledgement:
//
//   - The memory is of numbers, not of a count: a number is admitted when the shard has not seen
//     it and it is not [Options.DedupeWindow] or more below the highest it has seen. N+1 is
//     neither, so it runs. The hole at N is never filled, and nothing needs it to be.
//   - Nothing runs twice. A number the journal has seen is in the recovered memory and does not
//     run again. A number the journal lost is, to the next process, a number it never saw, and it
//     runs only if its client sends it again, which a client does only for a command it has no
//     reply to: then that command ran in no tick that is still there.
//   - Nothing the client waits for falls out of the window. Its unanswered commands are within
//     the window of each other (FRAME.md, rule 2) and are sent again before any new one, so none
//     is below the window of the highest number the next process sees from it.
//   - A space the journal never saw, because every command of it ran after the last durable tick,
//     is not brought back: the client is told a new token ("Sequence spaces"), fails its
//     unanswered commands, none of which ran in a tick that is still there, and counts from 1.
//     What it loses beyond those are the acknowledgements of the lost ticks, as above. A client
//     that holds the reply to a durable command of a space is never in this case: that reply went
//     out when the journal had its tick, and with it the space.
//
// # Admission
//
// A command is identified by its sender and its sequence number, which starts at 1 and grows. The
// server remembers the last [Options.DedupeWindow] numbers of each identity with their replies,
// for as long as the identity has a session and [Options.Retention] after, in the sequence space
// described below. A number it has seen
// never runs again. A client that repeats a command on a new session, because it could not know
// whether the first one arrived, is sent the reply it missed, once, on the session it repeated the
// command on. A session is sent each reply once, and a repeat is answered only where it was
// asked: a client that waits for its old stream to end before it repeats what is unanswered gets
// each reply once. One that repeats while the old stream is still open can get a reply on both,
// and tells them apart by the sequence number.
//
// The memory outlives the process when the shard has a journal: see [Memory]. It is stored with
// every snapshot and brought forward by the ticks a recovery runs again, so a shard that was
// killed and started again still knows which numbers ran and what it answered, for every command
// that ran in a tick the journal kept. A server with no journal remembers nothing across a
// restart: its new stream epoch and its new tokens tell every client that its unanswered commands
// are lost and its numbers start over.
//
// The window is of numbers, not of commands: a command whose number is [Options.DedupeWindow] or
// more below the highest the shard has seen from its identity does not run, since whether it ran
// is forgotten, and is answered REPLY_CODE_EXPIRED on the session it came in on, every time it is
// asked. So a client must not let its numbers run that far ahead of its oldest unanswered
// command. Counting the unanswered commands is not enough: one command that stays unanswered,
// across a few sessions of a client that is behind, falls out of the window while every later one
// is answered. FRAME.md promises clients a window of 128, the default and [MinDedupeWindow]: a
// server is refused a window below it, which could answer EXPIRED to a client that keeps the
// rule, and a shard may remember more.
//
// # Sequence spaces
//
// The numbers are counted in a sequence space, which the reconnect token of the hello messages
// names. An identity has one at a time. A client that opens a session says which token it holds:
//
//   - the one its identity's space has: the session goes on in that space, and the client sends
//     its unanswered commands again under their numbers. That is so whichever stream epoch the
//     client names: a space of a process before this one is there when the journal brought it
//     back;
//   - none, the hello of a client instance that has just started, whether it sends the field empty
//     or leaves it out, or one the shard does not hold any more, because it has forgotten the
//     identity, because another instance took it over, or because no command of the space was in
//     the journal when the shard started again: the session gets a new space and a new token. The
//     client's numbers start at 1, and a client that held another token knows from the new one
//     that the outcome of its unanswered commands is lost. What the shard remembered of the space
//     before is dropped, and so are that space's commands that still waited for a tick and the
//     ones that arrive from its sessions later: each would be answered under a number the new
//     instance uses for a command of its own.
//
// The handlers decide the space when a session registers, and tell the client at once; the tick
// loop, which holds the memory, follows them in the order the sessions registered. The unary Send
// finds its session by the caller's identity alone, so its request carries the token too, and
// commands counted in another space than the session's are refused with CodeFailedPrecondition.
//
// A token is the journal's history and the number of the space. The numbers never repeat within
// a history: a host reserves them in blocks, on disk, before the server hands one out
// ([Options.ReserveSpaces]), so the token of a space that was lost with its process, of which the
// journal holds no trace, never comes to name a space that was started later. Two instances of a
// client therefore never count in one space: an instance is given a space when it starts, or
// when the space it names is not its identity's, and each time the number is one no instance was
// given before; and it goes on in a space only by naming the token of it, which it was told and
// no other instance was.
//
// A command that names no command type, does not decode, or has no sequence number from 1 to
// [MaxSeq] is answered here and never reaches the shard, and so is a command from an identity
// over its rate limit
// ([Options.CommandRate], [Options.CommandBurst]), which is answered REPLY_CODE_THROTTLED: it did
// not run, and its number is spent like any other. A session with more than [Options.MaxPending]
// commands waiting for a tick is ended with CodeResourceExhausted, which bounds what a client can
// make a paused shard hold.
//
// A message larger than [Options.MaxMessageBytes], as it arrives or once inflated, is refused
// before it is decoded: Send and Subscribe fail with CodeResourceExhausted, and so does an Open
// stream whose hello is too large. A later message that is ends the stream's session, with a
// goodbye that says FLOODED and then the same status. The wire puts no cap of its own on a
// command's payload, so this is that cap: a SendRequest with all its commands, or one
// ClientMessage, must fit. In the Connect protocol's JSON form a payload is base64, a third
// larger.
//
// # A client that falls behind
//
// A slow client never slows a tick: each session has a queue and its own writer. The policy is
// the one of the first Cardinal's stream service, which is kept with these changes.
//
//   - A frame that is still unwritten [Options.LagLimit] after its tick ends the session with
//     CodeUnavailable ("lagged"). The client reconnects and gets a fresh baseline. Unchanged.
//   - The queue is also bounded in bytes, by [Options.QueueBytes], as a memory guard. It is 4 MiB
//     by default where the first Cardinal had 16 MiB, since frames are deltas now and the snapshot
//     that used to share the budget does not: the hello and the baseline are not charged, because a
//     baseline is as large as the world and a session that has just asked for one is not behind.
//     The age limit still covers them. A deployment whose clients cannot take a baseline within
//     the lag limit must raise the limit.
//   - A cancelled session whose writer is blocked by flow control has its response's write
//     deadline forced once the write has not moved for [Options.TeardownGrace], which frees the
//     handler; so has a handler that has not finished that long after it returned or refused its
//     client, since the stream's end is a write too. It is set on both Open and Subscribe now.
//     A request Connect refuses before its handler runs (a malformed request) is not under it,
//     and neither is a unary response; a caller the shard cannot name is refused under deadlines
//     of its own, see "Who is calling". The first Cardinal forced the deadline on every
//     session that had not ended within the grace of its cancellation, stuck or not: on a busy
//     machine that reset sessions that were only slow to end, and a reset stream does not tell
//     its client why it ended.
//   - At shutdown each session is first given what its queue holds and then ends with
//     CodeUnavailable, so a client sees every tick the shard ran. This is new.
//   - A connection whose peer vanished is found by HTTP/2 pings ([NewHTTPServer]). The first
//     Cardinal relied on the lag limit alone.
//
// # Who is calling
//
// An [Authenticator] names the sender of every request, from the request's headers, before any
// handler runs: a session's stream and a Send alike pass the one place that asks it.
// [ArgusAuthenticator] verifies an Argus ID player token against the provider's key set;
// [DevAuthenticator] trusts the X-Player-Id header and is for development only. Both return
// [cardinal.PlayerIdentity] of the player.
//
// A caller the authenticator does not name is refused with the status "unauthenticated", and
// that is all it gets: no session, no sequence space, nothing in the tick loop's inbox, and no
// handler, interceptor or decoder ever sees its request. What it can make the shard do is this:
//
//   - check its credentials: for a token, one signature, and a fetch of the provider's key set
//     when the token names a key the shard has not seen, which [ArgusAuthenticator] does at most
//     once every two seconds, for all callers together, and gives up on after a few seconds;
//   - after that, hold one stream and one goroutine, for at most [Options.RefusalWait] and
//     [Options.TeardownGrace] together;
//   - have up to one mebibyte of its request read and dropped.
//
// A token whose key cannot be fetched now, because another fetch has the turn or the provider
// does not answer, is not refused: its request ends with "unavailable", and its client may come
// back.
//
// Each such request is bounded. How many of them wait at one time is not the shard's to bound:
// that is the HTTP server's limit on the streams of a connection, and whatever stands in front of
// the shard and limits connections. [Stats.Unnamed] counts them.
//
// The shard holds the stream that long because it does not write the refusal before the request
// has arrived: all of a request that is one message, and the hello of an Open. A refusal written
// earlier ends an HTTP/2 stream that its client is still sending on, the rest of the request then
// meets a closed stream and is answered with a reset, and a client that comes to the reset before
// it has read the refusal sees a broken stream, which it tries again, for ever. Written when the
// request is in, the refusal is the last thing on the stream. A caller that takes longer than
// RefusalWait to send its request, or sends more than the mebibyte, is refused all the same and
// may see the broken stream: no client that means well does either.
//
// # How a stream ends
//
// The status a stream ends with says what its client may do next, and so does the status of a
// refused Send. FRAME.md has the table ("How a stream ends"), and [EndOf] applies it to the error a
// Go client was given. In short: after "unavailable", and after an end that names no reason, a
// client opens a new stream; after "aborted" only when its user asks; and after any status that
// says the call itself was refused ("unauthenticated", "invalid argument", "resource exhausted"
// and the like, or a hello whose status is not OK) not until something about the call has changed.
//
// # Telling the game
//
// A game that includes [Module] receives a [Connected] signal when an identity gets a session and
// had none, a [Disconnected] when its last one ends, and one [Started] per process start. They
// are inputs like any other: logged with their tick, and replayed with it.
package transport
