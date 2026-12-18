package snapshot

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// Header is what a snapshot says about what wrote it.
type Header struct {
	Format        uint32
	ProtocolEpoch uint32
	SchemaHash    []byte
	Tick          world.TickNum
	LockRevision  uint64
	StreamEpoch   uint64
}

// Option configures Decode.
type Option func(*decodeOptions)

type decodeOptions struct {
	allowNewer bool
}

// AllowNewer makes Decode accept a snapshot a newer build wrote, under a lock that descends from
// the running one within its protocol epoch: an operator's explicit choice to roll a deploy back
// over newer state. Types the running build does not know are dropped, and fields it does not know
// are skipped.
func AllowNewer() Option {
	return func(o *decodeOptions) { o.allowNewer = true }
}

// Snapshot is a decoded snapshot. It implements [world.StateSource]: pass it to
// [world.World.Load]. Rows, values and payloads are decoded as Load asks for them, with the codecs
// bound in the loading world, so an error in their bytes surfaces from Load, wrapping ErrCorrupt.
//
// A Snapshot keeps the bytes it was decoded from: do not change them while it is in use.
type Snapshot struct {
	cat      *wire.Catalog
	header   Header
	lockText string
	newer    bool
	same     bool

	initPending   bool
	sessionMemory []byte

	slots    []world.EntitySlot
	free     []uint32
	spawnSeq uint64

	tables     map[uint32]*tableState
	singletons map[uint32][]byte
	timers     map[uint32]*timerState
	outboxes   map[uint32]*outboxState
	custom     map[string]world.CustomSection
}

var _ world.StateSource = (*Snapshot)(nil)

type tableState struct {
	indexes     []uint32
	generations []uint32
	rows        [][]byte
}

type timerState struct {
	fireTicks []uint64
	seqs      []uint64
	payloads  [][]byte
}

type outboxState struct {
	epochs    []uint64
	ticks     []uint64
	seqs      []uint32
	addresses []string
	payloads  [][]byte
}

// Decode reads snapshot bytes for the shard the catalog is bound to. It verifies the checksum,
// the framing and the header, then checks the snapshot's lock against the catalog's:
//
//   - the same schema hash loads as is;
//   - a lock the catalog's lock descends from loads by type ID and field number: fields added
//     since load as zero, removed types and fields are dropped;
//   - a lock that descends from the catalog's (a rollback deploy) is refused with
//     ErrNewerSnapshot, unless AllowNewer is given;
//   - any other lock is refused with ErrIncompatible.
//
// Errors wrap ErrCorrupt for damaged bytes and ErrFormat for an unknown layout.
func Decode(data []byte, cat *wire.Catalog, opts ...Option) (*Snapshot, error) {
	if cat == nil {
		return nil, fmt.Errorf("%w: there is no catalog", ErrNotBound)
	}

	var o decodeOptions
	for _, opt := range opts {
		opt(&o)
	}

	msg, err := body(data)
	if err != nil {
		return nil, err
	}

	s := &Snapshot{
		cat:        cat,
		tables:     make(map[uint32]*tableState),
		singletons: make(map[uint32][]byte),
		timers:     make(map[uint32]*timerState),
		outboxes:   make(map[uint32]*outboxState),
		custom:     make(map[string]world.CustomSection),
	}

	if err := s.read(msg); err != nil {
		if errors.Is(err, ErrFormat) {
			return nil, err
		}

		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}

	if err := s.gate(o); err != nil {
		return nil, err
	}

	return s, nil
}

// Header returns the snapshot's header.
func (s *Snapshot) Header() Header {
	return s.header
}

// LockText returns the text of the world.lock the snapshot was written under.
func (s *Snapshot) LockText() string {
	return s.lockText
}

// SameSchema reports whether the snapshot was written under the catalog's schema.
func (s *Snapshot) SameSchema() bool {
	return s.same
}

// Newer reports whether a newer build wrote the snapshot, which Decode accepted under AllowNewer.
func (s *Snapshot) Newer() bool {
	return s.newer
}

