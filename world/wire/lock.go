package wire

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// LockFileName is the name of the file `world gen` writes the lock to.
const LockFileName = "world.lock"

// lockVersion is the version of the lock's text format. Version 3 is World Engine v3's: tables,
// vars, timers, outboxes, commands, inputs, events and snapshotters, with nested structs named by
// where they are held. Earlier versions are not read.
const lockVersion = 3

// Protobuf's limits on field numbers: the largest one, and a range the implementation reserves.
const (
	maxFieldNumber      = 1<<29 - 1
	firstReservedNumber = 19000
	lastReservedNumber  = 19999
)

// ErrLockSyntax reports text that is not a world.lock.
var ErrLockSyntax = errors.New("wire: malformed world.lock")

const lockHeader = `# world.lock pins this shard's wire schema: the type ID of every registered type and the
# number of every field. Neither is ever reused. ` + "`world gen`" + ` writes this file: commit it and
# review its diffs, but do not edit it by hand.
#
# The revision lines at the end are its history, one for each run of ` + "`world gen`" + ` that changed it:
# an ID chained over the revision before, the protocol epoch and the schema hash. Never merge two
# locks: on a conflict here, take the lock of the branch you merge into and run ` + "`world gen`" + ` again.
`

// Retired is a type ID a lock has retired: the type was removed or changed kind.
type Retired struct {
	ID uint32
	// Name is the wire name the type had.
	Name string
}

// Lock is a parsed world.lock: a schema whose types and fields are numbered.
type Lock struct {
	// Epoch is the protocol epoch. It starts at 1 and goes up by one with every breaking change
	// that is not Private, see [RaisesEpoch]. A client generated from another epoch is refused.
	Epoch uint32
	// Types are sorted by wire name, and their fields by number.
	Types []Type
	// Retired lists the type IDs that are no longer in use, in ascending order.
	Retired []Retired

	// history is every revision of the lock, oldest first, ending at this one: see [Revision].
	// Only ParseLock and Update set it, so that a lock's history always leads to what it pins.
	history []Revision
}

// Type returns the type with the given wire name.
func (l *Lock) Type(name string) (*Type, bool) {
	return findType(l.Types, name)
}

// Schema returns the lock's types as a schema.
func (l *Lock) Schema() Schema {
	return Schema{Types: l.Types}
}

// Hash returns the schema hash: the SHA-256 of everything the lock pins, which is its canonical
// text without the comment at the top and without its history. Two locks with the same hash pin
// the same schema, however each was reached; [Lock.Revision] tells how.
func (l *Lock) Hash() [sha256.Size]byte {
	var b strings.Builder

	l.format(&b)

	return sha256.Sum256([]byte(b.String()))
}

// Format returns the lock's canonical text, which is what `world gen` writes to world.lock.
func (l *Lock) Format() []byte {
	var b strings.Builder

	b.WriteString(lockHeader)
	l.format(&b)
	l.formatHistory(&b)

	return []byte(b.String())
}

// format writes what the lock pins: everything but the comment at the top of the file and the
// history at its end.
func (l *Lock) format(b *strings.Builder) {
	fmt.Fprintf(b, "version %d\nepoch %d\n", lockVersion, l.Epoch)

	for i := range l.Types {
		b.WriteByte('\n')
		formatType(b, &l.Types[i])
	}

	if len(l.Retired) > 0 {
		b.WriteByte('\n')
	}

	for _, r := range l.Retired {
		fmt.Fprintf(b, "retired %d %s\n", r.ID, r.Name)
	}
}

func formatType(b *strings.Builder, t *Type) {
	if t.Visibility != VisibilityPrivate {
		fmt.Fprintf(b, "%s ", t.Visibility)
	}

	if t.Kind.Registered() {
		fmt.Fprintf(b, "%s %s = %d {\n", t.Kind, t.Name, t.ID)
	} else {
		fmt.Fprintf(b, "%s %s {\n", t.Kind, t.Name)
	}

	// Fields and retired numbers together, in number order.
	fields, reserved := t.Fields, t.Reserved
	for len(fields) > 0 || len(reserved) > 0 {
		if len(reserved) == 0 || (len(fields) > 0 && fields[0].Number < reserved[0].Number) {
			fmt.Fprintf(b, "  %s %s = %d\n", fields[0].Name, fields[0].Type, fields[0].Number)
			fields = fields[1:]

			continue
		}

		fmt.Fprintf(b, "  reserved %d %s\n", reserved[0].Number, reserved[0].Name)
		reserved = reserved[1:]
	}

	b.WriteString("}\n")
}

