package wire

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// Change says what kind of difference a Finding reports.
type Change string

// Kinds of difference between a schema and a lock.
const (
	TypeAdded    Change = "type added"
	TypeRemoved  Change = "type removed"
	TypeRenamed  Change = "type renamed"
	KindChanged  Change = "kind changed"
	FieldAdded   Change = "field added"
	FieldRemoved Change = "field removed"
	FieldRenamed Change = "field renamed"
	FieldRetyped Change = "field retyped"
	// FieldWidened reports an integer field, or integers in a field's list, array or map, made
	// wider within their kind: int8 to int16, uint16 to uint32. Every value already written fits,
	// and the field keeps its number.
	FieldWidened Change = "field widened"
	// VisibilityChanged reports a component or singleton whose visibility changed. Was and Now
	// are "public", "owner" or "private".
	VisibilityChanged Change = "visibility changed"
	// RenameUnmatched reports a rename note that names nothing in the lock, or that would give
	// two things one name. The note is ignored. It is not breaking in itself: if the thing it
	// meant to cover is in the lock under another name, that shows up as a removal.
	RenameUnmatched Change = "rename does not apply"
)

// Finding is one difference between a schema and a lock.
type Finding struct {
	Change Change
	// Type is the wire name of the type the finding is about, as the schema names it.
	Type string
	// Field is the field the finding is about, as the schema names it. It is empty for a finding
	// about a whole type.
	Field string
	// Was and Now are the old and new name, type or kind, where the change has them.
	Was string
	Now string
	// Breaking is set when data written under the lock cannot be read under the schema, or the
	// other way round, and when clients stop receiving a type. A breaking change raises the
	// protocol epoch unless it is Private; see [RaisesEpoch].
	Breaking bool
	// Private is set when no client receives the type, under the lock and under the schema: it
	// is a private component or singleton, or a struct that only those hold. No client's code
	// depends on a private type, so a breaking change to one loses data the server stored under
	// the lock but leaves the protocol epoch where it was.
	Private bool
}

// String describes the finding in one line.
func (f Finding) String() string {
	subject := f.Type
	if f.Field != "" {
		subject += "." + f.Field
	}

	var detail string

	switch {
	case f.Change == RenameUnmatched:
		subject, detail = f.Was, " -> "+f.Now
	case f.Was != "" && f.Now != "":
		detail = fmt.Sprintf(" (%s -> %s)", f.Was, f.Now)
	case f.Was != "":
		detail = fmt.Sprintf(" (was %s)", f.Was)
	case f.Now != "":
		detail = fmt.Sprintf(" (%s)", f.Now)
	}

	severity := "compatible"

	switch {
	case f.Breaking && f.Private:
		severity = "BREAKING (private)"
	case f.Breaking:
		severity = "BREAKING"
	}

	return fmt.Sprintf("%s: %s: %s%s", severity, f.Change, subject, detail)
}

// Breaking reports whether any finding is breaking.
func Breaking(findings []Finding) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool { return f.Breaking })
}

// RaisesEpoch reports whether the findings raise the protocol epoch: whether any of them is
// breaking and not Private, so that a client generated from the lock would misread the shard.
func RaisesEpoch(findings []Finding) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool { return f.Breaking && !f.Private })
}

// Rename is a note that something in the lock has a new name in the Go code. Without it a rename
// looks like a removal and an addition, which is breaking; with it the type keeps its ID, or the
// field its number, and nothing on the wire changes.
type Rename struct {
	// From is what the lock calls it: a type's wire name such as "combat.Health", or a field as
	// "combat.Health.HP".
	From string
	// To is the new wire name of the type, or the new name of the field.
	To string
}

