package server

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"unicode/utf8"
)

// appendJSON renders a value of a registered type for display, by the rules debug.proto gives for
// GetStateResponse:
//
//   - a struct is an object keyed by its Go field names, with every field written, zero or not;
//   - an integer of 64 bits, which an entity ID is, is a decimal string, because tools that read
//     JSON numbers as floats would round it;
//   - bytes are base64;
//   - a slice is an array, and a map is an array of {"key", "value"} objects in key order, since a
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
		return appendString(dst, v.String()), nil
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			dst = append(dst, '"')
			dst = base64.StdEncoding.AppendEncode(dst, v.Bytes())

			return append(dst, '"'), nil
		}

		return appendArray(dst, v.Len(), v.Index)
	case reflect.Array:
		return appendArray(dst, v.Len(), v.Index)
	case reflect.Map:
		return appendMap(dst, v)
	case reflect.Struct:
		return appendStruct(dst, v)
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return append(dst, "null"...), nil
		}

		return appendJSON(dst, v.Elem())
	case reflect.Invalid, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func,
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

// appendString appends s as a JSON string literal directly into dst without intermediate
// allocations, matching encoding/json escaping rules.
func appendString(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"

	dst = append(dst, '"')
	start := 0

	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++

				continue
			}

			dst = append(dst, s[start:i]...)

			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				// Control bytes < 0x20 and HTML-sensitive ASCII (<, >, &).
				dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0x0f])
			}

			i++
			start = i

			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = utf8.AppendRune(dst, utf8.RuneError)
			i += size
			start = i

			continue
		}

		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, `\u202`...)
			dst = append(dst, hex[r&0x0f])
			i += size
			start = i

			continue
		}

		i += size
	}

	dst = append(dst, s[start:]...)

	return append(dst, '"')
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

		dst = appendString(dst, field.Name)
		dst = append(dst, ':')

		var err error
		if dst, err = appendJSON(dst, v.Field(i)); err != nil {
			return dst, fmt.Errorf("%s: %w", field.Name, err)
		}
	}

	return append(dst, '}'), nil
}

// appendMap renders a Go map as an array of {"key":..., "value":...} objects sorted by key.
func appendMap(dst []byte, v reflect.Value) ([]byte, error) {
	keys := v.MapKeys()
	if len(keys) > 1 {
		if !comparableMapKeyKind(v.Type().Key().Kind()) {
			return dst, fmt.Errorf("a map with %s keys has no key ordering", v.Type().Key().Kind())
		}

		slices.SortFunc(keys, compareMapKey)
	}

	dst = append(dst, '[')

	for i, k := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}

		dst = append(dst, `{"key":`...)

		var err error
		if dst, err = appendJSON(dst, k); err != nil {
			return dst, err
		}

		dst = append(dst, `,"value":`...)

		if dst, err = appendJSON(dst, v.MapIndex(k)); err != nil {
			return dst, err
		}

		dst = append(dst, '}')
	}

	return append(dst, ']'), nil
}

func comparableMapKeyKind(k reflect.Kind) bool {
	switch k { //nolint:exhaustive // only scalar map key kinds supported on the wire are ordered
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.String:
		return true
	default:
		return false
	}
}

func compareMapKey(a, b reflect.Value) int {
	switch a.Kind() { //nolint:exhaustive // checked by comparableMapKeyKind
	case reflect.Bool:
		switch {
		case a.Bool() == b.Bool():
			return 0
		case !a.Bool():
			return -1
		default:
			return 1
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return cmp.Compare(a.Int(), b.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return cmp.Compare(a.Uint(), b.Uint())
	case reflect.Float32, reflect.Float64:
		return cmp.Compare(a.Float(), b.Float())
	case reflect.String:
		return cmp.Compare(a.String(), b.String())
	default:
		return 0
	}
}
