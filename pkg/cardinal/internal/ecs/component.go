package ecs

import (
	"errors"
	"math"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/argus-labs/world-engine/pkg/assert"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/schema"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/rotisserie/eris"
)

// Component is the optional interface for components that provide a custom wire/snapshot name.
// Components without Name() automatically use their Go type name.
type Component = schema.Named

// ComponentID is a unique identifier for a registered component type.
type ComponentID = uint32

// maxComponentID is the maximum number of component types that can be registered.
const maxComponentID = math.MaxUint32 - 1

// componentManager manages component type registration and lookup.
type componentManager struct {
	nextID    ComponentID            // The next available component ID
	catalog   map[string]ComponentID // Component name -> component ID
	factories []storeFactory         // Component ID -> store factory
	names     []string               // Component ID -> name
	types     []reflect.Type         // Component ID -> registered Go type
}

func newComponentManager() componentManager {
	return componentManager{
		nextID:    0,
		catalog:   make(map[string]ComponentID),
		factories: make([]storeFactory, 0),
		names:     make([]string, 0),
		types:     make([]reflect.Type, 0),
	}
}

var componentNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// validateComponentName validates that a component name follows expr identifier rules.
// See: https://expr-lang.org/docs/language-definition#variables.
func validateComponentName(name string) error {
	if name == "" {
		return eris.New("component name cannot be empty")
	}

	if !componentNamePattern.MatchString(name) {
		return eris.Errorf(
			"component name '%s' is invalid: must start with a letter or underscore, "+
				"and contain only letters, digits, and underscores",
			name,
		)
	}

	return nil
}

// ValidateType reports every exported field of t that cannot be encoded cleanly in a snapshot or
// wire payload. Plain Go slices ([]T), maps (map[K]V with string or integer keys), and pointers
// (*T) are allowed because components are mutated directly in place via *T without a Set barrier.
// Unserializable kinds (chan, func, [unsafe.Pointer], interfaces, uintptr, complex, unexported-only
// structs, recursive pointer/slice/map cycles, and broken custom codecs) are rejected at
// registration.
func ValidateType(t reflect.Type) error {
	var problems []fieldProblem
	checkComponentField(t, t.Name(), 0, map[reflect.Type]int{}, &problems)

	errs := make([]error, len(problems))
	for i, p := range problems {
		errs[i] = eris.Errorf("%s (%s) %s; %s", p.path, p.typ, p.reason, p.fix)
	}

	return errors.Join(errs...)
}

func validateComponentType(t reflect.Type) error {
	return ValidateType(t)
}

type fieldProblem struct {
	path        string
	typ         reflect.Type
	reason, fix string
}

func checkComponentField(
	t reflect.Type, path string, mutDepth int, visiting map[reflect.Type]int, problems *[]fieldProblem,
) {
	if knownValueType(t) {
		return
	}

	if enterDepth, inStack := visiting[t]; inStack {
		// Cycles passing only through persistent immutable.Slice / immutable.Map are strictly
		// finite trees; cycles crossing any mutable Go pointer, slice, or map can form runtime
		// reference cycles that stack-overflow snapshot encoding.
		if mutDepth > enterDepth {
			*problems = append(*problems, fieldProblem{
				path:   path,
				typ:    t,
				reason: reasonRecursiveType,
				fix:    fixRecursiveType,
			})
		}

		return
	}

	visiting[t] = mutDepth
	defer delete(visiting, t)

	report := func(reason, fix string) {
		*problems = append(*problems, fieldProblem{path: path, typ: t, reason: reason, fix: fix})
	}

	if elem, ok := immutable.SliceElem(t); ok {
		checkComponentField(elem, path+"[]", mutDepth, visiting, problems)
		return
	}

	if key, value, ok := immutable.MapTypes(t); ok {
		checkComponentField(key, path+"{key}", mutDepth, visiting, problems)
		checkComponentField(value, path+"{value}", mutDepth, visiting, problems)

		return
	}

	if hasCodec(t) {
		if f, ok := embeddedCodec(t); ok {
			embedded := fieldProblem{
				path:   path + "." + f.Name,
				typ:    f.Type,
				reason: reasonEmbeddedCodec,
				fix:    fixEmbeddedCodec,
			}
			*problems = append(*problems, embedded)
		} else if reason, fix := codecProblem(t); reason != "" {
			report(reason, fix)
		}

		return
	}

	switch t.Kind() { //nolint:exhaustive // Scalars and strings are stored as they are.
	case reflect.Array:
		checkComponentField(t.Elem(), path+"[]", mutDepth, visiting, problems)
	case reflect.Slice:
		checkComponentField(t.Elem(), path+"[]", mutDepth+1, visiting, problems)
	case reflect.Pointer:
		checkComponentField(t.Elem(), path, mutDepth+1, visiting, problems)
	case reflect.Map:
		if !validMapKey(t.Key()) {
			report(reasonMapKey, fixMapKey)
		} else {
			checkComponentField(t.Key(), path+"{key}", mutDepth+1, visiting, problems)
		}

		checkComponentField(t.Elem(), path+"{value}", mutDepth+1, visiting, problems)
	case reflect.Struct:
		if hidesState(t) {
			report(reasonNotData, fixNotData)
			return
		}

		checkStoredFields(t, path, mutDepth, visiting, problems)
	case reflect.Interface:
		if t.NumMethod() > 0 {
			report(reasonNotData, fixNotData)
			return
		}

		report(reasonInterface, fixInterface)
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		report(reasonNotData, fixNotData)
	case reflect.Uintptr, reflect.Complex64, reflect.Complex128:
		report(reasonUnsupported, fixUnsupported)
	}
}