// Check classifies every difference between the schema of the Go code and a lock.
//
// Compatible: a type added, a field added, fields reordered (which is no difference at all:
// numbers are pinned), a rename covered by a note, a struct that nothing holds any more, an
// integer made wider within its kind (int8 to int16 or int32, uint8 to uint16 or uint32, in a
// field or in a field's list, array or map; a list or array of uint8 is bytes, another kind).
//
// Breaking: a registered type removed or changed to another kind, a field removed, a field
// retyped. A rename with no note is a removal and an addition. An integer made narrower is
// retyped, although every integer of 32 bits or fewer travels as a sint32 or uint32: a decoder
// refuses a value its Go type cannot hold. So is one that changes sign or becomes 64 bits wide,
// which travels as another protobuf type.
//
// For data written before the change, a widened integer is as safe as an added field: every
// value fits, so the field keeps its number and a snapshot from before loads with its values.
// Like any change to the lock it changes the schema hash, and the shard's digest hashes each
// integer at its Go width, so a snapshot written before is migrated rather than verified. The
// other way round it is not as safe: a build from before the change refuses a value too wide for
// it, where it would skip an unknown field, and the epoch does not keep that build out.
//
// Visibility: a component or singleton made private is breaking, since clients stop receiving it.
// One made public or owner-only is compatible: clients gain a type they did not know. A change
// between public and owner-only is compatible too: it changes which clients receive the type,
// not how it is encoded.
//
// A finding about a type no client receives, before or after the change, is Private: a breaking
// one loses data the server stored under the lock, and needs the same care, but does not raise
// the protocol epoch.
//
// A nil lock is an empty one, so everything is an addition.
func Check(schema Schema, lock *Lock, renames ...Rename) []Finding {
	base, findings := renamed(lock, renames)

	return append(findings, diff(schema, base)...)
}

// renamed returns a copy of the lock with the rename notes applied, and a finding per note.
func renamed(lock *Lock, renames []Rename) (*Lock, []Finding) {
	base := &Lock{Epoch: 1}

	if lock != nil {
		base.Epoch = lock.Epoch
		base.Retired = slices.Clone(lock.Retired)
		base.Types = slices.Clone(lock.Types)
		base.history = slices.Clone(lock.history)

		for i := range base.Types {
			base.Types[i].Fields = slices.Clone(base.Types[i].Fields)
			base.Types[i].Reserved = slices.Clone(base.Types[i].Reserved)
		}
	}

	findings := make([]Finding, 0, len(renames))
	for _, note := range renames {
		findings = append(findings, base.rename(note))
	}

	return base, findings
}

// rename applies one note to the lock in place.
func (l *Lock) rename(note Rename) Finding {
	unmatched := Finding{Change: RenameUnmatched, Was: note.From, Now: note.To}

	if t, ok := l.Type(note.From); ok {
		if _, taken := l.Type(note.To); taken || !validWireName(note.To) {
			return unmatched
		}

		t.Name = note.To

		for i := range l.Types {
			for j := range l.Types[i].Fields {
				f := &l.Types[i].Fields[j]
				f.Type = renameRef(f.Type, note.From, note.To)
			}
		}

		return Finding{Change: TypeRenamed, Type: note.To, Was: note.From, Now: note.To}
	}

	typeName, fieldName := SplitName(note.From)
	// The new name may be written bare or as "<type>.<Field>".
	_, to := SplitName(note.To)

	t, ok := l.Type(typeName)
	if !ok || !validIdent(to) {
		return unmatched
	}

	f, ok := t.Field(fieldName)
	if _, taken := t.Field(to); !ok || taken {
		return unmatched
	}

	f.Name = to

	return Finding{Change: FieldRenamed, Type: typeName, Field: to, Was: fieldName, Now: to}
}

// renameRef returns r with every mention of the struct from replaced by to.
func renameRef(r TypeRef, from, to string) TypeRef {
	if r.Kind == RefStruct && r.Name == from {
		r.Name = to
	}

	if r.Key != nil {
		key := renameRef(*r.Key, from, to)
		r.Key = &key
	}

	if r.Elem != nil {
		elem := renameRef(*r.Elem, from, to)
		r.Elem = &elem
	}

	return r
}

