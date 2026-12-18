package wire

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/world"
)

var (
	// ErrLockMismatch reports a shard whose types are not the ones its world.lock pins. Bind
	// returns it, wrapped in a *MismatchError that lists the differences.
	ErrLockMismatch = errors.New("wire: the shard's types do not match world.lock")
	// ErrStaleCodec reports a generated codec that was generated from another lock.
	ErrStaleCodec = errors.New("wire: a generated codec is out of date")
	// ErrMissingCodec reports a registered type that Bind was given no generated codec for.
	ErrMissingCodec = errors.New("wire: a registered type has no generated codec")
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
	// Name is the wire name it was registered under.
	Name string
	// Kind is spelled as [world.Kind] spells it, except for KindSnapshotter, which the world
	// lists among its custom sections rather than its schema.
	Kind Kind
	// Visibility is that of a table or var, and VisibilityPrivate for every other kind.
	Visibility Visibility
	// Type and Codec are nil for a snapshotter.
	Type  reflect.Type
	Codec *RowCodec
}

// Catalog is the wire view of one shard: every registered type with the type ID its lock pins
// and its codec. Bind builds it. A Catalog is immutable and safe for concurrent use.
type Catalog struct {
	// lock is the catalog's own copy of the lock it was bound to, and lockText its text.
	lock     *Lock
	lockText string
	epoch    uint32
	hash     [sha256.Size]byte
	// accepted holds the schema hash of every revision in the lock's history at its epoch: see
	// [Catalog.AcceptsClient].
	accepted map[[sha256.Size]byte]struct{}
	entries  []Entry
	byID     map[uint32]*Entry
	byName   map[string]*Entry
	byType   map[reflect.Type]*Entry
}

// Option configures [Bind].
type Option func(*bindConfig)

type bindConfig struct {
	generated    []Generated
	snapshotters []string
	reflection   bool
}

// WithCodecs passes Bind the codecs `world gen` generated, as a package's WireCodecs function
// lists them. Every registered type needs one.
func WithCodecs(generated ...Generated) Option {
	return func(c *bindConfig) { c.generated = append(c.generated, generated...) }
}

// WithSnapshotters names the snapshotters the shard registered with [world.RegisterSnapshotter].
// The lock pins each one's name, so that removing or renaming one is a finding like removing a
// table.
func WithSnapshotters(names ...string) Option {
	return func(c *bindConfig) { c.snapshotters = append(c.snapshotters, names...) }
}

// WithReflection is for tests and tools only. It lets Bind code a registered type that has no
// generated codec with one it builds from reflection, which produces the same bytes far more
// slowly. A shard that serves clients runs with the codecs `world gen` emitted.
func WithReflection() Option {
	return func(c *bindConfig) { c.reflection = true }
}

// Bind is the boot check. It derives the schema of the types a shard registered and compares it
// with the lock: if they differ in any way it returns a *MismatchError and the host must not
// start, so a binary whose world.lock is stale cannot deploy.
//
// On success it returns the shard's Catalog. Each registered type is coded by the generated codec
// passed in with [WithCodecs]. A type that has none fails with ErrMissingCodec, unless the
// caller opts into [WithReflection], and a codec generated from another lock fails with
// ErrStaleCodec.
func Bind(entries []world.SchemaEntry, lock *Lock, opts ...Option) (*Catalog, error) {
	var cfg bindConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	if lock == nil {
		return nil, fmt.Errorf("%w: there is no lock", ErrLockMismatch)
	}

	schema, decls, err := reflectDecls(entries, cfg.snapshotters)
	if err != nil {
		return nil, err
	}

	if findings := Check(schema, lock); len(findings) > 0 {
		return nil, &MismatchError{Findings: findings}
	}

	byType := make(map[reflect.Type]Generated, len(cfg.generated))
	for _, g := range cfg.generated {
		if _, dup := byType[g.Type()]; dup {
			return nil, fmt.Errorf("%w: two generated codecs for %s", ErrSchema, g.Type())
		}

		byType[g.Type()] = g
	}

	own, _ := renamed(lock, nil)
	c := newCatalog(own, len(decls))
	compiler := newCoderCompiler(lock)

	var missing []string

	for _, decl := range decls {
		// Check found no difference, so the lock has every declared type.
		locked, _ := lock.Type(decl.Name)
		entry := Entry{ID: locked.ID, Name: decl.Name, Kind: decl.Kind, Visibility: decl.Visibility}

		if decl.Type != nil {
			entry.Type = decl.Type.Go

			entry.Codec, err = bindCodec(compiler, decl, byType, cfg.reflection)
			if err != nil {
				return nil, err
			}

			if entry.Codec == nil {
				missing = append(missing, decl.Name)
			}
		}

		c.entries = append(c.entries, entry)
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: %s; run `world gen` and pass every WireCodecs to wire.Bind",
			ErrMissingCodec, strings.Join(missing, ", "))
	}

	c.index()

	return c, nil
}