// SessionMemory returns the session layer's saved memory. It aliases the snapshot's bytes.
func (s *Snapshot) SessionMemory() []byte {
	return s.sessionMemory
}

// gate is the compatibility check of the snapshot's lock against the catalog's, and of every
// stored type against the lock that applies.
func (s *Snapshot) gate(o decodeOptions) error {
	hash := s.cat.SchemaHash()
	if bytes.Equal(s.header.SchemaHash, hash[:]) && s.header.ProtocolEpoch == s.cat.Epoch() {
		s.same = true
		return s.known(nil, false)
	}

	written, err := wire.ParseLock(s.lockText)
	if err != nil {
		return fmt.Errorf("%w: its world.lock: %w", ErrCorrupt, err)
	}

	if h := written.Hash(); !bytes.Equal(h[:], s.header.SchemaHash) || written.Epoch != s.header.ProtocolEpoch {
		return fmt.Errorf("%w: its world.lock is not the one its header names", ErrCorrupt)
	}

	running := s.cat.Lock()

	lineage := running.CheckLineage(written)
	if lineage == nil {
		return s.known(written, false)
	}

	if written.CheckLineage(running) == nil {
		if o.allowNewer && written.Epoch == running.Epoch {
			s.newer = true
			return s.known(written, true)
		}

		return fmt.Errorf("%w: it was written under world.lock revision %d (%s, epoch %d) and this build has "+
			"revision %d (%s, epoch %d); deploy the newer build, or allow loading newer snapshots",
			ErrNewerSnapshot, written.RevisionNumber(), written.Revision(), written.Epoch,
			running.RevisionNumber(), running.Revision(), running.Epoch)
	}

	return fmt.Errorf("%w: written under revision %d (%s, schema %s), and this build is at revision %d (%s, "+
		"schema %s): %w", ErrIncompatible, written.RevisionNumber(), written.Revision(), short(s.header.SchemaHash),
		running.RevisionNumber(), running.Revision(), short(hash[:]), lineage)
}

func short(hash []byte) string {
	const shown = 6

	if len(hash) > shown {
		hash = hash[:shown]
	}

	return hex.EncodeToString(hash)
}

// known checks every stored type ID against the catalog. One the catalog lacks is damage when the
// snapshot has the catalog's schema; otherwise it must be in the written lock, and is dropped: the
// running lock retired it, or, for a newer snapshot, never had it.
func (s *Snapshot) known(written *wire.Lock, newer bool) error {
	check := func(id uint32, kind world.Kind) (bool, error) {
		if e, ok := s.cat.ByID(id); ok {
			if world.Kind(e.Kind) != kind {
				return false, fmt.Errorf("%w: it holds a %s with type ID %d, which is the %s %s", ErrCorrupt, kind, id,
					e.Kind, e.Name)
			}

			return true, nil
		}

		if written == nil {
			return false, fmt.Errorf("%w: it holds a %s with type ID %d, which its lock does not have", ErrCorrupt,
				kind, id)
		}

		if !newer && !lockHasID(written, id) {
			return false, fmt.Errorf("%w: it holds a %s with type ID %d, which its lock does not have", ErrCorrupt,
				kind, id)
		}

		return false, nil
	}

	if err := prune(s.tables, world.KindTable, check); err != nil {
		return err
	}

	if err := prune(s.singletons, world.KindVar, check); err != nil {
		return err
	}

	if err := prune(s.timers, world.KindTimers, check); err != nil {
		return err
	}

	return prune(s.outboxes, world.KindOutbox, check)
}

// prune checks every type ID of one section, in ascending order so that the error for a damaged
// snapshot is always the same, and drops the ones check says not to keep.
func prune[V any](m map[uint32]V, kind world.Kind, check func(uint32, world.Kind) (bool, error)) error {
	for _, id := range sortedKeys(m) {
		keep, err := check(id, kind)
		if err != nil {
			return err
		}

		if !keep {
			delete(m, id)
		}
	}

	return nil
}

func lockHasID(l *wire.Lock, id uint32) bool {
	return slices.ContainsFunc(l.Types, func(t wire.Type) bool { return t.ID == id })
}

