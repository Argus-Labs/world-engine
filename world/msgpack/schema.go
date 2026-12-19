package msgpack

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"

	json "github.com/goccy/go-json"
)

const kindStruct = "struct"

// Kind identifies the role of a registered wire type.
type Kind string

const (
	// KindSyncMap is a public replicated keyed map.
	KindSyncMap Kind = "sync_map"
	// KindSyncVar is a public replicated singleton.
	KindSyncVar Kind = "sync_var"
	// KindSyncPlayer is a private per-player replicated value.
	KindSyncPlayer Kind = "sync_player"
	// KindCommand is a client-sent command.
	KindCommand Kind = "command"
	// KindEvent is a server-emitted ordered event.
	KindEvent Kind = "event"
	// KindInput is a host/platform-only input (excluded from client schema hash).
	KindInput Kind = "input"
)

// ClientFacing reports whether clients encode or decode this kind on the wire.
func (k Kind) ClientFacing() bool {
	return k != KindInput
}

// TypeID derives the deterministic non-zero uint32 wire identifier from an explicit wire name.
func TypeID(wireName string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(wireName))

	id := h.Sum32()
	if id == 0 {
		return 1
	}

	return id
}

// TypeRef describes a MessagePack-encodable type in schema.json.
type TypeRef struct {
	// Kind is one of: bool, i8..i64, u8..u64, id, f32, f64, string, bytes, slice, array, map, struct.
	Kind   string   `json:"kind"`
	Name   string   `json:"name,omitempty"`   // struct name (top-level wire name or nested struct name)
	Elem   *TypeRef `json:"elem,omitempty"`   // slice/array element or map value
	Key    *TypeRef `json:"key,omitempty"`    // map key
	Length int      `json:"length,omitempty"` // fixed array length
}

// FieldDef describes one positional field of a struct in schema.json.
type FieldDef struct {
	Name string  `json:"name"`
	Type TypeRef `json:"type"`
}

// NestedDef describes an unregistered struct referenced by one or more registered wire types.
type NestedDef struct {
	Name   string     `json:"name"`
	Fields []FieldDef `json:"fields"`
}

// TypeDef describes one registered wire type in schema.json.
type TypeDef struct {
	Name      string     `json:"name"`
	TypeID    uint32     `json:"typeId"`
	Kind      Kind       `json:"kind"`
	KeyType   *TypeRef   `json:"keyType,omitempty"` // set only for KindSyncMap
	ValueType TypeRef    `json:"valueType"`         // row/var/command/event payload type
	Fields    []FieldDef `json:"fields,omitempty"`  // populated when ValueType.Kind == "struct"
}

// Schema is the canonical schema.json representation for a World Slim v4 shard.
type Schema struct {
	ProtocolVersion uint32      `json:"protocolVersion"`
	SchemaHash      string      `json:"schemaHash"`
	SchemaRevision  uint64      `json:"schemaRevision"`
	AcceptedHashes  []string    `json:"acceptedHashes"`
	ReleasedHashes  []string    `json:"releasedHashes,omitempty"`
	Types           []TypeDef   `json:"types"`
	Nested          []NestedDef `json:"nested,omitempty"`
}

// Registration describes a single registered type passed to [BuildSchema].
type Registration struct {
	Name      string
	Kind      Kind
	KeyType   reflect.Type // non-nil only for KindSyncMap
	ValueType reflect.Type
}

// SchemaOptions configures [BuildSchema].
type SchemaOptions struct {
	IDType          reflect.Type
	NestedOverrides map[reflect.Type]string
}

// BuildSchema builds a deterministic [Schema] from registrations, checking for name, nested-name,
// and TypeID collisions. Only client-facing registrations enter [Schema.Types] and [Schema.SchemaHash].
func BuildSchema(regs []Registration, opts SchemaOptions) (*Schema, error) {
	b := &schemaBuilder{
		idType:          opts.IDType,
		nestedOverrides: opts.NestedOverrides,
		seenNames:       make(map[string]bool),
		seenIDs:         make(map[uint32]string),
		nestedByType:    make(map[reflect.Type]string),
		nestedByName:    make(map[string]reflect.Type),
		nestedDefs:      make(map[string]NestedDef),
	}

	types := make([]TypeDef, 0, len(regs))

	for _, reg := range regs {
		if !reg.Kind.ClientFacing() {
			continue
		}

		td, err := b.buildType(reg)
		if err != nil {
			return nil, err
		}

		types = append(types, td)
	}

	slices.SortFunc(types, func(a, b TypeDef) int { return cmp.Compare(a.Name, b.Name) })

	nested := make([]NestedDef, 0, len(b.nestedDefs))
	for _, nd := range b.nestedDefs {
		nested = append(nested, nd)
	}

	slices.SortFunc(nested, func(a, b NestedDef) int { return cmp.Compare(a.Name, b.Name) })

	s := &Schema{
		ProtocolVersion: ProtocolVersion,
		SchemaRevision:  1,
		AcceptedHashes:  []string{},
		Types:           types,
		Nested:          nested,
	}

	hash, err := computeSchemaHash(s)
	if err != nil {
		return nil, err
	}

	s.SchemaHash = hash

	return s, nil
}

