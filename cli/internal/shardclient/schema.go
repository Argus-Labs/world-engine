package shardclient

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
)

// ErrUnknownType is returned for a wire name the shard's schema does not hold.
var ErrUnknownType = errors.New("the shard registers no such type")

// protoPackage is the protobuf package the schema's messages are described in. It is this
// package's own business: no name in it leaves the process.
const protoPackage = "shard"

const (
	schemaKeyType            = "type"
	schemaKeyFormat          = "format"
	schemaKeyAdditionalProps = "additionalProperties"
	schemaTypeObject         = "object"
	schemaTypeInteger        = "integer"
	schemaTypeString         = "string"
)

// Schema is a shard's wire schema, built from the text of its world.lock, which the debug
// service's Introspect returns. A value of a registered type is one protobuf message whose
// fields have the Go field names, so the schema reads a payload into values and writes a payload
// from JSON without the game's code.
type Schema struct {
	lock *wire.Lock
	file protoreflect.FileDescriptor
	// names maps a message of the file to the wire name of its type.
	names map[protoreflect.FullName]string
}

// ParseSchema builds the schema a world.lock pins.
func ParseSchema(lockText string) (*Schema, error) {
	lock, err := wire.ParseLock(lockText)
	if err != nil {
		return nil, fmt.Errorf("parse the shard's world.lock: %w", err)
	}

	described, err := wiregen.Proto(lock, protoPackage)
	if err != nil {
		return nil, fmt.Errorf("describe the shard's schema: %w", err)
	}

	file, err := protodesc.NewFile(described.Descriptor(), nil)
	if err != nil {
		return nil, fmt.Errorf("load the shard's schema: %w", err)
	}

	s := &Schema{lock: lock, file: file, names: make(map[protoreflect.FullName]string, len(lock.Types))}
	for i := range lock.Types {
		name := lock.Types[i].Name
		s.names[protoreflect.FullName(protoPackage+"."+wiregen.MessageName(name, protoPackage))] = name
	}

	return s, nil
}

// Type returns the lock's entry for a wire name: its kind, and its type ID when it is a
// registered type.
func (s *Schema) Type(wireName string) (*wire.Type, bool) {
	return s.lock.Type(wireName)
}

// Names returns wire names in order, optionally restricted to the given kinds.
func (s *Schema) Names(kinds ...wire.Kind) []string {
	var names []string

	for i := range s.lock.Types {
		if len(kinds) == 0 || slices.Contains(kinds, s.lock.Types[i].Kind) {
			names = append(names, s.lock.Types[i].Name)
		}
	}

	return names
}

// Resolve returns the wire name of the one registered type of a kind that name means: name
// itself when it is a wire name ("game.CreatePlayer"), or the type it is the bare name of
// ("CreatePlayer") when exactly one module has such a type.
func (s *Schema) Resolve(kind wire.Kind, name string) (string, error) {
	return s.resolve(name, string(kind), kind)
}

// ResolveState searches only types that GetState can actually return.
func (s *Schema) ResolveState(name string) (string, error) {
	return s.resolve(name, "state type", wire.KindComponent, wire.KindSingleton, wire.KindQueue, wire.KindOutbox)
}

func (s *Schema) resolve(name, label string, kinds ...wire.Kind) (string, error) {
	if t, ok := s.lock.Type(name); ok && (len(kinds) == 0 || slices.Contains(kinds, t.Kind)) {
		return name, nil
	}

	all := s.Names(kinds...)

	var matches []string

	for _, candidate := range all {
		if _, bare := wire.SplitName(candidate); bare == name {
			matches = append(matches, candidate)
		}
	}

	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("%w: no %s is named %q; the shard has: %s",
			ErrUnknownType, label, name, strings.Join(all, ", "))
	default:
		return "", fmt.Errorf("%w: %q could be any of %s; give the whole name",
			ErrUnknownType, name, strings.Join(matches, ", "))
	}
}

