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
//
// An identity has one live session. Opening another replaces the first, whose stream ends with
// CodeAborted ("superseded"), so a client that reconnects does not have to wait for the server to
// notice that its old connection died.
//
// # The tick loop's side
//
// The handlers never touch the shard or the [replica.Builder]. They put what arrives in an inbox,
// and the goroutine that ticks the shard drives the rest, through four methods, in this order
// around each tick:
//
//	server.Poll()                         // at every boundary, tick or no tick
//	inputs = server.Inputs(inputs[:0])    // what the next tick runs
//	result, err := driver.Tick(inputs)
//	frames, err := builder.Build(result)
//	server.Publish(frames)                // copies, queues, never blocks
//	server.Committed(result.Tick, result.Replies[:n])
//
// Publish copies a tick's frames out of the builder's buffers once, however many sessions share a
// piece, and hands each session's writer slices of that copy. It does not wait for a client.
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
// and tells them apart by the sequence number. The memory is the process's: a restarted shard
// announces a new stream epoch, which tells clients that their unanswered commands are lost and
// their numbers start over.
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
//   - none, the hello of a client instance that has just started, or one the shard does not hold
//     any more, because it has forgotten the identity or another instance took it over: the
//     session gets a new space and a new token. The client's numbers start at 1, and a client that
//     held another token knows from the new one that the outcome of its unanswered commands is
//     lost. What the shard remembered of the space before is dropped, and so are that space's
//     commands that still waited for a tick and the ones that arrive from its sessions later:
//     each would be answered under a number the new instance uses for a command of its own.
//
// A client from before the token does not send the field. Its session goes on in the space its
// identity has, as it always did, so such a client must still keep its count for as long as it
// keeps its identity. The handlers decide the space when a session registers, and tell the client
// at once; the tick loop, which holds the memory, follows them in the order the sessions
// registered. The unary Send finds its session by the caller's identity alone, so its request
// carries the token too, and commands counted in another space than the session's are refused
// with CodeFailedPrecondition.
//
// A command that names no command type, does not decode, or has no sequence number is answered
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
//     A request refused before its handler runs (no identity, a malformed request) is not under
//     it, and neither is a unary response. The first Cardinal forced the deadline on every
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
// An [Authenticator] names the sender of every request before any handler runs.
// [ArgusAuthenticator] verifies an Argus ID player token against the provider's key set;
// [DevAuthenticator] trusts the X-Player-Id header and is for development only. Both return
// [cardinal.PlayerIdentity] of the player.
//
// A refused request ends with CodeUnauthenticated, and its client should not come back with the
// same credentials. A token signed by a key the shard does not hold sets off a fetch of Argus
// Auth's key set, at most one every two seconds; when the key set cannot be fetched now, the
// request ends with CodeUnavailable instead, and its client may come back.
//
// # Telling the game
//
// A game that includes [Module] receives a [Connected] signal when an identity gets a session and
// had none, a [Disconnected] when its last one ends, and one [Started] per process start. They
// are inputs like any other: logged with their tick, and replayed with it.
package transport