func validMapKey(t reflect.Type) bool {
	switch t.Kind() { //nolint:exhaustive // Only strings and integers are valid snapshot/JSON-schema map keys.
	case reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}

	return false
}

// checkStoredFields checks each field of struct t that a snapshot stores.
func checkStoredFields(
	t reflect.Type, path string, mutDepth int, visiting map[reflect.Type]int, problems *[]fieldProblem,
) {
	for _, f := range storedFields(t) {
		before := len(*problems)
		checkComponentField(f.Type, path+"."+f.Name, mutDepth, visiting, problems)
		// MessagePack stores an unexported embedded non-struct under its type name, but a restore
		// cannot write to it. An embedded struct is fine: its exported fields are written directly.
		if len(*problems) == before && f.Anonymous && !f.IsExported() && f.Type.Kind() != reflect.Struct {
			unexported := fieldProblem{
				path:   path + "." + f.Name,
				typ:    f.Type,
				reason: reasonUnexportedEmbedded,
				fix:    fixUnexportedEmbedded,
			}
			*problems = append(*problems, unexported)
		}
	}
}

// hasCodec reports whether t encodes or decodes itself rather than field by field. A pointer or
// interface only forwards to what it holds, so the walk judges those by their kind.
func hasCodec(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface {
		return false
	}

	return schema.EncodesItself(t) || schema.EncodesOnlyByPointer(t) || schema.DecodesItself(t)
}

func codecProblem(t reflect.Type) (string, string) {
	switch {
	case schema.EncodesOnlyByPointer(t):
		return reasonPointerEncoder, fixPointerEncoder
	case schema.EncodesItself(t) != schema.DecodesItself(t):
		return reasonOneSidedCodec, fixOneSidedCodec
	}

	return "", ""
}

func embeddedCodec(t reflect.Type) (reflect.StructField, bool) {
	if t.Kind() != reflect.Struct {
		return reflect.StructField{}, false
	}

	enc, encodes := schema.EncoderMethod(t)

	dec, decodes := schema.DecoderMethod(t)
	for f := range t.Fields() {
		if !f.Anonymous {
			continue
		}

		if (encodes && hasMethod(f.Type, enc)) || (decodes && hasMethod(reflect.PointerTo(f.Type), dec)) {
			return f, true
		}
	}

	return reflect.StructField{}, false
}

func hasMethod(t reflect.Type, name string) bool {
	if t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Pointer {
		t = t.Elem()
	}

	_, ok := t.MethodByName(name)

	return ok
}

func knownValueType(t reflect.Type) bool {
	switch t {
	case reflect.TypeFor[time.Time](), reflect.TypeFor[netip.Addr](),
		reflect.TypeFor[netip.AddrPort](), reflect.TypeFor[netip.Prefix]():
		return true
	}

	return false
}

const (
	reasonInterface      = "is an interface, so a snapshot restore cannot recover its concrete Go type"
	reasonMapKey         = "map key must be a string or integer so snapshots and introspection stay deterministic"
	reasonNotData        = "is not data, so a snapshot cannot store it"
	reasonUnsupported    = "cannot be encoded in a snapshot"
	reasonPointerEncoder = "has its encoding method only on a pointer, so a snapshot cannot call it on a stored copy"
	reasonOneSidedCodec  = "encodes or decodes itself but not both, so a restore cannot read back what a snapshot wrote"
	reasonEmbeddedCodec  = "is embedded, so its own codec stores the whole struct as that one value and drops any " +
		"field beside it"
	reasonUnexportedEmbedded = "is embedded with an unexported type, so a snapshot stores it but a restore " +
		"cannot write it back"
	reasonRecursiveType = "forms a recursive type cycle that can overflow snapshot encoding"

	fixInterface   = "use the concrete type it holds; if it varies, add a tag field and one field per variant"
	fixMapKey      = "use a string or integer key type"
	fixNotData     = "store an ID or enum that the code can rebuild the behavior from"
	fixUnsupported = "store a scalar, string, or struct of those; a complex number becomes two float64 " +
		"fields, and an address means nothing after a restore"
	fixPointerEncoder     = "give the encoding method a value receiver; the decoding method keeps its pointer receiver"
	fixOneSidedCodec      = "implement the matching method too, such as DecodeMsgpack beside EncodeMsgpack"
	fixEmbeddedCodec      = "give it a field name"
	fixUnexportedEmbedded = "give it an exported field name, or export its type"
	fixRecursiveType      = "store flat entity IDs or indices instead of self-referential pointers, slices, or maps"
)