// ParseSchema parses JSON bytes into a [Schema] and validates its schema hash.
func ParseSchema(data []byte) (*Schema, error) {
	var s Schema
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("msgpack: parse schema: %w", err)
	}

	if s.AcceptedHashes == nil {
		s.AcceptedHashes = []string{}
	}

	return &s, nil
}

// MarshalJSONIndent returns pretty-printed deterministic JSON for schema.json.
func (s *Schema) MarshalJSONIndent() ([]byte, error) {
	out, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("msgpack: marshal schema: %w", err)
	}

	return append(out, '\n'), nil
}

// Accepts reports whether this schema recognizes clientHash (current hash or any accepted ancestor).
func (s *Schema) Accepts(clientHash string) bool {
	if clientHash == "" {
		return false
	}

	if clientHash == s.SchemaHash {
		return true
	}

	return slices.Contains(s.AcceptedHashes, clientHash) || slices.Contains(s.ReleasedHashes, clientHash)
}

// AllAcceptedHashes returns all hashes recognized alongside SchemaHash (both rolling dev
// AcceptedHashes and pinned ReleasedHashes), deduplicated and excluding SchemaHash itself.
func (s *Schema) AllAcceptedHashes() []string {
	out := make([]string, 0, len(s.AcceptedHashes)+len(s.ReleasedHashes))
	for _, h := range s.AcceptedHashes {
		if h != "" && h != s.SchemaHash && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}

	for _, h := range s.ReleasedHashes {
		if h != "" && h != s.SchemaHash && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}

	return out
}

// RecordRelease pins s.SchemaHash in s.ReleasedHashes so subsequent dev iterations never evict it.
// Returns true if s.ReleasedHashes was modified.
func RecordRelease(s *Schema) bool {
	if s == nil || s.SchemaHash == "" || slices.Contains(s.ReleasedHashes, s.SchemaHash) {
		return false
	}

	s.ReleasedHashes = append(s.ReleasedHashes, s.SchemaHash)

	return true
}

// CheckCompatibility compares next against prev (the checked-in schema.json) and returns an
// updated schema with SchemaRevision and AcceptedHashes maintained.
//
// Append-only changes (adding new types, adding new nested structs, or appending trailing fields
// to existing structs) are compatible. Removing, reordering, or changing the type of any existing
// field or type returns an error wrapping [ErrBreakingSchema] unless breaking is true, in which
// case AcceptedHashes is cleared and SchemaRevision increments.
func CheckCompatibility(prev, next *Schema, breaking bool) (*Schema, error) {
	out := *next
	out.Types = slices.Clone(next.Types)
	out.Nested = slices.Clone(next.Nested)

	if prev == nil {
		out.SchemaRevision = 1
		out.AcceptedHashes = []string{}
		out.ReleasedHashes = nil

		return &out, nil
	}

	if prev.SchemaHash == next.SchemaHash {
		out.SchemaRevision = prev.SchemaRevision
		out.AcceptedHashes = slices.Clone(prev.AcceptedHashes)
		out.ReleasedHashes = slices.Clone(prev.ReleasedHashes)

		return &out, nil
	}

	if err := checkAppendOnly(prev, next); err != nil {
		if !breaking {
			return nil, err
		}

		// Intentional breaking change resets accepted and released history.
		out.SchemaRevision = prev.SchemaRevision + 1
		out.AcceptedHashes = []string{}
		out.ReleasedHashes = nil

		return &out, nil
	}

	out.SchemaRevision = prev.SchemaRevision + 1
	out.ReleasedHashes = slices.Clone(prev.ReleasedHashes)

	accepted := slices.Clone(prev.AcceptedHashes)
	if !slices.Contains(accepted, prev.SchemaHash) && !slices.Contains(out.ReleasedHashes, prev.SchemaHash) {
		accepted = append(accepted, prev.SchemaHash)
	}

	if len(accepted) > MaxAcceptedHashes {
		accepted = accepted[len(accepted)-MaxAcceptedHashes:]
	}

	out.AcceptedHashes = accepted

	return &out, nil
}

type schemaBuilder struct {
	idType          reflect.Type
	nestedOverrides map[reflect.Type]string
	seenNames       map[string]bool
	seenIDs         map[uint32]string
	nestedByType    map[reflect.Type]string
	nestedByName    map[string]reflect.Type
	nestedDefs      map[string]NestedDef
}

