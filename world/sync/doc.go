// Package sync keeps clients up to date with a shard's state. A Builder turns each tick's
// ChangeSet into one frame per session, according to each table's visibility and each session's
// interest, and a Mirror is the Go client that applies those frames. The bytes are the messages of
// proto/worldengine/world/v3/frame.proto; world/wire/FRAME.md says what a client
// does with them. The session stream itself, admission and authentication belong to the transport:
// this package produces and consumes bytes.
//
// # Driving a builder
//
// The goroutine that ticks the shard drives the builder, between ticks:
//
//	result, err := shard.Tick(inputs...)
//	frames, err := builder.Build(result) // one frame per session; write or copy them now
//	id, err := builder.Connect(identity, sync.Everything{})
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
//   - A Public var goes to every session. A var has no entity and so no owner: an Owner var, like
//     a Private one, is not sent.
//   - Events are delivered in exact emission order across all event types and audiences: Broadcast
//     events reach every session, About (entity) events reach sessions that could see the entity's
//     root when the tick started or can see it now, and To (identity) events reach the sessions of
//     that identity alone.
//   - A command's reply goes to the sessions of its sender's identity, in the frame of the tick
//     that ran it.
//
// When a root enters a session's interest the session is sent the rows of everything under it;
// when it leaves, the session is told to delete them. A row is deleted for a session both when it
// is gone and when the session may no longer see it.
//
// # Cost
//
// The public part of a tick (including Broadcast and About events) is encoded once and shared by
// every session whose interest is Everything; when a session also receives To events interleaved
// with public events, its frame splits the shared buffer at the insertion points without copying
// or re-encoding the shared spans. What only one identity gets (Owner rows, To events, replies)
// is encoded once per identity. For a custom interest the builder filters the shared encoding by
// root. Viewers with the same sets of roots before and after the tick (and no To events of their
// own) share that filtered public part too. Building a tick's frames allocates nothing once the
// builder's buffers have grown to the size of the shard's ticks, provided the catalog's codecs
// are generated ones.
package sync