// ParseLock parses the text of a world.lock.
//
// Its revision lines must lead to what it pins: each ID chained over the one before it and its
// schema hash, the last with the lock's own schema hash and epoch. Otherwise it was edited by
// hand or merged, and ParseLock returns an error wrapping ErrLockHistory. A lock with no revision
// lines is read as the first revision of a new history.
func ParseLock(text string) (*Lock, error) {
	p := &lockParser{lock: &Lock{}}

	for n, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		if err := p.line(strings.Fields(line)); err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrLockSyntax, n+1, err)
		}
	}

	switch {
	case p.open != nil:
		return nil, fmt.Errorf("%w: %s is not closed", ErrLockSyntax, p.open.Name)
	case p.version != lockVersion:
		return nil, fmt.Errorf("%w: version %d is not supported (this build reads version %d)",
			ErrLockSyntax, p.version, lockVersion)
	case p.lock.Epoch == 0:
		return nil, fmt.Errorf("%w: no epoch", ErrLockSyntax)
	}

	if err := p.lock.validate(); err != nil {
		return nil, err
	}

	p.lock.sort()

	// A lock with no revision lines has not been through `world gen` since it was written, or its
	// history was deleted on purpose: it starts a new one. A released lock is not among its
	// ancestors then, which [Lock.CheckLineage] refuses.
	if len(p.lock.history) == 0 {
		p.lock.history = []Revision{p.lock.root()}
	}

	if err := p.lock.checkHistory(); err != nil {
		return nil, err
	}

	return p.lock, nil
}

type lockParser struct {
	lock    *Lock
	version uint64
	// open is the type whose block is being read.
	open *Type
}

func (p *lockParser) line(words []string) error {
	if p.open != nil {
		return p.blockLine(words)
	}

	switch {
	case len(words) == 2 && words[0] == "version":
		v, err := strconv.ParseUint(words[1], 10, 32)
		p.version = v

		return err
	case len(words) == 2 && words[0] == "epoch":
		v, err := parseNumber(words[1])
		p.lock.Epoch = v

		return err
	case words[0] == "revision":
		r, err := parseRevision(words[1:])
		p.lock.history = append(p.lock.history, r)

		return err
	case len(words) == 3 && words[0] == "retired":
		id, err := parseNumber(words[1])
		if err != nil {
			return err
		}

		if !validWireName(words[2]) {
			return fmt.Errorf("%q is not a wire name", words[2])
		}

		p.lock.Retired = append(p.lock.Retired, Retired{ID: id, Name: words[2]})

		return nil
	}

	return p.openType(words)
}

// openType reads "<kind> <name> = <id> {" or "struct <name> {". A table or var that clients
// receive has its visibility before the kind: "public table <name> = <id> {".
func (p *lockParser) openType(words []string) error {
	line := strings.Join(words, " ")

	visibility, marked := parseVisibility(words[0])
	if marked {
		words = words[1:]
	}

	if len(words) < 3 || words[len(words)-1] != "{" {
		return fmt.Errorf("cannot read %q", line)
	}

	kind, ok := parseKind(words[0])
	if !ok {
		return fmt.Errorf("%q is not a kind of type", words[0])
	}

	if marked && !kind.HasVisibility() {
		return fmt.Errorf("a %s has no visibility: %q", kind, line)
	}

	if !validWireName(words[1]) {
		return fmt.Errorf("%q is not a wire name", words[1])
	}

	t := Type{Name: words[1], Kind: kind, Visibility: visibility}

	switch {
	case !kind.Registered() && len(words) == 3:
	case kind.Registered() && len(words) == 5 && words[2] == "=":
		id, err := parseNumber(words[3])
		if err != nil {
			return err
		}

		t.ID = id
	default:
		return fmt.Errorf("cannot read %q", line)
	}

	p.lock.Types = append(p.lock.Types, t)
	p.open = &p.lock.Types[len(p.lock.Types)-1]

	return nil
}