func (b *schemaBuilder) buildType(reg Registration) (TypeDef, error) {
	if reg.Name == "" {
		return TypeDef{}, fmt.Errorf("%w: empty wire name", ErrUnsupportedType)
	}

	if b.seenNames[reg.Name] {
		return TypeDef{}, fmt.Errorf("%w: %s", ErrDuplicateName, reg.Name)
	}

	b.seenNames[reg.Name] = true

	tid := TypeID(reg.Name)
	if prev, exists := b.seenIDs[tid]; exists {
		return TypeDef{}, fmt.Errorf("%w: %q and %q both hash to %#x", ErrTypeIDCollision, prev, reg.Name, tid)
	}

	b.seenIDs[tid] = reg.Name

	td := TypeDef{
		Name:   reg.Name,
		TypeID: tid,
		Kind:   reg.Kind,
	}

	if reg.Kind == KindSyncMap {
		if reg.KeyType == nil || !isSyncKeyKind(reg.KeyType.Kind()) {
			return TypeDef{}, fmt.Errorf("%w: invalid SyncMap key %v", ErrUnsupportedType, reg.KeyType)
		}

		kt, err := b.describeRef(reg.KeyType, 0)
		if err != nil {
			return TypeDef{}, err
		}

		td.KeyType = &kt
	}

	if reg.ValueType.Kind() == reflect.Struct {
		fields, err := b.describeStructFields(reg.ValueType, 0)
		if err != nil {
			return TypeDef{}, err
		}

		td.ValueType = TypeRef{Kind: kindStruct, Name: reg.Name}
		td.Fields = fields
	} else {
		vt, err := b.describeRef(reg.ValueType, 0)
		if err != nil {
			return TypeDef{}, err
		}

		td.ValueType = vt
	}

	return td, nil
}

func (b *schemaBuilder) describeStructFields(t reflect.Type, depth int) ([]FieldDef, error) {
	if depth > MaxDepth {
		return nil, ErrMaxDepth
	}

	n := t.NumField()
	fields := make([]FieldDef, 0, n)

	for i := range n {
		f := t.Field(i)
		if !f.IsExported() {
			return nil, fmt.Errorf("%w: unexported field %s.%s", ErrUnsupportedType, t, f.Name)
		}

		ref, err := b.describeRef(f.Type, depth+1)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t, f.Name, err)
		}

		fields = append(fields, FieldDef{Name: f.Name, Type: ref})
	}

	return fields, nil
}

func (b *schemaBuilder) describeRef(t reflect.Type, depth int) (TypeRef, error) {
	if depth > MaxDepth {
		return TypeRef{}, ErrMaxDepth
	}

	if b.idType != nil && t == b.idType {
		return TypeRef{Kind: "id"}, nil
	}

	if k, ok := primitiveSchemaKind(t.Kind()); ok {
		return TypeRef{Kind: k}, nil
	}

	switch t.Kind() { //nolint:exhaustive // primitives handled above
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return TypeRef{Kind: "bytes"}, nil
		}

		elem, err := b.describeRef(t.Elem(), depth+1)
		if err != nil {
			return TypeRef{}, err
		}

		return TypeRef{Kind: "slice", Elem: &elem}, nil
	case reflect.Array:
		elem, err := b.describeRef(t.Elem(), depth+1)
		if err != nil {
			return TypeRef{}, err
		}

		return TypeRef{Kind: "array", Elem: &elem, Length: t.Len()}, nil
	case reflect.Map:
		if !isSyncKeyKind(t.Key().Kind()) {
			return TypeRef{}, fmt.Errorf("%w: map key %s", ErrUnsupportedType, t.Key())
		}

		kt, err := b.describeRef(t.Key(), depth+1)
		if err != nil {
			return TypeRef{}, err
		}

		vt, err := b.describeRef(t.Elem(), depth+1)
		if err != nil {
			return TypeRef{}, err
		}

		return TypeRef{Kind: "map", Key: &kt, Elem: &vt}, nil
	case reflect.Struct:
		return b.describeNestedStruct(t, depth)
	default:
		return TypeRef{}, fmt.Errorf("%w: %s", ErrUnsupportedType, t)
	}
}

