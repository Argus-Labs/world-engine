// Package snapshot persists a World shard's durable state: the snapshot encoding, the
// compatibility gate a restart runs, the asynchronous writer a server's tick loop hands snapshots
// to, and the halt record that keeps a crashing shard from looping.
//
// # Encoding
//
// Encode (or AppendEncode, into a reused buffer) writes a world.StateView as a
// worldengine.world.v3.Snapshot message (proto/worldengine/world/v3/snapshot.proto) followed by
// an 8-byte trailer: a magic number and the CRC-32C of the message. The header names the format,
// the protocol epoch, schema hash, text and revision number of the world.lock the shard runs, the
// tick and the stream epoch. Then come the entity store, every table's rows in dense order, every
// var, every timer store's pending timers, every outbox's unacknowledged durable messages with
// the IDs they were posted under, each snapshotter's versioned section, whether Init is pending,
// and the session layer's memory as opaque bytes. Values are encoded with the codecs bound in the
// world, which must be the catalog's. The bytes are a function of the state: tests hash them.
//
// # Decoding
//
// Decode verifies the trailer and the framing, then compares the snapshot's lock with the running
// catalog's. The same schema loads as is. A snapshot written under an ancestor of the running lock
// loads by type ID and field number. One written under a descendant, by a newer build that was
// rolled back, is refused with ErrNewerSnapshot unless AllowNewer is given; any other lock is
// refused with ErrIncompatible. The result is a world.StateSource for world.World.Load.
//
// # Writing
//
// A Writer takes encoded snapshots from the tick loop without blocking it: a single pending slot,
// latest wins. In the background it writes each to a temporary file, syncs it, renames it to
// snapshot-<tick>.wsnap and syncs the directory, keeps the newest two files, and calls Durable with
// the tick, which never goes back. A write failure stops the writer and is reported through
// Failed: the host must halt. At boot, Latest finds the newest file whose checksum holds.
//
// # Crash loops
//
// When game code panics, the host records the fatal tick's inputs with RecordHalt before it exits.
// At the next boot CheckHalt returns that record when it names the snapshot being restored, so the
// host can refuse the same inputs again, and fails with ErrCrashLoop once the same snapshot has
// halted the shard MaxHaltsPerSnapshot times. The Writer clears the record when a later snapshot
// is on disk.
package snapshot