// diff lists the differences between a schema and a lock, by type name and then by field.
func diff(schema Schema, lock *Lock) []Finding {
	findings := diffTypes(schema, lock)

	// A type is private when neither the schema nor the lock lets a client receive it.
	inSchema, inLock := clientTypes(schema.Types), clientTypes(lock.Types)

	for i := range findings {
		_, schemaClient := inSchema[findings[i].Type]
		_, lockClient := inLock[findings[i].Type]
		findings[i].Private = !schemaClient && !lockClient
	}

	return findings
}

func diffTypes(schema Schema, lock *Lock) []Finding {
	var findings []Finding

	seen := make(map[string]struct{}, len(schema.Types))

	for i := range schema.Types {
		st := &schema.Types[i]
		seen[st.Name] = struct{}{}

		lt, ok := lock.Type(st.Name)
		if !ok {
			findings = append(findings, Finding{Change: TypeAdded, Type: st.Name, Now: string(st.Kind)})
			continue
		}

		findings = append(findings, diffType(st, lt)...)
	}

	for i := range lock.Types {
		lt := &lock.Types[i]
		if _, ok := seen[lt.Name]; !ok {
			// A struct goes when the last field holding it goes, and that field is reported.
			findings = append(findings, Finding{
				Change: TypeRemoved, Type: lt.Name, Was: string(lt.Kind), Breaking: lt.Kind.Registered(),
			})
		}
	}

	return findings
}

func diffType(st, lt *Type) []Finding {
	var findings []Finding

	if st.Kind != lt.Kind {
		// A struct that becomes a registered type only gains a type ID.
		findings = append(findings, Finding{
			Change: KindChanged, Type: st.Name, Was: string(lt.Kind), Now: string(st.Kind),
			Breaking: lt.Kind.Registered(),
		})
	}

	if st.Kind.HasVisibility() && lt.Kind.HasVisibility() && st.Visibility != lt.Visibility {
		findings = append(findings, Finding{
			Change: VisibilityChanged, Type: st.Name, Was: lt.Visibility.String(), Now: st.Visibility.String(),
			Breaking: st.Visibility == VisibilityPrivate,
		})
	}

	for _, sf := range st.Fields {
		lf, ok := lt.Field(sf.Name)

		switch {
		case !ok:
			findings = append(
				findings,
				Finding{Change: FieldAdded, Type: st.Name, Field: sf.Name, Now: sf.Type.String()},
			)
		case widened(lf.Type, sf.Type):
			findings = append(findings, Finding{
				Change: FieldWidened, Type: st.Name, Field: sf.Name, Was: lf.Type.String(), Now: sf.Type.String(),
			})
		case !lf.Type.Equal(sf.Type):
			findings = append(findings, Finding{
				Change: FieldRetyped, Type: st.Name, Field: sf.Name,
				Was: lf.Type.String(), Now: sf.Type.String(), Breaking: true,
			})
		}
	}

	for _, lf := range lt.Fields {
		if _, ok := st.Field(lf.Name); !ok {
			findings = append(findings, Finding{
				Change: FieldRemoved, Type: st.Name, Field: lf.Name, Was: lf.Type.String(), Breaking: true,
			})
		}
	}

	return findings
}

// NewLock returns the first lock of a schema: epoch 1, type IDs in wire-name order and field
// numbers in declaration order, all counted from 1.
func NewLock(schema Schema) *Lock {
	lock, _ := (*Lock)(nil).Update(schema)
	return lock
}