func (s *Schema) message(wireName string) (protoreflect.MessageDescriptor, error) {
	md := s.file.Messages().ByName(protoreflect.Name(wiregen.MessageName(wireName, protoPackage)))
	if _, known := s.lock.Type(wireName); !known || md == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownType, wireName)
	}

	return md, nil
}

// Encode returns the wire payload of a value of the named type, given as JSON: an object keyed
// by the Go field names, by the rules of protobuf's JSON mapping. A 64-bit integer may be a
// number or a decimal string, bytes are base64, and a field left out is zero. A field the type
// does not have is an error.
func (s *Schema) Encode(wireName string, value []byte) ([]byte, error) {
	md, err := s.message(wireName)
	if err != nil {
		return nil, err
	}

	msg := dynamicpb.NewMessage(md)
	if err := protojson.Unmarshal(value, msg); err != nil {
		return nil, fmt.Errorf("the JSON is not a %s: %w", wireName, err)
	}

	// Deterministic writes a map in key order, as the wire's own codecs do.
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("encode a %s: %w", wireName, err)
	}

	return payload, nil
}

// Decode reads a wire payload of the named type into values: an object keyed by the Go field
// names with every field present, zero or not. Integers keep their width (int32, int64, uint32,
// uint64), so a caller that compares them loses nothing; bytes are a []byte, a List or an array
// is a []any, a Map a map[any]any, and a struct an object again.
func (s *Schema) Decode(wireName string, payload []byte) (map[string]any, error) {
	md, err := s.message(wireName)
	if err != nil {
		return nil, err
	}

	msg := dynamicpb.NewMessage(md)
	if err := proto.Unmarshal(payload, msg); err != nil {
		return nil, fmt.Errorf("the payload is not a %s: %w", wireName, err)
	}

	return object(msg), nil
}

// object returns a message as an object keyed by its field names.
func object(msg protoreflect.Message) map[string]any {
	fields := msg.Descriptor().Fields()
	out := make(map[string]any, fields.Len())

	for i := range fields.Len() {
		fd := fields.Get(i)
		out[string(fd.Name())] = fieldValue(fd, msg.Get(fd))
	}

	return out
}

func fieldValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	switch {
	case fd.IsMap():
		entries := v.Map()
		out := make(map[any]any, entries.Len())

		entries.Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
			out[mapKey(key)] = scalarValue(fd.MapValue(), value)

			return true
		})

		return out
	case fd.IsList():
		list := v.List()
		out := make([]any, list.Len())

		for i := range out {
			out[i] = scalarValue(fd, list.Get(i))
		}

		return out
	default:
		return scalarValue(fd, v)
	}
}

// mapKey returns a map key as the value a caller indexes the map with: an integer that fits is
// an int, which is what an integer written in an expression is.
func mapKey(key protoreflect.MapKey) any {
	switch k := key.Interface().(type) {
	case int32:
		return int(k)
	case uint32:
		if uint64(k) <= math.MaxInt {
			return int(k)
		}

		return k
	case int64:
		if k >= math.MinInt && k <= math.MaxInt {
			return int(k)
		}

		return k
	case uint64:
		if k <= math.MaxInt {
			return int(k)
		}

		return k
	default:
		return k
	}
}

// scalarValue returns one value that is not a list or a map: a scalar, or a message.
func scalarValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	if fd.Kind() != protoreflect.MessageKind {
		return v.Interface()
	}

	msg := v.Message()

	// A collection held directly in a collection travels in a wrapper message of one field.
	if items, wrapped := wrapper(msg.Descriptor()); wrapped {
		return fieldValue(items, msg.Get(items))
	}

	return object(msg)
}

// wrapper reports whether a message is the wrapper the schema's description puts around a
// collection nested in a collection, and returns the wrapper's one field. Such a message is
// declared inside the message that uses it; the types of the lock are all declared in the file.
func wrapper(md protoreflect.MessageDescriptor) (protoreflect.FieldDescriptor, bool) {
	if _, nested := md.Parent().(protoreflect.MessageDescriptor); !nested || md.IsMapEntry() || md.Fields().Len() != 1 {
		return nil, false
	}

	return md.Fields().Get(0), true
}

