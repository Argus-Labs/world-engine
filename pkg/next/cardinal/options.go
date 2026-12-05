package cardinal

import (
	"fmt"
	"reflect"
	"unsafe"
)

// Option configures a manifest part. Each option applies to some kinds of part only; NewShard
// rejects one that does not apply.
type Option interface {
	option()
}

// Visibility says which clients receive a component table's or singleton's state. A singleton is
// Private or Public: it has no owner, and NewShard rejects Owner on one.
type Visibility uint8

func (Visibility) option() {}

// Visibility options. They are constants so a manifest cannot reassign them.
const (
	Private Visibility = iota // server only (the default)
	Public                    // clients who can see the entity
	Owner                     // only the entity's owning identity
)

// String returns the lower-case visibility label.
func (v Visibility) String() string {
	switch v {
	case Private:
		return "private"
	case Public:
		return "public"
	case Owner:
		return "owner"
	default:
		return "unknown"
	}
}

// Senders is a set of sender kinds, for From.
type Senders uint8

// Sender kinds. Combine them with |.
const (
	Players Senders = 1 << iota // identities "p:<sub>"
	Shards                      // identities "s:<project.shard>"
	Host                        // the identity "host"
)

type fromOption struct {
	senders Senders
}

func (fromOption) option() {}

// From sets which kinds of sender may send a command or an external signal. A command accepts
// Players by default and an external signal accepts Host. Tick rejects an input from any other
// kind of sender.
func From(senders Senders) Option {
	return fromOption{senders: senders}
}

type syncEveryOption struct {
	n int
}

func (syncEveryOption) option() {}

// SyncEvery asks replication to send a component table at most every n ticks, latest value wins.
// The core only records it; Write.Urgent marks the rows that must not wait.
func SyncEvery(n int) Option {
	return syncEveryOption{n: n}
}

type flagOption uint8

func (flagOption) option() {}

const (
	// PerShard marks a singleton or a queue as surviving a reset of the run: it belongs to the
	// shard, not to the run the shard is currently hosting. The default scope is the run. An
	// outbox always belongs to the shard, with or without the option.
	PerShard flagOption = iota + 1
	// External marks a signal the host may inject as an input, so a Recv with no earlier Send is legal.
	External
)

type aboutOption[E any] struct {
	fn func(E) Entity
}

func (aboutOption[E]) option() {}

// About routes an event to clients that can see the returned entity.
func About[E any](f func(E) Entity) Option {
	return aboutOption[E]{fn: f}
}

type toOption[E any] struct {
	fn func(E) Identity
}

func (toOption[E]) option() {}

// To routes an event to the one returned identity.
func To[E any](f func(E) Identity) Option {
	return toOption[E]{fn: f}
}

// Kind is the kind of a registered type.
type Kind string

// Kinds of registered type.
const (
	KindComponent Kind = "component"
	KindSingleton Kind = "singleton"
	KindSignal    Kind = "signal"
	KindQueue     Kind = "queue"
	KindCommand   Kind = "command"
	KindEvent     Kind = "event"
	KindOutbox    Kind = "outbox"
)

// SchemaEntry describes one registered type and the options it was declared with. Entries are
// fixed once NewShard returns; the pointers a ChangeSet carries stay valid for the shard's life.
type SchemaEntry struct {
	// Name is the wire name, "<module>.<TypeName>".
	Name   string
	Module string
	Kind   Kind
	Type   reflect.Type

	// Visibility applies to components and singletons.
	Visibility Visibility
	// SyncEvery is the replication interval in ticks for a component table; 0 or 1 means every tick.
	SyncEvery int
	// PerShard is set for a singleton or a queue that survives a reset of the run, and for every
	// outbox.
	PerShard bool
	// External is set for a signal the host may inject.
	External bool
	// From is the sender kinds accepted for a command or an external signal.
	From Senders
	// About, when set, returns the entity an event at ptr is about.
	About func(ptr unsafe.Pointer) Entity
	// To, when set, returns the identity an event at ptr is addressed to.
	To func(ptr unsafe.Pointer) Identity

	// plan compares and hashes values of Type.
	plan *typePlan
}

// Same reports whether the values at a and b, both of type e.Type, are the same value. It goes by
// the rule the shard uses to decide whether a row changed and what the digest covers: field by
// field and bit for bit, except that every NaN is one value, and a List or a Map by what it holds
// and not by how it is stored. It lets an encoder or a test compare two values of a registered
// type without knowing the type. It allocates nothing.
func (e *SchemaEntry) Same(a, b unsafe.Pointer) bool {
	if e.plan == nil {
		panic("cardinal: SchemaEntry.Same on an entry no shard registered")
	}

	return e.plan.equal(a, b)
}

// applyOptions folds opts into entry, rejecting any option that does not apply to entry.Kind.
func applyOptions[T any](entry *SchemaEntry, opts []Option) error {
	for _, opt := range opts {
		ok := false

		switch o := opt.(type) {
		case Visibility:
			// A singleton has no owner, so Owner on one could only ever mean "nobody".
			ok = entry.Kind == KindComponent || (entry.Kind == KindSingleton && o != Owner)
			entry.Visibility = o
		case fromOption:
			ok = entry.Kind == KindCommand || entry.Kind == KindSignal
			entry.From = o.senders
		case syncEveryOption:
			ok = entry.Kind == KindComponent && o.n >= 1
			entry.SyncEvery = o.n
		case flagOption:
			ok = applyFlag(entry, o)
		case aboutOption[T]:
			ok = entry.Kind == KindEvent && o.fn != nil
			fn := o.fn
			entry.About = func(ptr unsafe.Pointer) Entity { return fn(*(*T)(ptr)) }
		case toOption[T]:
			ok = entry.Kind == KindEvent && o.fn != nil
			fn := o.fn
			entry.To = func(ptr unsafe.Pointer) Identity { return fn(*(*T)(ptr)) }
		}

		if !ok {
			return fmt.Errorf("%w: %T on %s %s", ErrInvalidOption, opt, entry.Kind, entry.Name)
		}
	}

	if entry.From != 0 && entry.Kind == KindSignal && !entry.External {
		return fmt.Errorf("%w: From on signal %s, which is not External", ErrInvalidOption, entry.Name)
	}

	return nil
}

func applyFlag(entry *SchemaEntry, flag flagOption) bool {
	switch flag {
	case PerShard:
		entry.PerShard = true
		return entry.Kind == KindSingleton || entry.Kind == KindQueue || entry.Kind == KindOutbox
	case External:
		entry.External = true
		return entry.Kind == KindSignal
	default:
		return false
	}
}

// defaultSenders fills in the sender policy the entry did not set.
func defaultSenders(entry *SchemaEntry) {
	if entry.From != 0 {
		return
	}

	switch {
	case entry.Kind == KindCommand:
		entry.From = Players
	case entry.Kind == KindSignal && entry.External:
		entry.From = Host
	}
}