func (b *schemaBuilder) describeNestedStruct(t reflect.Type, depth int) (TypeRef, error) {
	if name, ok := b.nestedByType[t]; ok {
		return TypeRef{Kind: kindStruct, Name: name}, nil
	}

	name := t.Name()
	if override, ok := b.nestedOverrides[t]; ok && override != "" {
		name = override
	}

	if name == "" {
		return TypeRef{}, fmt.Errorf("%w: anonymous nested struct %s requires named type or WithNestedName",
			ErrUnsupportedType, t)
	}

	if other, collision := b.nestedByName[name]; collision && other != t {
		return TypeRef{}, fmt.Errorf("%w: nested struct name %q collides between %s and %s (use WithNestedName)",
			ErrDuplicateName, name, other, t)
	}

	b.nestedByType[t] = name
	b.nestedByName[name] = t

	fields, err := b.describeStructFields(t, depth)
	if err != nil {
		return TypeRef{}, err
	}

	b.nestedDefs[name] = NestedDef{Name: name, Fields: fields}

	return TypeRef{Kind: "struct", Name: name}, nil
}

func primitiveSchemaKind(k reflect.Kind) (string, bool) {
	switch k { //nolint:exhaustive // composites handled by caller
	case reflect.Bool:
		return "bool", true
	case reflect.Int8:
		return "i8", true
	case reflect.Int16:
		return "i16", true
	case reflect.Int32:
		return "i32", true
	case reflect.Int64, reflect.Int:
		return "i64", true
	case reflect.Uint8:
		return "u8", true
	case reflect.Uint16:
		return "u16", true
	case reflect.Uint32:
		return "u32", true
	case reflect.Uint64, reflect.Uint:
		return "u64", true
	case reflect.Float32:
		return "f32", true
	case reflect.Float64:
		return "f64", true
	case reflect.String:
		return "string", true
	default:
		return "", false
	}
}

func computeSchemaHash(s *Schema) (string, error) {
	canonical := struct {
		ProtocolVersion uint32      `json:"protocolVersion"`
		Types           []TypeDef   `json:"types"`
		Nested          []NestedDef `json:"nested,omitempty"`
	}{
		ProtocolVersion: s.ProtocolVersion,
		Types:           s.Types,
		Nested:          s.Nested,
	}

	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("msgpack: hash schema: %w", err)
	}

	sum := sha256.Sum256(raw)

	return hex.EncodeToString(sum[:16]), nil
}

func checkAppendOnly(prev, next *Schema) error {
	nextTypes := make(map[string]TypeDef, len(next.Types))
	for _, t := range next.Types {
		nextTypes[t.Name] = t
	}

	for _, pt := range prev.Types {
		nt, ok := nextTypes[pt.Name]
		if !ok {
			return fmt.Errorf("%w: type %q was removed", ErrBreakingSchema, pt.Name)
		}

		if nt.Kind != pt.Kind || nt.TypeID != pt.TypeID {
			return fmt.Errorf("%w: type %q changed kind/ID", ErrBreakingSchema, pt.Name)
		}

		if !equalTypeRefPtr(pt.KeyType, nt.KeyType) || !equalTypeRef(pt.ValueType, nt.ValueType) {
			return fmt.Errorf("%w: type %q changed value/key type", ErrBreakingSchema, pt.Name)
		}

		if err := checkAppendOnlyFields(pt.Name, pt.Fields, nt.Fields); err != nil {
			return err
		}
	}

	nextNested := make(map[string]NestedDef, len(next.Nested))
	for _, n := range next.Nested {
		nextNested[n.Name] = n
	}

	for _, pn := range prev.Nested {
		nn, ok := nextNested[pn.Name]
		if !ok {
			return fmt.Errorf("%w: nested struct %q was removed", ErrBreakingSchema, pn.Name)
		}

		if err := checkAppendOnlyFields(pn.Name, pn.Fields, nn.Fields); err != nil {
			return err
		}
	}

	return nil
}

func checkAppendOnlyFields(owner string, prev, next []FieldDef) error {
	if len(next) < len(prev) {
		return fmt.Errorf("%w: %s shrank from %d to %d fields", ErrBreakingSchema, owner, len(prev), len(next))
	}

	for i, pf := range prev {
		nf := next[i]
		if nf.Name != pf.Name {
			return fmt.Errorf("%w: %s field %d changed name from %q to %q (reordering breaks positional arrays)",
				ErrBreakingSchema, owner, i, pf.Name, nf.Name)
		}

		if !equalTypeRef(pf.Type, nf.Type) {
			return fmt.Errorf("%w: %s.%s changed type", ErrBreakingSchema, owner, pf.Name)
		}
	}

	return nil
}

func equalTypeRefPtr(a, b *TypeRef) bool {
	if a == nil || b == nil {
		return a == b
	}

	return equalTypeRef(*a, *b)
}

func equalTypeRef(a, b TypeRef) bool {
	return a.Kind == b.Kind &&
		a.Name == b.Name &&
		a.Length == b.Length &&
		equalTypeRefPtr(a.Elem, b.Elem) &&
		equalTypeRefPtr(a.Key, b.Key)
}
