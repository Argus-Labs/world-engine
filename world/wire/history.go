package wire

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	// ErrLockHistory reports a world.lock whose revision lines do not lead to what it pins:
	// the lock was edited by hand, or two branches' locks were merged. `world gen` did not
	// write it, so its history cannot be trusted to name its ancestors.
	ErrLockHistory = errors.New("wire: the history in world.lock does not lead to what it pins")

	// ErrLineage reports a lock that does not descend from a released lock: see
	// [Lock.CheckLineage].
	ErrLineage = errors.New("wire: the lock does not descend from the released lock")

	// ErrBreaking reports a lock whose history names a released lock as its ancestor, but under
	// which a type ID or field number of the released lock means something else: data written
	// under one cannot be read under the other. See [Lock.CheckLineage].
	ErrBreaking = errors.New("wire: the lock gives a released type ID or field number another meaning")
)

// revisionDomain starts the input of every revision ID, so that an ID is never also a schema
// hash.
const revisionDomain = "lock revision\n"

// Revision is one entry of a lock's history: the lock as one run of `world gen` that changed it
// left it.
type Revision struct {
	// ID names this revision and every one before it: the SHA-256 of the ID of the revision
	// before (32 zero bytes for the first), Epoch and SchemaHash. Two locks generated separately
	// from one parent have different IDs even when they hand out the same numbers.
	ID [sha256.Size]byte
	// SchemaHash is the schema hash the lock had at this revision: see [Lock.Hash].
	SchemaHash [sha256.Size]byte
	// Epoch is the protocol epoch the lock had at this revision.
	Epoch uint32
}

// String is the start of the revision's ID, as a message names it.
func (r Revision) String() string {
	return shortHash(r.ID[:])
}

// revisionID chains a revision's epoch and schema hash onto the revision before it.
func revisionID(parent [sha256.Size]byte, epoch uint32, schemaHash [sha256.Size]byte) [sha256.Size]byte {
	h := sha256.New()
	h.Write([]byte(revisionDomain))
	h.Write(parent[:])
	h.Write(binary.BigEndian.AppendUint32(nil, epoch))
	h.Write(schemaHash[:])

	var id [sha256.Size]byte

	h.Sum(id[:0])

	return id
}

// Revision returns the lock's own revision: the last entry of its history.
func (l *Lock) Revision() Revision {
	h := l.revisions()
	return h[len(h)-1]
}

// RevisionNumber returns how many revisions the lock's history holds: one more with every run of
// `world gen` that changed what it pins. Along one line of descent a later lock has a larger
// number; a snapshot records it so that an operator can tell which of two builds is newer.
func (l *Lock) RevisionNumber() uint64 {
	return uint64(len(l.revisions()))
}

// History returns every revision of the lock, oldest first. The last one is the lock's own.
func (l *Lock) History() []Revision {
	return slices.Clone(l.revisions())
}

// Accepted returns the revisions of the lock's history at its protocol epoch, oldest first: the
// lock's own and every ancestor since the epoch last went up. A client generated from any of them
// reads and writes the shard's types as the shard does, since inside one epoch a lock only adds
// to what its ancestors pinned. A client of another epoch is refused by the epoch rule, and a
// client of a sibling lock, or of a lock that descends from this one, has a schema hash that is
// not among these.
//
// The set is bounded by the epoch: it holds the revisions written since the last breaking change.
func (l *Lock) Accepted() []Revision {
	h := l.revisions()
	first := len(h) - 1

	for first > 0 && h[first-1].Epoch == l.Epoch {
		first--
	}

	return slices.Clone(h[first:])
}

// revisions returns the lock's history. A lock that has none, which only a Lock built by hand can
// be, is its own first revision.
func (l *Lock) revisions() []Revision {
	if len(l.history) == 0 {
		return []Revision{l.root()}
	}

	return l.history
}

// root returns the revision that starts a new history with the lock as it is.
func (l *Lock) root() Revision {
	hash := l.Hash()
	return Revision{ID: revisionID([sha256.Size]byte{}, l.Epoch, hash), SchemaHash: hash, Epoch: l.Epoch}
}

// has reports whether the lock's history holds the revision with the given ID.
func (l *Lock) has(id [sha256.Size]byte) bool {
	return slices.ContainsFunc(l.revisions(), func(r Revision) bool { return r.ID == id })
}

// extendHistory returns history with one more revision for l, which a run of `world gen` produced
// from the lock whose history it is. A run that changed nothing adds nothing. With no history, l
// starts one.
func extendHistory(history []Revision, l *Lock) []Revision {
	hash := l.Hash()

	var parent [sha256.Size]byte

	if n := len(history); n > 0 {
		if history[n-1].SchemaHash == hash {
			return slices.Clone(history)
		}

		parent = history[n-1].ID
	}

	next := Revision{ID: revisionID(parent, l.Epoch, hash), SchemaHash: hash, Epoch: l.Epoch}

	return append(slices.Clone(history), next)
}

