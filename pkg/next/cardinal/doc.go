// Package cardinal is the deterministic core of a game shard: typed tables keyed by entity,
// singletons, intra-tick signals, commands, events, and the systems that run over them once per
// fixed tick.
//
// A game is a set of modules. A module's manifest names its state and message types and lists its
// systems. A system is a struct whose handle fields ([Read], [Write], [Cmds], [Emit], and so on)
// are its whole access to the shard; NewShard binds them once.
//
// The core does no I/O and starts no goroutines. A host drives it: every tick it hands
// [Shard.Tick] the admitted inputs and gets back the tick's [ChangeSet], the command replies and a
// state digest. The next state is a function of the previous state, the inputs and the manifest,
// so a host can log inputs, replay them, and compare digests.
//
// # State rules
//
// State and message types are value-closed: no raw slices, maps, pointers, interfaces, channels or
// funcs at any depth. Lists and lookup tables use [List] and [Map]. Copying a value therefore
// copies everything it means, which is what makes shadows, savepoints and checkpoints plain
// copies.
//
// # Tick semantics
//
//   - Systems run one after another, by stage, then module, then manifest order.
//   - A write is visible at once. Delete and Destroy hide the row or entity at once; rows are
//     physically removed, and entity slots freed with their generation bumped, only when the tick
//     commits, so an Entity is never reused inside a tick and a pointer from [Write.Mut] stays
//     valid until the system returns.
//   - A row is reported changed only if its value at commit differs, bit for bit, from its value
//     when the tick started.
//   - [Cmds.Each] runs each command in a savepoint. A returned error undoes everything the command
//     did and becomes its reply.
//   - A panic in a system aborts the tick: state, tick number and digest are exactly as before.
//   - A signal is visible to systems scheduled after its sender, once the sender has returned.
//
// # Writing rows
//
// [Write.Set] stores a row, [Write.Update] edits one in place through a pointer that is good only
// while its callback runs, and [Write.Mut] returns a pointer that stays good until the system
// returns. In a system that holds no [Cmds] they cost the same. In one that does, they do not. A
// command's savepoint must be able to undo every write the command makes, including writes through
// a Mut pointer the system took before [Cmds.Each] or in an earlier command, so every savepoint
// saves a copy of each row the system holds through Mut. When each of n commands takes Mut on a row
// no earlier command took, the batch saves n(n+1)/2 rows: 524,800 for 1,024 commands. In a command
// loop, Get the row, edit the copy and Set it back, or use Update. Either saves each row once, when
// the command first writes it:
//
//	s.Cmds.Each(func(c cardinal.Cmd[Heal]) error {
//		if !s.Health.Update(c.Body.Target, func(hp *Health) { hp.Current += c.Body.Amount }) {
//			return cardinal.Reject("no such target")
//		}
//
//		return nil
//	})
package cardinal
