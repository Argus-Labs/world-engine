package world

import (
	"log/slog"
	"reflect"
	"time"
)

// Options configures a [World]. The zero value uses the default tick rate and genesis time.
type Options struct {
	// TickRate is fixed ticks per second, at most MaxTickRate. Zero means DefaultTickRate.
	TickRate int
	// Genesis is the simulated time of tick 0, for [Context.SimTime]. Zero means the Unix epoch.
	Genesis time.Time
	// Log receives what game code writes through [Context.Log]. Nil discards it.
	Log slog.Handler
	// Observer is told when each tick, each phase and each commit begins and ends, so that the
	// host can time them. Nil means no one is told, at no cost.
	Observer Observer
	// Outbox bounds what the world may post durably to each destination: see [OutboxLimits]. The
	// zero value bounds nothing.
	Outbox OutboxLimits
	// Codecs encode and decode values of registered types, by Go type. A host binds the generated
	// wire codecs here (or later with [World.BindCodecs]). A registered type without one uses a
	// reflective codec private to the world, which is enough for tests but is not the wire format.
	Codecs map[reflect.Type]Codec
}

// Option configures a registration. Each option applies to some kinds of registration only;
// [New] rejects repeated options and options that do not apply.
type Option interface {
	option()
}

// unknownLabel is what a String method returns for a value it does not know.
const unknownLabel = "unknown"

// Visibility says which clients receive a table's or var's state. A var is Private or Public: it
// has no owner, and New rejects Owner on one.
type Visibility uint8

func (Visibility) option() {}

// Visibility options.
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
		return unknownLabel
	}
}

// Senders is a set of sender kinds, for [From].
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

// From sets which kinds of sender may send a command or an input. A command accepts Players by
// default and an input accepts Host. A tick refuses an input from any other kind of sender with
// [CodeForbidden]. Combine kinds with | in a single From call.
func From(senders Senders) Option {
	return fromOption{senders: senders}
}

type flagOption uint8

func (flagOption) option() {}

// PerWorld keeps a var, a timer store or a snapshotter across a reset of the run. By default
// [Context.Reset] clears them. Tables never survive a reset, since every entity is destroyed, and
// outboxes always do.
const PerWorld flagOption = 1

// applyOptions folds opts into entry, rejecting any option that does not apply to entry.Kind or
// is repeated.
func applyOptions(entry *SchemaEntry, opts []Option) error {
	var visibility, from, perWorld bool

	for _, opt := range opts {
		ok := false

		switch o := opt.(type) {
		case Visibility:
			ok = !visibility && (entry.Kind == KindTable && o <= Owner || entry.Kind == KindVar && o <= Public)
			visibility = true
			entry.Visibility = o
		case fromOption:
			ok = !from && o.senders != 0 && o.senders&^(Players|Shards|Host) == 0 &&
				(entry.Kind == KindCommand || entry.Kind == KindInput)
			from = true
			entry.Senders = o.senders
		case flagOption:
			ok = !perWorld && o == PerWorld && (entry.Kind == KindVar || entry.Kind == KindTimers)
			perWorld = true
			entry.PerWorld = true
		}

		if !ok {
			return errorf(ErrInvalidOption, "%T(%v) on %s %s", opt, opt, entry.Kind, entry.Name)
		}
	}

	if !from {
		switch entry.Kind {
		case KindCommand:
			entry.Senders = Players
		case KindInput:
			entry.Senders = Host
		case KindTable, KindVar, KindTimers, KindOutbox, KindEvent:
		}
	}

	if entry.Kind == KindOutbox {
		entry.PerWorld = true
	}

	return nil
}