// bindCodec returns the codec of a registered type: its generated one, checked against the lock,
// or with reflection allowed one built from reflection. It returns nil when there is neither.
func bindCodec(cc *coderCompiler, decl Decl, generated map[reflect.Type]Generated, reflection bool) (*RowCodec, error) {
	if g, ok := generated[decl.Type.Go]; ok {
		if want, _ := cc.lock.Fingerprint(decl.Name); g.fingerprint != want {
			return nil, fmt.Errorf("%w: the codec of %s was generated from another world.lock; run `world gen`",
				ErrStaleCodec, decl.Name)
		}

		return g.codec, nil
	}

	if !reflection {
		return nil, nil //nolint:nilnil // no codec, and no error: Bind lists every type that lacks one
	}

	coder, err := cc.registered(decl)
	if err != nil {
		return nil, err
	}

	return coder.rowCodec(), nil
}

// BindText is Bind for a lock still in its text form, as a host has it when it embeds
// world.lock in the binary.
func BindText(entries []world.SchemaEntry, lockText string, opts ...Option) (*Catalog, error) {
	lock, err := ParseLock(lockText)
	if err != nil {
		return nil, err
	}

	return Bind(entries, lock, opts...)
}

// ReflectCatalog is for tests and tools only: it binds the registered types and snapshotters to a
// new lock that pins exactly them, with codecs built from reflection. It is what a test harness
// uses when there is no world.lock and no generated code.
func ReflectCatalog(entries []world.SchemaEntry, snapshotters ...string) (*Catalog, error) {
	schema, err := Reflect(entries, snapshotters...)
	if err != nil {
		return nil, err
	}

	return Bind(entries, NewLock(schema), WithSnapshotters(snapshotters...), WithReflection())
}

func newCatalog(lock *Lock, n int) *Catalog {
	accepted := lock.Accepted()

	c := &Catalog{
		lock:     lock,
		lockText: string(lock.Format()),
		epoch:    lock.Epoch,
		hash:     lock.Hash(),
		accepted: make(map[[sha256.Size]byte]struct{}, len(accepted)),
		entries:  make([]Entry, 0, n),
		byID:     make(map[uint32]*Entry, n),
		byName:   make(map[string]*Entry, n),
		byType:   make(map[reflect.Type]*Entry, n),
	}

	for _, r := range accepted {
		c.accepted[r.SchemaHash] = struct{}{}
	}

	return c
}

// index sorts the entries by type ID and indexes them.
func (c *Catalog) index() {
	slices.SortFunc(c.entries, func(x, y Entry) int { return cmp.Compare(x.ID, y.ID) })

	for i := range c.entries {
		entry := &c.entries[i]
		c.byID[entry.ID], c.byName[entry.Name] = entry, entry

		if entry.Type != nil {
			c.byType[entry.Type] = entry
		}
	}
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

// RevisionNumber returns the [Lock.RevisionNumber] of the lock the catalog was bound to.
func (c *Catalog) RevisionNumber() uint64 {
	return c.lock.RevisionNumber()
}

// Lock returns the lock the catalog was bound to. It is shared: do not change it.
func (c *Catalog) Lock() *Lock {
	return c.lock
}

// LockText returns the text of the lock the catalog was bound to, as [Lock.Format] writes it. A
// snapshot embeds it, so that a later build can tell what the snapshot's type IDs and field
// numbers meant.
func (c *Catalog) LockText() string {
	return c.lockText
}

// Codecs returns the codec of every registered Go type, for [world.Options.Codecs] or
// [world.World.BindCodecs]. The caller owns the map.
func (c *Catalog) Codecs() map[reflect.Type]world.Codec {
	out := make(map[reflect.Type]world.Codec, len(c.byType))
	for t, entry := range c.byType {
		out[t] = entry.Codec
	}

	return out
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

	var b strings.Builder

	for _, n := range slices.Sorted(maps.Keys(reached)) {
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
		for _, held := range f.Type.StructNames(nil) {
			l.reach(held, reached)
		}
	}
}
