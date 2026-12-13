package wire

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/world"
)

var (
	// ErrLockMismatch reports a shard whose types are not the ones its world.lock pins. Bind
	// returns it, wrapped in a *MismatchError that lists the differences.
	ErrLockMismatch = errors.New("wire: the shard's types do not match world.lock")
	// ErrStaleCodec reports a generated codec that was generated from another lock.
	ErrStaleCodec = errors.New("wire: a generated codec is out of date")
)

// MismatchError is the error Bind returns when a shard's schema and its lock differ. It unwraps
// to ErrLockMismatch.
type MismatchError struct {
	// Findings are the differences, as Check reports them.
	Findings []Finding
}

// Error implements error.
func (e *MismatchError) Error() string {
	var b strings.Builder

	fmt.Fprintf(&b, "%s: %d difference(s); run `world gen` and commit the result", ErrLockMismatch, len(e.Findings))

	for _, f := range e.Findings {
		b.WriteString("\n  " + f.String())
	}

	return b.String()
}

// Unwrap makes [errors.Is] match ErrLockMismatch.
func (e *MismatchError) Unwrap() error {
	return ErrLockMismatch
}

// Entry is one registered type of a bound shard.
type Entry struct {
	// ID is the type ID the lock pins. Frames and snapshots name the type by it.
	ID uint32
	// Name is the wire name, "<module>.<TypeName>".
	Name  string
	Kind  Kind
	Type  reflect.Type
	Codec *RowCodec
}

// Catalog is the wire view of one shard: every registered type with the type ID its lock pins
// and its codec. Bind builds it. A Catalog is immutable and safe for concurrent use.
type Catalog struct {
	// lock is the catalog's own copy of the lock it was bound to.
	lock  *Lock
	epoch uint32
	hash  [sha256.Size]byte
	// accepted holds the schema hash of every revision in the lock's history at its epoch: see
	// [Catalog.AcceptsClient].
	accepted map[[sha256.Size]byte]struct{}
	entries  []Entry
	byID     map[uint32]*Entry
	byName   map[string]*Entry
	byType   map[reflect.Type]*Entry
}

// Bind is the boot check. It derives the schema of the types a shard registered and compares it
// with the lock: if they differ in any way it returns a *MismatchError and the host must not
// start, so a binary whose world.lock is stale cannot deploy.
//
// On success it returns the shard's Catalog. Each type is coded by its generated codec when one
// is passed in, and by a codec built from reflection otherwise. A generated codec that was
// generated from another lock is refused with ErrStaleCodec.
func Bind(entries []world.SchemaEntry, lock *Lock, generated ...Generated) (*Catalog, error) {
	return bind(entries, lock, generated, false)
}

// BindText is Bind for a lock still in its text form, as a host has it when it embeds
// world.lock in the binary.
func BindText(entries []world.SchemaEntry, lockText string, generated ...Generated) (*Catalog, error) {
	lock, err := ParseLock(lockText)
	if err != nil {
		return nil, err
	}

	return Bind(entries, lock, generated...)
}

func bind(entries []world.SchemaEntry, lock *Lock, generated []Generated, nameAnonymous bool) (*Catalog, error) {
	if lock == nil {
		return nil, fmt.Errorf("%w: there is no lock", ErrLockMismatch)
	}

	schema, decls, err := reflectDecls(entries, nameAnonymous)
	if err != nil {
		return nil, err
	}

	if findings := Check(schema, lock); len(findings) > 0 {
		return nil, &MismatchError{Findings: findings}
	}

	byType := make(map[reflect.Type]Generated, len(generated))
	for _, g := range generated {
		if _, dup := byType[g.Type()]; dup {
			return nil, fmt.Errorf("%w: two generated codecs for %s", ErrSchema, g.Type())
		}

		byType[g.Type()] = g
	}

	own, _ := renamed(lock, nil)

	accepted := lock.Accepted()

	c := &Catalog{
		lock:     own,
		epoch:    lock.Epoch,
		hash:     lock.Hash(),
		accepted: make(map[[sha256.Size]byte]struct{}, len(accepted)),
		entries:  make([]Entry, 0, len(decls)),
		byID:     make(map[uint32]*Entry, len(decls)),
		byName:   make(map[string]*Entry, len(decls)),
		byType:   make(map[reflect.Type]*Entry, len(decls)),
	}

	for _, r := range accepted {
		c.accepted[r.SchemaHash] = struct{}{}
	}

	compiler := newCoderCompiler(lock)

	for _, decl := range decls {
		// Check found no difference, so the lock has every declared type.
		locked, _ := lock.Type(decl.Name)

		codec, err := bindCodec(compiler, lock, decl, byType)
		if err != nil {
			return nil, err
		}

		c.entries = append(c.entries, Entry{
			ID: locked.ID, Name: decl.Name, Kind: decl.Kind, Type: decl.Type.Go, Codec: codec,
		})
	}

	slices.SortFunc(c.entries, func(x, y Entry) int { return cmp.Compare(x.ID, y.ID) })

	for i := range c.entries {
		entry := &c.entries[i]
		c.byID[entry.ID], c.byName[entry.Name], c.byType[entry.Type] = entry, entry, entry
	}

	return c, nil
}

