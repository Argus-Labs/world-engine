package wire

// Visibility says which clients receive the state of a table or var, as world.Visibility does.
// Types of other kinds have none: their Visibility is zero.
type Visibility uint8

// Visibilities, in the order of world.Visibility.
const (
	// VisibilityPrivate is server only: no client receives the type. It is the core's default,
	// and a lock does not spell it.
	VisibilityPrivate Visibility = iota
	// VisibilityPublic sends the type to every client.
	VisibilityPublic
	// VisibilityOwner sends a table's rows to the owner of each row's entity only.
	VisibilityOwner
)

// String returns the visibility as a lock spells it before a type's kind: "public" or "owner".
// A private type has no mark in a lock; its visibility is spelled "private" here.
func (v Visibility) String() string {
	switch v {
	case VisibilityPrivate:
		return "private"
	case VisibilityPublic:
		return "public"
	case VisibilityOwner:
		return "owner"
	}

	return "invalid"
}

// parseVisibility reads the mark a lock writes before a table or var that clients receive.
func parseVisibility(s string) (Visibility, bool) {
	for _, v := range [...]Visibility{VisibilityPublic, VisibilityOwner} {
		if v.String() == s {
			return v, true
		}
	}

	return VisibilityPrivate, false
}

// HasVisibility reports whether types of this kind have a visibility: tables and vars.
func (k Kind) HasVisibility() bool {
	return k == KindTable || k == KindVar
}

// private reports whether no client receives or sends values of the registered type t itself:
// a private table or var, a timer or outbox message, an input, which hosts and shards send, and
// a snapshot section.
func (t *Type) private() bool {
	switch t.Kind {
	case KindTable, KindVar:
		return t.Visibility == VisibilityPrivate
	case KindTimers, KindOutbox, KindInput, KindSnapshotter:
		return true
	case KindCommand, KindEvent, KindStruct:
	}

	return false
}

// clientTypes returns the names of the types a client may receive or send: the public and owner
// tables and vars, commands and events, and every struct one of those holds, directly or not.
// The others are private: no client's code depends on them.
func clientTypes(types []Type) map[string]struct{} {
	byName := make(map[string]*Type, len(types))
	for i := range types {
		byName[types[i].Name] = &types[i]
	}

	reached := make(map[string]struct{}, len(types))

	var reach func(name string)

	reach = func(name string) {
		if _, done := reached[name]; done {
			return
		}

		reached[name] = struct{}{}

		t, ok := byName[name]
		if !ok {
			return
		}

		for _, f := range t.Fields {
			for _, held := range f.Type.StructNames(nil) {
				reach(held)
			}
		}
	}

	for i := range types {
		if t := &types[i]; t.Kind.Registered() && !t.private() {
			reach(t.Name)
		}
	}

	return reached
}

// WithoutPrivate returns the part of the lock that clients use: the lock without its private
// types (see clientTypes) and without the structs that only those hold. A client's code is
// generated from it. The result shares its types' fields with l, and has l's history: a client
// generated from it identifies itself by l's schema hash and revision, not by those of the part.
func (l *Lock) WithoutPrivate() *Lock {
	client := clientTypes(l.Types)
	out := &Lock{Epoch: l.Epoch, Retired: l.Retired, Types: make([]Type, 0, len(client)), history: l.revisions()}

	for i := range l.Types {
		if _, ok := client[l.Types[i].Name]; ok {
			out.Types = append(out.Types, l.Types[i])
		}
	}

	return out
}