// JSONSchema describes the JSON that Encode takes for the named type, as a JSON Schema. The
// struct types it holds are under "$defs", by wire name.
func (s *Schema) JSONSchema(name string) (map[string]any, error) {
	wireName, err := s.resolve(name, "type")
	if err != nil {
		return nil, err
	}

	md, err := s.message(wireName)
	if err != nil {
		return nil, err
	}

	defs := map[string]any{}
	schema := s.objectSchema(md, defs)

	if len(defs) > 0 {
		schema["$defs"] = defs
	}

	return schema, nil
}

func (s *Schema) objectSchema(md protoreflect.MessageDescriptor, defs map[string]any) map[string]any {
	fields := md.Fields()
	properties := make(map[string]any, fields.Len())
	order := make([]string, 0, fields.Len())

	for i := range fields.Len() {
		fd := fields.Get(i)
		properties[string(fd.Name())] = s.fieldSchema(fd, defs)
		order = append(order, string(fd.Name()))
	}

	return map[string]any{
		schemaKeyType:            schemaTypeObject,
		"properties":             properties,
		schemaKeyAdditionalProps: false,
		// A JSON object has no order; the field order is the lock's, by field number.
		"x-field-order": order,
	}
}

func (s *Schema) fieldSchema(fd protoreflect.FieldDescriptor, defs map[string]any) map[string]any {
	switch {
	case fd.IsMap():
		return map[string]any{
			schemaKeyType:            schemaTypeObject,
			schemaKeyAdditionalProps: s.valueSchema(fd.MapValue(), defs),
			"description":            "a map: an object whose keys are the map's keys, written as strings",
		}
	case fd.IsList():
		return map[string]any{schemaKeyType: "array", "items": s.valueSchema(fd, defs)}
	default:
		return s.valueSchema(fd, defs)
	}
}

// valueSchema describes one value that is not a list or a map.
func (s *Schema) valueSchema(fd protoreflect.FieldDescriptor, defs map[string]any) map[string]any {
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return map[string]any{schemaKeyType: "boolean"}
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return map[string]any{schemaKeyType: schemaTypeInteger, schemaKeyFormat: "int32"}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return map[string]any{schemaKeyType: schemaTypeInteger, schemaKeyFormat: "uint32"}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return wideInteger("int64")
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return wideInteger("uint64")
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return map[string]any{schemaKeyType: "number"}
	case protoreflect.StringKind:
		return map[string]any{schemaKeyType: schemaTypeString}
	case protoreflect.BytesKind:
		return map[string]any{schemaKeyType: schemaTypeString, "contentEncoding": "base64"}
	case protoreflect.MessageKind:
		return s.messageSchema(fd.Message(), defs)
	case protoreflect.EnumKind, protoreflect.GroupKind:
		// The wire has neither.
		return map[string]any{}
	default:
		return map[string]any{}
	}
}

// wideInteger describes a 64-bit integer, which state shows as a decimal string because a JSON
// number read as a float would round it. A payload may give it either way.
func wideInteger(format string) map[string]any {
	return map[string]any{schemaKeyType: []any{schemaTypeString, schemaTypeInteger}, schemaKeyFormat: format}
}

func (s *Schema) messageSchema(md protoreflect.MessageDescriptor, defs map[string]any) map[string]any {
	// A wrapper has no name of its own in the schema: it is described where it stands.
	if _, wrapped := wrapper(md); wrapped {
		return s.objectSchema(md, defs)
	}

	name, known := s.names[md.FullName()]
	if !known {
		name = string(md.FullName())
	}

	if _, described := defs[name]; !described {
		// Marked before it is described: a struct may hold itself through a list.
		defs[name] = nil
		defs[name] = s.objectSchema(md, defs)
	}

	return map[string]any{"$ref": "#/$defs/" + name}
}