func hidesState(t reflect.Type) bool {
	if len(storedFields(t)) > 0 {
		return false
	}

	for f := range t.Fields() {
		if !f.IsExported() && !f.Anonymous {
			return true
		}
	}

	return false
}

func storedFields(t reflect.Type) []reflect.StructField {
	var fields []reflect.StructField

	for f := range t.Fields() {
		skipped := strings.Split(f.Tag.Get("msgpack"), ",")[0] == "-"
		if (f.IsExported() || f.Anonymous) && !skipped {
			fields = append(fields, f)
		}
	}

	return fields
}

// register registers component type T under name and returns its ID and whether it was newly added.
// Registering the same type again is a no-op. Reusing a name for another type returns an error.
func (cm *componentManager) register[T any](name string) (ComponentID, bool, error) {
	if err := validateComponentName(name); err != nil {
		return 0, false, err
	}

	typ := reflect.TypeFor[T]()
	if err := validateComponentType(typ); err != nil {
		return 0, false, eris.Wrapf(err, "component %s", name)
	}

	if cid, exists := cm.catalog[name]; exists {
		if cm.types[cid] != typ {
			return 0, false, eris.Errorf("component %s already registered with a different type", name)
		}

		return cid, false, nil
	}

	if cm.nextID > maxComponentID {
		return 0, false, eris.New("max number of components exceeded")
	}

	schema.Register[T]()

	cid := cm.nextID
	cm.catalog[name] = cid
	cm.factories = append(cm.factories, newStoreFactory[T]())
	cm.names = append(cm.names, name)
	cm.types = append(cm.types, typ)
	cm.nextID++
	assert.That(int(cm.nextID) == len(cm.factories), "component id doesn't match number of components")

	return cid, true, nil
}

func (cm *componentManager) getID(name string) (ComponentID, error) {
	id, exists := cm.catalog[name]
	if !exists {
		return 0, eris.Wrapf(ErrComponentNotFound, "component %s", name)
	}

	return id, nil
}

func (cm *componentManager) lookup(name string, typ reflect.Type) (ComponentID, error) {
	cid, err := cm.getID(name)
	if err != nil {
		return 0, err
	}

	if cm.types[cid] != typ {
		return 0, eris.Wrapf(ErrComponentNotFound, "component %s is registered with a different type", name)
	}

	return cid, nil
}

// RegisterComponent registers component type T with the world and returns its typed Store handle.
// Re-registering the same type returns the same *Store[T].
func (w *World) RegisterComponent[T any]() (*Store[T], error) {
	name, err := schema.TypeName[T]()
	if err != nil {
		return nil, err
	}

	store, err := registerStore[T](w.state, name)
	if err != nil {
		return nil, err
	}

	var zero T
	if w.onComponentRegister != nil {
		if err := w.onComponentRegister(name, zero); err != nil {
			return nil, eris.Wrap(err, "component registered callback failed")
		}
	}

	return store, nil
}

// Store returns the typed Store handle for an already-registered component type T.
func (w *World) Store[T any]() (*Store[T], error) {
	name, err := schema.TypeName[T]()
	if err != nil {
		return nil, err
	}

	cid, err := w.state.components.lookup(name, reflect.TypeFor[T]())
	if err != nil {
		return nil, err
	}

	store, ok := w.state.stores[cid].(*Store[T])
	assert.That(ok, "registered store type mismatch")

	return store, nil
}

func registerStore[T any](ws *worldState, name string) (*Store[T], error) {
	cid, created, err := ws.components.register[T](name)
	if err != nil {
		return nil, err
	}

	if created {
		store := newStore[T](ws, cid, name)
		ws.stores = append(ws.stores, store)
		assert.That(len(ws.stores) == int(ws.components.nextID), "stores length mismatch")

		return store, nil
	}

	existing, ok := ws.stores[cid].(*Store[T])
	assert.That(ok, "registered store type mismatch")

	return existing, nil
}
