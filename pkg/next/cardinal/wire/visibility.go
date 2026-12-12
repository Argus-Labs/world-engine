package wire

// Visibility says which clients receive the state of a component table or a singleton, as
// cardinal.Visibility does. Types of other kinds have none: their Visibility is zero.
type Visibility uint8

// Visibilities, in the order of cardinal.Visibility.
const (
	// VisibilityPrivate is server only: no client receives the type. It is the core's default,
	// and a lock does not spell it.
	VisibilityPrivate Visibility = iota
	// VisibilityPublic sends the type to the clients who can see the entity.
	VisibilityPublic
	// VisibilityOwner sends the type to the entity's owner only.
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

// parseVisibility reads the mark a lock writes before a component or singleton that clients
// receive.
func parseVisibility(s string) (Visibility, bool) {
	for _, v := range [...]Visibility{VisibilityPublic, VisibilityOwner} {
		if v.String() == s {
			return v, true
		}
	}

	return VisibilityPrivate, false
}

// HasVisibility reports whether types of this kind have a visibility: components and singletons.
func (k Kind) HasVisibility() bool {
	return k == KindComponent || k == KindSingleton
}

// private reports whether no client receives values of the registered type t itself.
func (t *Type) private() bool {
	return t.Kind.HasVisibility() && t.Visibility == VisibilityPrivate
}

// clientTypes returns the names of the types a client may receive: every registered type but the
// private components and singletons, and every struct one of those holds, directly or not. The
// others are private: no client's code depends on them.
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
			for _, held := range structNames(f.Type, nil) {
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

// WithoutPrivate returns the part of the lock that clients receive: the lock without its private
// components and singletons, and without the structs that only those hold. A client's code is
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
