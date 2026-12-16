package world

import "slices"

// An undo log exists only while Cmds.Each runs a command. Everything else relies on the tick-start
// shadows: a write outside a command records nothing here.
//
// The log is one list for the whole world, in the order the writes happened, so a rollback undoes
// them in exactly the reverse order whatever mix of tables, singletons and entities a command
// touched. Destroy reaches tables the running system has no handle for, which is why the log
// cannot be per table.

type undoKind uint8

const (
	undoImage       undoKind = iota // a row was about to be written: restore its image
	undoInsert                      // a row was appended
	undoTombstone                   // a row was deleted for the first time this tick
	undoRetomb                      // a row deleted and set again earlier this tick was deleted again
	undoUntombstone                 // a deleted row was set again
	undoUrgent                      // a row was marked urgent
	undoSpawn                       // an entity was spawned
	undoDestroy                     // an entity was destroyed
)

// undoEntry is one step to reverse. owner is a table index; at is a dense row index or an entity
// slot index.
type undoEntry struct {
	kind  undoKind
	owner uint16
	at    uint32
}

// txState is the write-tracking state every table, singleton and the entity store share.
type txState struct {
	// inSavepoint is set while a command runs: writes log their undo.
	inSavepoint bool
	// inEach is set while Cmds.Each runs, to refuse a nested Each.
	inEach bool
	// updating counts the Write.Update callbacks running, to refuse an Each inside one: its
	// pointer would then live across savepoints that never saved its row.
	updating int
	// track is set while a system that holds Cmds runs: rows it takes through Mut are remembered
	// in sysMut, because a later savepoint must be able to restore them.
	track bool

	log []undoEntry
	// sysMut lists the tables the running system holds Mut pointers into.
	sysMut []uint16
	// imaged lists the tables whose image stack is not empty.
	imaged []uint16

	// reset is set once a system has requested a reset of the run this tick; resetMark is its
	// value when the open savepoint started.
	reset, resetMark bool

	// tick is the number of the running tick, which every message it posts carries in its ID.
	// posted is how many messages the tick has posted so far, across every outbox: the sequence
	// number of the next one. postMark is its value when the open savepoint started, so that a
	// rejected command gives back the numbers it took.
	tick             TickNum
	posted, postMark uint32

	// deadWrites counts Set and SpawnChild calls dropped because the entity was not alive. It is a
	// diagnostic, not state, but it follows state back: deadMark is its value when the open
	// savepoint started and dead0 its value when the tick started, so a rejected command and an
	// aborted tick leave no count behind either.
	deadWrites, deadMark, dead0 uint64
	// rowImages counts the row values savepoints have saved, over the world's life. It is not
	// state: tests read it to pin what a pattern of writes costs.
	rowImages uint64
}

func (tx *txState) endUpdate() {
	tx.updating--
}

func (tx *txState) logUndo(kind undoKind, owner uint16, at uint32) {
	tx.log = append(tx.log, undoEntry{kind: kind, owner: owner, at: at})
}

// A savepoint records the length of each signal, event, queue and outbox buffer
// so that rollback can discard everything the command appended.
type outBuffer interface {
	mark() int
	truncate(n int)
}

// openSavepoint starts a command's savepoint for the system behind ctx. It takes an image of
// every row the system has already taken through Mut and of every singleton it can write: the
// system may still hold those pointers and write through them inside the command. It notes which
// of the system's derived resources are built, so that a rollback can drop one the command built.
func (s *World) openSavepoint(ctx *systemCtx) {
	tx := s.tx
	tx.inSavepoint = true

	for _, index := range tx.sysMut {
		s.tables[index].captureHeld()
	}

	for _, cell := range ctx.writeSingletons {
		cell.captureImage()
	}

	for i, out := range ctx.outs {
		ctx.marks[i] = out.mark()
	}

	for i, q := range ctx.drains {
		ctx.drainMarks[i] = q.cursor()
	}

	for i, res := range ctx.resources {
		ctx.built[i] = res.value.Built()
	}

	tx.resetMark = tx.reset
	tx.deadMark = tx.deadWrites
	tx.postMark = tx.posted
}

// rollbackSavepoint undoes everything since openSavepoint, newest first.
func (s *World) rollbackSavepoint(ctx *systemCtx) {
	tx := s.tx

	for _, entry := range slices.Backward(tx.log) {
		switch entry.kind {
		case undoImage, undoInsert, undoTombstone, undoRetomb, undoUntombstone, undoUrgent:
			s.tables[entry.owner].undo(entry.kind, int32(entry.at)) //nolint:gosec // G115: a dense index.
		case undoSpawn:
			s.ents.undoSpawn(entry.at)
		case undoDestroy:
			s.ents.undoDestroy(entry.at)
		}
	}

	// The pointers already held at entry predate every logged write.
	for _, index := range tx.sysMut {
		s.tables[index].restoreHeld()
	}

	// A singleton has one image per savepoint, so it needs no place in the log.
	for _, cell := range ctx.writeSingletons {
		cell.restoreImage()
	}

	for i, out := range ctx.outs {
		out.truncate(ctx.marks[i])
	}

	for i, q := range ctx.drains {
		q.setCursor(ctx.drainMarks[i])
	}

	// A resource first built inside the command was built from the writes undone above.
	for i, res := range ctx.resources {
		if !ctx.built[i] && res.value.Built() {
			res.value.Invalidate()
		}
	}

	tx.reset = tx.resetMark
	tx.deadWrites = tx.deadMark

	if s.limit != nil {
		s.limit.truncate(int(tx.postMark))
	}

	tx.posted = tx.postMark

	s.closeSavepoint(ctx)
}

// closeSavepoint ends a savepoint, keeping whatever state it is called with.
func (s *World) closeSavepoint(ctx *systemCtx) {
	tx := s.tx

	for _, index := range tx.imaged {
		s.tables[index].dropImages()
	}

	for _, cell := range ctx.writeSingletons {
		cell.dropImage()
	}

	tx.imaged = tx.imaged[:0]
	tx.log = tx.log[:0]
	tx.inSavepoint = false
}

// endSystem forgets the rows the system took through Mut: its pointers are dead once it returns.
func (s *World) endSystem() {
	tx := s.tx

	for _, index := range tx.sysMut {
		s.tables[index].base().clearSysMut()
	}

	tx.sysMut = tx.sysMut[:0]
	tx.track = false
}