// Update returns the lock that pins schema, built from l, and the findings of Check. l may be nil,
// for a schema that has no lock yet.
//
// What is already pinned keeps its number. A new type takes the next type ID and a new field the
// next field number of its type. The number of a removed or retyped field is reserved, the ID of
// a removed type is retired, and neither is handed out again. A retyped field takes a new number,
// so data written with the old type is skipped and never misread. A widened field keeps its
// number, and its type in the lock becomes the wider one. If any finding raises the epoch
// (see [RaisesEpoch]) it goes up by one.
//
// The new lock's history is l's with one more revision, whose ID is chained over l's, when what
// the lock pins changed. With a nil l it starts a history of one revision.
func (l *Lock) Update(schema Schema, renames ...Rename) (*Lock, []Finding) {
	base, findings := renamed(l, renames)
	findings = append(findings, diff(schema, base)...)

	next := &Lock{Epoch: base.Epoch, Retired: base.Retired, Types: make([]Type, 0, len(schema.Types))}
	if RaisesEpoch(findings) {
		next.Epoch++
	}

	ids := idAllocator{last: base.maxID()}
	seen := make(map[string]struct{}, len(schema.Types))

	for i := range schema.Types {
		st := &schema.Types[i]
		seen[st.Name] = struct{}{}

		nt := Type{Name: st.Name, Kind: st.Kind, Visibility: st.Visibility}

		lt, ok := base.Type(st.Name)
		if ok {
			nt.ID, nt.Reserved = lt.ID, lt.Reserved
		} else {
			lt = &Type{}
		}

		if ok && lt.Kind != st.Kind {
			if lt.Kind.Registered() {
				next.Retired = append(next.Retired, Retired{ID: lt.ID, Name: lt.Name})
			}

			nt.ID = 0
		}

		if st.Kind.Registered() && nt.ID == 0 {
			nt.ID = ids.next()
		}

		pinFields(&nt, st, lt)
		next.Types = append(next.Types, nt)
	}

	for i := range base.Types {
		lt := &base.Types[i]
		if _, ok := seen[lt.Name]; !ok && lt.Kind.Registered() {
			next.Retired = append(next.Retired, Retired{ID: lt.ID, Name: lt.Name})
		}
	}

	next.sort()
	next.history = extendHistory(base.history, next)

	return next, findings
}

// pinFields numbers the fields of the schema type st into nt, given the type lt the lock holds.
func pinFields(nt *Type, st, lt *Type) {
	last := uint32(0)
	for _, f := range lt.Fields {
		last = max(last, f.Number)
	}

	for _, r := range lt.Reserved {
		last = max(last, r.Number)
	}

	kept := make(map[string]uint32, len(lt.Fields))

	for _, lf := range lt.Fields {
		if sf, ok := st.Field(lf.Name); ok && fitsIn(lf.Type, sf.Type) {
			kept[lf.Name] = lf.Number
			continue
		}

		nt.Reserved = append(nt.Reserved, Reserved{Number: lf.Number, Name: lf.Name})
	}

	nt.Fields = make([]Field, 0, len(st.Fields))

	for _, sf := range st.Fields {
		number, ok := kept[sf.Name]
		if !ok {
			last++
			if last == firstReservedNumber {
				last = lastReservedNumber + 1
			}

			number = last
		}

		nt.Fields = append(nt.Fields, Field{Name: sf.Name, Number: number, Type: sf.Type})
	}
}

type idAllocator struct {
	last uint32
}

func (a *idAllocator) next() uint32 {
	a.last++
	return a.last
}

// maxID returns the largest type ID the lock has ever handed out.
func (l *Lock) maxID() uint32 {
	last := uint32(0)
	for i := range l.Types {
		last = max(last, l.Types[i].ID)
	}

	for _, r := range l.Retired {
		last = max(last, r.ID)
	}

	return last
}

func (l *Lock) sort() {
	slices.SortFunc(l.Types, func(x, y Type) int { return strings.Compare(x.Name, y.Name) })
	slices.SortFunc(l.Retired, func(x, y Retired) int { return cmp.Compare(x.ID, y.ID) })

	for i := range l.Types {
		t := &l.Types[i]
		slices.SortFunc(t.Fields, func(x, y Field) int { return cmp.Compare(x.Number, y.Number) })
		slices.SortFunc(t.Reserved, func(x, y Reserved) int { return cmp.Compare(x.Number, y.Number) })
	}
}
