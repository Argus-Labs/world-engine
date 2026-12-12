package host

import (
	"encoding/base64"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/goccy/go-json"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// appendJSON renders a value of a registered type for display, by the rules debug.proto gives for
// GetStateResponse:
//
//   - a struct is an object keyed by its Go field names, with every field written, zero or not;
//   - an integer of 64 bits, which an entity ID is, is a decimal string, because the tools that
//     read JSON numbers as floats would round it;
//   - bytes are base64;
//   - a List is an array, and a Map an array of {"key", "value"} objects in key order, since a
//     JSON object's keys are strings and unordered;
//   - a float that is not finite is the string "NaN", "Infinity" or "-Infinity".
//
// It is not the encoding/json rendering of the value: that one fails on a NaN, which state may
// hold, and writes 64-bit integers as numbers.
func appendJSON(dst []byte, v reflect.Value) ([]byte, error) {
	switch v.Kind() {
	case reflect.Bool:
		return strconv.AppendBool(dst, v.Bool()), nil
	case reflect.Int8, reflect.Int16, reflect.Int32:
		return strconv.AppendInt(dst, v.Int(), 10), nil
	case reflect.Int, reflect.Int64:
		return append(strconv.AppendInt(append(dst, '"'), v.Int(), 10), '"'), nil
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return strconv.AppendUint(dst, v.Uint(), 10), nil
	case reflect.Uint, reflect.Uint64, reflect.Uintptr:
		return append(strconv.AppendUint(append(dst, '"'), v.Uint(), 10), '"'), nil
	case reflect.Float32:
		return appendFloat(dst, v.Float(), 32), nil
	case reflect.Float64:
		return appendFloat(dst, v.Float(), 64), nil
	case reflect.String:
		return appendString(dst, v.String())
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			dst = append(dst, '"')
			dst = base64.StdEncoding.AppendEncode(dst, v.Bytes())

			return append(dst, '"'), nil
		}

		return appendArray(dst, v.Len(), v.Index)
	case reflect.Array:
		return appendArray(dst, v.Len(), v.Index)
	case reflect.Struct:
		return appendStruct(dst, v)
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return append(dst, "null"...), nil
		}

		return appendJSON(dst, v.Elem())
	case reflect.Invalid, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func, reflect.Map,
		reflect.UnsafePointer:
		return dst, fmt.Errorf("a %s has no rendering", v.Kind())
	default:
		return dst, fmt.Errorf("a %s has no rendering", v.Kind())
	}
}

func appendFloat(dst []byte, f float64, bits int) []byte {
	switch {
	case math.IsNaN(f):
		return append(dst, `"NaN"`...)
	case math.IsInf(f, 1):
		return append(dst, `"Infinity"`...)
	case math.IsInf(f, -1):
		return append(dst, `"-Infinity"`...)
	default:
		return strconv.AppendFloat(dst, f, 'g', -1, bits)
	}
}

func appendString(dst []byte, s string) ([]byte, error) {
	quoted, err := json.Marshal(s)
	if err != nil {
		return dst, fmt.Errorf("a string: %w", err)
	}

	return append(dst, quoted...), nil
}

func appendArray(dst []byte, n int, at func(int) reflect.Value) ([]byte, error) {
	dst = append(dst, '[')

	for i := range n {
		if i > 0 {
			dst = append(dst, ',')
		}

		var err error
		if dst, err = appendJSON(dst, at(i)); err != nil {
			return dst, err
		}
	}

	return append(dst, ']'), nil
}

func appendStruct(dst []byte, v reflect.Value) ([]byte, error) {
	t := v.Type()

	if t.PkgPath() == wire.ImmutablePkgPath() {
		switch {
		case strings.HasPrefix(t.Name(), "Slice["):
			return appendList(dst, v)
		case strings.HasPrefix(t.Name(), "Map["):
			return appendMap(dst, v)
		}
	}

	dst = append(dst, '{')
	first := true

	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}

		if !first {
			dst = append(dst, ',')
		}

		first = false

		var err error
		if dst, err = appendString(dst, field.Name); err != nil {
			return dst, err
		}

		dst = append(dst, ':')

		if dst, err = appendJSON(dst, v.Field(i)); err != nil {
			return dst, fmt.Errorf("%s: %w", field.Name, err)
		}
	}

	return append(dst, '}'), nil
}

// appendList renders a cardinal.List, which is read through its methods: its fields are its own.
func appendList(dst []byte, v reflect.Value) ([]byte, error) {
	n, at := v.MethodByName("Len"), v.MethodByName("At")
	if !n.IsValid() || !at.IsValid() {
		return dst, fmt.Errorf("%s is not a List", v.Type())
	}

	length := int(n.Call(nil)[0].Int())

	return appendArray(dst, length, func(i int) reflect.Value {
		return at.Call([]reflect.Value{reflect.ValueOf(i)})[0]
	})
}

// appendMap renders a cardinal.Map as its entries, in the key order it iterates in.
func appendMap(dst []byte, v reflect.Value) ([]byte, error) {
	all := v.MethodByName("All")
	if !all.IsValid() {
		return dst, fmt.Errorf("%s is not a Map", v.Type())
	}

	seq := all.Call(nil)[0]

	var (
		err   error
		count int
	)

	dst = append(dst, '[')

	yield := reflect.MakeFunc(seq.Type().In(0), func(entry []reflect.Value) []reflect.Value {
		if count > 0 {
			dst = append(dst, ',')
		}

		count++

		dst = append(dst, `{"key":`...)

		if dst, err = appendJSON(dst, entry[0]); err == nil {
			dst = append(dst, `,"value":`...)
			dst, err = appendJSON(dst, entry[1])
		}

		dst = append(dst, '}')

		return []reflect.Value{reflect.ValueOf(err == nil)}
	})

	seq.Call([]reflect.Value{yield})

	return append(dst, ']'), err
}
