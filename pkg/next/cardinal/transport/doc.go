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
// in order, with no gap and no repeat. A command's reply is in the frame of the tick that ran it.
// The baseline and the frames are sent once the journal has their tick, and not before: see
// "Frames wait for the journal".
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
//	server.Committed(result.Tick, result.Replies[:n])
//	frames, err := builder.Build(result)
//	server.Publish(result.Tick, frames)   // copies, holds, never blocks
//	server.Release(journal.Durable())     // whenever the watermark has moved
//
// Committed comes before Build. A command is handed to the shard under a number that carries its
// sequence space above the client's own number (see [Memory]), and the shard's replies come back
// under it: Committed remembers them and puts the client's number back, and only then do the
// frames carry the reply a client waits for. Publish panics for a tick whose replies Committed
// has not taken.
//
// Publish copies a tick's frames out of the builder's buffers once, however many sessions share a
// piece, and keeps for each session slices of that copy. It does not wait for a client, and it
// does not wait for the journal.
//
// # Frames wait for the journal
//
// A client is sent nothing of a tick that a crash of the process could still take back: not its
// state, not its events, not a reply to a command that ran in it, and not a baseline taken at it.
// Publish holds what it is given, and [Server.Release] queues, for their sessions and in the order
// they were held, the frames of every tick up to the one the journal says is durable. A host calls
// Release whenever its journal's watermark has moved, which the journal's writer tells it
// (journal.Options.OnDurable), so a tick's frames wait for the journal and not for the host's next
// look at it: up to about a tick interval and a sync with package journal, which writes a tick's
// commit record with the next tick's record. With a journal that only writes (journal.SyncNone)
// "durable" is "written", which a kill of the process cannot take back and a loss of power can. A
// server with no journal calls Release after every Publish.
//
// The tick loop never waits for the disk, so a journal that falls behind makes the held frames
// grow. They are bounded by [Options.HeldBytes]. When what is held has reached the bound and more
// is to be held, every session with a held message is ended with CodeUnavailable ("stalled") and
// what was held is dropped: a session cannot be left with a frame missing, and the shard cannot
// keep what it produces for as long as a disk may hang. [Stats.Stalled] counts them. Their
// clients come back like any client whose stream ended, are given a baseline, and are answered
// from memory for the commands whose replies went with the dropped frames. The default is
// [DefaultHeldBytes], sixty-four mebibytes: minutes of frames for a small shard, seconds for a
// large one, and in either case far longer than a disk that works is ever behind.
//
// A frame's age, which [Options.LagLimit] bounds, is counted from its release: a client is behind
// when it does not read what it could have had.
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
// is answered. FRAME.md promises clients a window of 128, the default: a shard configured with
// less breaks that promise.
//
// # Sequence spaces
//
// The numbers are counted in a sequence space, which the reconnect token of the hello messages
// names. An identity has one at a time. A client that opens a session says which token it holds:
//
//   - the one its identity's space has, with the stream epoch it was told it in: the session goes
//     on in that space, and the client sends its unanswered commands again under their numbers;
//   - the one its identity's space has, with the stream epoch of a process before this one, in a
//     hello that says the client keeps its count across stream epochs
//     (ClientHello.keeps_sequence_space): the journal brought the space back, and the session goes
//     on in it as in the case above. A client that does not say so is given a new space, like any
//     client before the field was: it fails its waiting commands and counts from 1 at a new
//     stream epoch, and must not find its old numbers there;
//   - none, the hello of a client instance that has just started, or one the shard does not hold
//     any more, because it has forgotten the identity, because another instance took it over, or
//     because no command of the space was in the journal when the shard started again: the
//     session gets a new space and a new token. The client's numbers start at 1, and a client that
//     held another token knows from the new one that the outcome of its unanswered commands is
//     lost. What the shard remembered of the space before is dropped, and so are that space's
//     commands that still waited for a tick and the ones that arrive from its sessions later:
//     each would be answered under a number the new instance uses for a command of its own.
//
// A client from before the token does not send the field. Its session goes on in the space its
// identity has, as it always did, so such a client must still keep its count for as long as it
// keeps its identity. (When that space is one a client that sends the field was told, the two are
// different instances, and the one from before the token gets a space of its own, as an instance
// that takes an identity over does.) It counts with numbers of any size, as it could before there
// were spaces: the CLI's client numbers its commands by its clock. A space that is started for
// such a client is therefore plain: its commands are handed to the shard under the client's own
// numbers, with no space above them, and the journal keeps nothing of it. That loses nothing,
// because a client that was never told its space cannot ask for it back: it counts on after a
// restart, in a space that is new, as it always did.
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
// [MaxSeq] (in a plain space: from 1 to the highest number with the top bit clear) is answered
// here and never reaches the shard, and so is a command from an identity over its rate limit
// ([Options.CommandRate], [Options.CommandBurst]), which is answered REPLY_CODE_THROTTLED: it did
// not run, and its number is spent like any other. A session with more than [Options.MaxPending]
// commands waiting for a tick is ended with CodeResourceExhausted, which bounds what a client can
// make a paused shard hold.
//
// A message larger than [Options.MaxMessageBytes], as it arrives or once inflated, is refused
// before it is decoded: Send and Subscribe fail with CodeResourceExhausted, and an Open stream
// ends with it. The wire puts no cap of its own on a command's payload, so this is that cap: a
// SendRequest with all its commands, or one ClientMessage, must fit. In the Connect protocol's
// JSON form a payload is base64, a third larger.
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