// checkHistory verifies that the lock's history is a chain that ends at what the lock pins: each
// ID follows from the one before it, its epoch and its schema hash, epochs never go down, and the
// last revision has the lock's schema hash and epoch.
func (l *Lock) checkHistory() error {
	if len(l.history) == 0 {
		return nil
	}

	var parent [sha256.Size]byte

	epoch := uint32(0)

	for i, r := range l.history {
		switch {
		case r.Epoch < epoch:
			return fmt.Errorf("%w: revision %d is at epoch %d, after one at epoch %d; %s",
				ErrLockHistory, i+1, r.Epoch, epoch, historyRecovery)
		case r.ID != revisionID(parent, r.Epoch, r.SchemaHash):
			return fmt.Errorf("%w: revision %d (%s) does not follow the revision before it; %s",
				ErrLockHistory, i+1, r, historyRecovery)
		}

		parent, epoch = r.ID, r.Epoch
	}

	last := l.history[len(l.history)-1]
	if hash := l.Hash(); last.SchemaHash != hash || last.Epoch != l.Epoch {
		return fmt.Errorf("%w: the last revision (%s) has schema hash %s at epoch %d, and what the lock pins has "+
			"schema hash %s at epoch %d; %s",
			ErrLockHistory, last, shortHash(last.SchemaHash[:]), last.Epoch, shortHash(hash[:]), l.Epoch,
			historyRecovery)
	}

	return nil
}

// historyRecovery says how to get back a lock whose history does not lead to what it pins.
const historyRecovery = "world.lock was edited by hand or merged. Do not merge two locks: " +
	"take the lock of the branch you merge into (or the released one), run `world gen` again, and commit the result"

// CheckLineage reports, as a nil error, that l descends from released, a lock that has shipped:
// released's revision is in l's history, and every type ID and field number released pins means
// the same thing in l, or is retired or reserved there. A client generated from released, or a
// snapshot written under it, is then understood under l: what l removed is dropped, what it added
// is zero.
//
// A lock that was generated from an ancestor of released, but not from released itself, is a
// sibling of it: the two may give one type ID to different types of the same shape. Names do not
// tell them apart, since a renamed type keeps its ID, so only the history does. CheckLineage
// refuses a sibling, and a lock that released descends from, with an error wrapping ErrLineage.
// A lock whose history holds released's revision but that gives one of released's type IDs or
// field numbers another meaning, which only editing it by hand can do, is refused with an error
// wrapping ErrBreaking.
func (l *Lock) CheckLineage(released *Lock) error {
	if want := released.Revision(); !l.has(want.ID) {
		return l.notDescendant(released)
	}

	if err := l.descendsFrom(released); err != nil {
		return fmt.Errorf("%w: %w", ErrBreaking, err)
	}

	return nil
}

// notDescendant explains why l, whose history lacks released's revision, does not descend from
// it.
func (l *Lock) notDescendant(released *Lock) error {
	mine, theirs := l.Revision(), released.Revision()

	if released.has(mine.ID) {
		return fmt.Errorf("%w: this lock (revision %s) is behind the released one (revision %s), which descends "+
			"from it; merge the released lock and run `world gen` again", ErrLineage, mine, theirs)
	}

	for _, r := range slices.Backward(released.revisions()) {
		if l.has(r.ID) {
			return fmt.Errorf("%w: this lock (revision %s) and the released one (revision %s) were generated "+
				"separately from revision %s, and may give one type ID to different types; take the released lock, "+
				"run `world gen` again, and commit the result", ErrLineage, mine, theirs, r)
		}
	}

	return fmt.Errorf("%w: this lock (revision %s) shares no revision with the released one (revision %s): "+
		"it was started again rather than generated from it; take the released lock, run `world gen` again, "+
		"and commit the result", ErrLineage, mine, theirs)
}

// formatHistory writes one line per revision, oldest first: "revision <ID> epoch <epoch> schema
// <schema hash>".
func (l *Lock) formatHistory(b *strings.Builder) {
	b.WriteByte('\n')

	for _, r := range l.revisions() {
		fmt.Fprintf(b, "revision %x epoch %d schema %x\n", r.ID, r.Epoch, r.SchemaHash)
	}
}

// parseRevision reads the words of "revision <ID> epoch <epoch> schema <schema hash>" after the
// first.
func parseRevision(words []string) (Revision, error) {
	var r Revision

	if len(words) != 5 || words[1] != "epoch" || words[3] != "schema" {
		return r, fmt.Errorf("a revision is %q", "revision <ID> epoch <epoch> schema <schema hash>")
	}

	epoch, err := parseNumber(words[2])
	if err != nil {
		return r, err
	}

	r.Epoch = epoch

	for _, field := range []struct {
		dst  []byte
		word string
	}{{r.ID[:], words[0]}, {r.SchemaHash[:], words[4]}} {
		if len(field.word) != hex.EncodedLen(len(field.dst)) {
			return r, fmt.Errorf("%q is not %d bytes in hex", field.word, len(field.dst))
		}

		if _, err := hex.Decode(field.dst, []byte(field.word)); err != nil {
			return r, fmt.Errorf("%q is not %d bytes in hex", field.word, len(field.dst))
		}
	}

	return r, nil
}

// shortHash is the start of a hash, for a message.
func shortHash(hash []byte) string {
	const shown = 6

	if len(hash) > shown {
		hash = hash[:shown]
	}

	return hex.EncodeToString(hash)
}