func sortedKeys[V any](m map[uint32]V) []uint32 {
	keys := make([]uint32, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}

// Tick implements world.StateSource.
func (s *Snapshot) Tick() world.TickNum { return s.header.Tick }

// InitPending implements world.StateSource.
func (s *Snapshot) InitPending() bool { return s.initPending }

// StreamEpoch implements world.StateSource.
func (s *Snapshot) StreamEpoch() uint64 { return s.header.StreamEpoch }

// SpawnSeq implements world.StateSource.
func (s *Snapshot) SpawnSeq() uint64 { return s.spawnSeq }

// EntitySlots implements world.StateSource.
func (s *Snapshot) EntitySlots() int { return len(s.slots) }

// EntitySlot implements world.StateSource.
func (s *Snapshot) EntitySlot(i int) world.EntitySlot { return s.slots[i] }

// FreeList implements world.StateSource.
func (s *Snapshot) FreeList() []uint32 { return s.free }

// id returns the type ID of a registered store, and false when the catalog lacks it.
func (s *Snapshot) id(entry *world.SchemaEntry) (uint32, error) {
	e, ok := s.cat.ByName(entry.Name)
	if !ok || world.Kind(e.Kind) != entry.Kind {
		return 0, fmt.Errorf("%w: the %s %s", ErrNotBound, entry.Kind, entry.Name)
	}

	return e.ID, nil
}

// LoadTable implements world.StateSource.
func (s *Snapshot) LoadTable(entry *world.SchemaEntry, into *world.TableLoader) error {
	id, err := s.id(entry)
	if err != nil {
		return err
	}

	t, ok := s.tables[id]
	if !ok {
		return nil
	}

	codec, err := codecOf(entry)
	if err != nil {
		return err
	}

	for i, row := range t.rows {
		e := world.EntityFromSlot(t.indexes[i], t.generations[i])
		if err := codec.Decode(row, into.Append(e)); err != nil {
			return fmt.Errorf("%w: table %s, row %d (entity %s): %w", ErrCorrupt, entry.Name, i, e, err)
		}
	}

	return nil
}

// LoadVar implements world.StateSource.
func (s *Snapshot) LoadVar(entry *world.SchemaEntry, into *world.VarLoader) error {
	id, err := s.id(entry)
	if err != nil {
		return err
	}

	value, ok := s.singletons[id]
	if !ok {
		return nil
	}

	codec, err := codecOf(entry)
	if err != nil {
		return err
	}

	if err := codec.Decode(value, into.Ptr()); err != nil {
		return fmt.Errorf("%w: var %s: %w", ErrCorrupt, entry.Name, err)
	}

	return nil
}

// LoadTimers implements world.StateSource.
func (s *Snapshot) LoadTimers(entry *world.SchemaEntry, into *world.TimersLoader) error {
	id, err := s.id(entry)
	if err != nil {
		return err
	}

	t, ok := s.timers[id]
	if !ok {
		return nil
	}

	for i, payload := range t.payloads {
		into.Append(world.TimerItem{FireTick: world.TickNum(t.fireTicks[i]), Seq: t.seqs[i], Payload: payload})
	}

	return nil
}

// LoadOutbox implements world.StateSource.
func (s *Snapshot) LoadOutbox(entry *world.SchemaEntry, into *world.OutboxLoader) error {
	id, err := s.id(entry)
	if err != nil {
		return err
	}

	o, ok := s.outboxes[id]
	if !ok {
		return nil
	}

	for i, payload := range o.payloads {
		msgID := world.OutboxID{Epoch: o.epochs[i], Tick: world.TickNum(o.ticks[i]), Seq: o.seqs[i]}
		into.Append(msgID, world.Address(o.addresses[i]), payload)
	}

	return nil
}

// LoadCustom implements world.StateSource.
func (s *Snapshot) LoadCustom(name string) (world.CustomSection, bool, error) {
	section, ok := s.custom[name]
	return section, ok, nil
}

// errField reports a field of the wrong wire type, or one that does not parse.
var errField = errors.New("malformed field")