// blockLine reads "<Name> <type> = <number>", "reserved <number> <Name>" or "}".
func (p *lockParser) blockLine(words []string) error {
	switch {
	case len(words) == 1 && words[0] == "}":
		p.open = nil
		return nil
	case len(words) == 3 && words[0] == "reserved":
		n, err := parseNumber(words[1])
		if err != nil {
			return err
		}

		if !validIdent(words[2]) {
			return fmt.Errorf("%q is not a field name", words[2])
		}

		p.open.Reserved = append(p.open.Reserved, Reserved{Number: n, Name: words[2]})

		return nil
	case len(words) == 4 && words[2] == "=":
		ref, err := ParseTypeRef(words[1])
		if err != nil {
			return err
		}

		n, err := parseNumber(words[3])
		if err != nil {
			return err
		}

		if !validIdent(words[0]) {
			return fmt.Errorf("%q is not a field name", words[0])
		}

		p.open.Fields = append(p.open.Fields, Field{Name: words[0], Number: n, Type: ref})

		return nil
	}

	return fmt.Errorf("cannot read %q", strings.Join(words, " "))
}

// parseNumber parses a positive decimal number with no sign and no leading zero.
func parseNumber(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil || v == 0 || s[0] == '0' || s[0] == '+' {
		return 0, fmt.Errorf("%q is not a positive number", s)
	}

	return uint32(v), nil
}

// validate checks what makes a lock usable: names and numbers are unique and in range, and every
// struct a field names is in the lock.
func (l *Lock) validate() error {
	names := make(map[string]struct{}, len(l.Types))
	ids := make(map[uint32]string, len(l.Types)+len(l.Retired))

	claimID := func(id uint32, name string) error {
		if other, taken := ids[id]; taken {
			return fmt.Errorf("%w: type ID %d is used by both %s and %s", ErrLockSyntax, id, other, name)
		}

		ids[id] = name

		return nil
	}

	for i := range l.Types {
		t := &l.Types[i]

		if _, dup := names[t.Name]; dup {
			return fmt.Errorf("%w: %s appears twice", ErrLockSyntax, t.Name)
		}

		names[t.Name] = struct{}{}

		if t.Kind.Registered() {
			if err := claimID(t.ID, t.Name); err != nil {
				return err
			}
		}

		if t.Kind == KindSnapshotter && (len(t.Fields) > 0 || len(t.Reserved) > 0) {
			return fmt.Errorf("%w: snapshotter %s has fields", ErrLockSyntax, t.Name)
		}

		if err := validateFields(t); err != nil {
			return err
		}
	}

	for _, r := range l.Retired {
		if err := claimID(r.ID, r.Name+" (retired)"); err != nil {
			return err
		}
	}

	return l.validateRefs(names)
}

func validateFields(t *Type) error {
	numbers := make(map[uint32]string, len(t.Fields)+len(t.Reserved))
	fieldNames := make(map[string]struct{}, len(t.Fields))

	claim := func(n uint32, name string) error {
		if !validFieldNumber(n) {
			return fmt.Errorf("%w: %s.%s: %d is not a usable field number", ErrLockSyntax, t.Name, name, n)
		}

		if other, taken := numbers[n]; taken {
			return fmt.Errorf("%w: %s uses field number %d for both %s and %s", ErrLockSyntax, t.Name, n, other, name)
		}

		numbers[n] = name

		return nil
	}

	for _, f := range t.Fields {
		if _, dup := fieldNames[f.Name]; dup {
			return fmt.Errorf("%w: %s has two fields named %s", ErrLockSyntax, t.Name, f.Name)
		}

		fieldNames[f.Name] = struct{}{}

		if err := claim(f.Number, f.Name); err != nil {
			return err
		}
	}

	for _, r := range t.Reserved {
		if err := claim(r.Number, r.Name+" (reserved)"); err != nil {
			return err
		}
	}

	return nil
}

func validFieldNumber(n uint32) bool {
	return n >= 1 && n <= maxFieldNumber && (n < firstReservedNumber || n > lastReservedNumber)
}

func (l *Lock) validateRefs(names map[string]struct{}) error {
	for i := range l.Types {
		t := &l.Types[i]

		for _, f := range t.Fields {
			for _, name := range f.Type.StructNames(nil) {
				if _, ok := names[name]; !ok {
					return fmt.Errorf(
						"%w: %s.%s names %s, which is not in the lock",
						ErrLockSyntax,
						t.Name,
						f.Name,
						name,
					)
				}
			}
		}
	}

	return nil
}

// StructNames appends the wire name of every struct r mentions to dst.
func (r TypeRef) StructNames(dst []string) []string {
	if r.Kind == RefStruct {
		dst = append(dst, r.Name)
	}

	if r.Key != nil {
		dst = r.Key.StructNames(dst)
	}

	if r.Elem != nil {
		dst = r.Elem.StructNames(dst)
	}

	return dst
}
