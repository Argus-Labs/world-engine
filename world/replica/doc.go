// Package replica replicates a shard's state to its clients. A Builder turns each tick's
// ChangeSet into one frame per session, according to each table's visibility and each session's
// interest, and a Mirror is the Go client that applies those frames. The bytes are the messages of
// proto/worldengine/world/v2/frame.proto; world/wire/FRAME.md says what a client
// does with them. The session stream itself, admission and authentication belong to the transport:
// this package produces and consumes bytes.
//
// # Driving a builder
//
// The goroutine that ticks the shard drives the builder, between ticks:
//
//	result, err := shard.Tick(inputs...)
//	frames, err := builder.Build(result) // one frame per session; write or copy them now
//	id, err := builder.Connect(identity, replica.Everything{})
//	parts, err := builder.Baseline(id)   // the new session's first messages
//
// A session connected after tick N gets a baseline of tick N and then the frames of N+1, N+2 and
// so on: no gap and nothing twice. Connect and Baseline refuse to run between a tick and its
// Build, where a baseline would already hold the tick whose frame comes next.
//
// # Who receives what
//
//   - A Private row never leaves the server.
//   - A Public row goes to every session whose interest holds the entity's root: a child is
//     visible with the entity at the top of its parent chain.
//   - An Owner row goes to the sessions of the identity that owns the entity, whatever their
//     interest. A child has its parent's owner. An entity with no owner has no such session.
//   - An entity owned by a group, an identity made with [world.GroupIdentity], has its Owner rows
//     sent to every identity that hears the group, as the builder's Membership says after the
//     tick. A player who starts hearing a group is sent every row the group owns, and one who
//     stops is told to delete them.
//   - A Public singleton goes to every session. A singleton has no entity and so no owner: an
//     Owner singleton, like a Private one, is not sent.
//   - An event declared with To goes to the sessions of the identity it names, or of every
//     identity that hears the group it names as of the end of the tick, and About on the same
//     type is not consulted. An event declared with About goes to the sessions that could
//     see the entity's root when the tick started or can see it now. Any other event goes to
//     every session.
//   - A command's reply goes to the sessions of its sender's identity, in the frame of the tick
//     that ran it.
//
// When a root enters a session's interest the session is sent the rows of everything under it;
// when it leaves, the session is told to delete them. A row is deleted for a session both when it
// is gone and when the session may no longer see it.
//
// # SyncEvery
//
// A table declared with SyncEvery(n) is flushed on the ticks whose number n divides. Between
// flushes clients hold the value last sent. An insert and a delete travel on their own tick. A
// row a system marked with Write.Urgent travels on that tick. A row whose latest value is the one
// last sent is not sent again, so a row that changes and changes back costs nothing. A baseline,
// and a root entering a session's interest, carry the value last sent and not a newer one: every
// session that holds a row holds the same value of it, which is what lets one encoding of a flush
// serve them all.
//
// # Cost
//
// The public part of a tick is encoded once and shared by every session whose interest is
// Everything; such a session costs a few words per tick unless it has rows of its own. What only
// one identity gets (Owner rows, To events, replies) is encoded once per identity, and what a
// group gets once per group, then copied into the frame of each identity that hears it. For a
// custom interest the builder filters the shared encoding by root. Viewers with the same sets of
// roots before and after the tick can share that filtered public part too.
// Building a tick's frames allocates nothing once the builder's buffers have grown to the size of
// the shard's ticks, provided the catalog's codecs are generated ones.
package replica