func bindCodec(cc *coderCompiler, lock *Lock, decl Decl, generated map[reflect.Type]Generated) (*RowCodec, error) {
	g, ok := generated[decl.Type.Go]
	if !ok {
		c, err := cc.registered(decl)
		if err != nil {
			return nil, err
		}

		return c.rowCodec(), nil
	}

	if want, _ := lock.Fingerprint(decl.Name); g.fingerprint != want {
		return nil, fmt.Errorf("%w: the codec of %s was generated from another world.lock; run `world gen`",
			ErrStaleCodec, decl.Name)
	}

	return g.codec, nil
}

// Epoch returns the protocol epoch of the lock the catalog was bound to.
func (c *Catalog) Epoch() uint32 {
	return c.epoch
}

// SchemaHash returns the schema hash of the lock the catalog was bound to.
func (c *Catalog) SchemaHash() [sha256.Size]byte {
	return c.hash
}

// Revision returns the revision of the lock the catalog was bound to: the last entry of its
// history.
func (c *Catalog) Revision() Revision {
	return c.lock.Revision()
}

// Accepted returns the revisions of the lock's history that a client may have been generated from:
// those at the lock's protocol epoch, oldest first, ending with the lock's own. See
// [Lock.Accepted].
func (c *Catalog) Accepted() []Revision {
	return c.lock.Accepted()
}

// AcceptsClient reports whether the shard can serve a client generated from a lock with the given
// protocol epoch and schema hash: the epoch is the shard's, and the schema hash is that of the
// shard's lock or of one of its ancestors at that epoch (see [Lock.Accepted]). A client generated
// from a sibling of the shard's lock, which may give one type ID to another type, has a schema
// hash that is not among them, and so does one generated from a lock that descends from the
// shard's.
func (c *Catalog) AcceptsClient(epoch uint32, schemaHash []byte) bool {
	if epoch != c.epoch || len(schemaHash) != sha256.Size {
		return false
	}

	_, ok := c.accepted[[sha256.Size]byte(schemaHash)]

	return ok
}

// Entries returns every registered type in ascending type-ID order. The caller owns the slice.
func (c *Catalog) Entries() []Entry {
	return slices.Clone(c.entries)
}

// Keep the indexes small while returning metadata callers can safely edit.
func entryValue(entry *Entry) (Entry, bool) {
	if entry == nil {
		return Entry{}, false
	}

	return *entry, true
}

// ByID returns the type with the given type ID.
func (c *Catalog) ByID(id uint32) (Entry, bool) {
	return entryValue(c.byID[id])
}

// ByName returns the type with the given wire name.
func (c *Catalog) ByName(name string) (Entry, bool) {
	return entryValue(c.byName[name])
}

// ByType returns the entry of a registered Go type. An encoder that holds a
// [world.SchemaEntry] looks its codec up with ByType(entry.Type).
func (c *Catalog) ByType(t reflect.Type) (Entry, bool) {
	return entryValue(c.byType[t])
}

// Fingerprint returns a hash of how the lock pins the named type and every struct it holds,
// directly or not: the part of the lock a codec for the type depends on. A type's visibility is
// not part of it, since it does not change how the type is encoded. It reports false when the
// lock has no such type.
func (l *Lock) Fingerprint(name string) (uint64, bool) {
	if _, ok := l.Type(name); !ok {
		return 0, false
	}

	reached := map[string]struct{}{}
	l.reach(name, reached)

	names := make([]string, 0, len(reached))
	for n := range reached {
		names = append(names, n)
	}

	slices.Sort(names)

	var b strings.Builder

	for _, n := range names {
		if t, ok := l.Type(n); ok {
			codecPart := *t
			codecPart.Visibility = VisibilityPrivate
			formatType(&b, &codecPart)
		}
	}

	sum := sha256.Sum256([]byte(b.String()))

	return binary.BigEndian.Uint64(sum[:]), true
}

// reach adds name and every struct it holds to reached.
func (l *Lock) reach(name string, reached map[string]struct{}) {
	if _, done := reached[name]; done {
		return
	}

	reached[name] = struct{}{}

	t, ok := l.Type(name)
	if !ok {
		return
	}

	for _, f := range t.Fields {
		for _, held := range structNames(f.Type, nil) {
			l.reach(held, reached)
		}
	}
}
