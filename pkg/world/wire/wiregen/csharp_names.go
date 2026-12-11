package wiregen

import (
	"strings"
	"unicode"
)

// csRuntime is the namespace of the C# client runtime, spelled so that no name a game declares
// can stand in its way.
const csRuntime = "global::WorldEngine.Cardinal."

// csSystem is the BCL's root namespace, spelled the same way.
const csSystem = "global::System."

// csKeyword reports whether C# reserves the word, or gives it a meaning in the places the
// generator writes a name. Such a name is written with an @.
func csKeyword(name string) bool {
	switch name {
	case "abstract", "as", "base", "bool", "break", "byte", "case", "catch", "char", "checked", "class",
		"const", "continue", "decimal", "default", "delegate", "do", "double", "else", "enum", "event",
		"explicit", "extern", "false", "finally", "fixed", "float", "for", "foreach", "goto", "if",
		"implicit", "in", "int", "interface", "internal", "is", "lock", "long", "namespace", "new", "null",
		"object", "operator", "out", "override", "params", "private", "protected", "public", "readonly",
		"ref", "return", "sbyte", "sealed", "short", "sizeof", "stackalloc", "static", "string", "struct",
		"switch", "this", "throw", "true", "try", "typeof", "uint", "ulong", "unchecked", "unsafe",
		"ushort", "using", "virtual", "void", "volatile", "while":
		return true
	case "add", "alias", "and", "ascending", "async", "await", "by", "descending", "dynamic", "equals",
		"field", "file", "from", "get", "global", "group", "init", "into", "join", "let", "managed",
		"nameof", "nint", "not", "notnull", "nuint", "on", "or", "orderby", "partial", "record", "remove",
		"required", "scoped", "select", "set", "unmanaged", "value", "var", "when", "where", "with",
		"yield":
		return true
	}

	return false
}

// csInherited reports whether every C# type inherits a member with this name. A property or a
// method with the name would hide it.
func csInherited(name string) bool {
	switch name {
	case "Equals", "GetHashCode", "GetType", "ToString", "MemberwiseClone", "Finalize", "ReferenceEquals":
		return true
	}

	return false
}

// csIdent returns name as a C# identifier: itself, or with an @ when C# gives the word a meaning.
func csIdent(name string) string {
	if csKeyword(name) {
		return "@" + name
	}

	return name
}

// csPascal turns a module or package name into the start of a C# type name: "combat" is
// "Combat", "status_effects" is "StatusEffects".
func csPascal(name string) string {
	var b strings.Builder

	upper := true

	for _, r := range name {
		switch {
		case r == '_' || r == '.':
			upper = true
		case upper:
			b.WriteRune(unicode.ToUpper(r))

			upper = false
		default:
			b.WriteRune(r)
		}
	}

	out := b.String()
	if out == "" || (out[0] >= '0' && out[0] <= '9') {
		return "_" + out
	}

	return out
}

// csCamel turns a Go field name into a C# parameter name: "Target" is "target", "ID" is "id",
// "VFXSpawned" is "vfxSpawned" and "AbilityID" is "abilityID".
func csCamel(name string) string {
	runes := []rune(name)

	// The run of capitals the name opens with is lowered, except its last letter when that one
	// starts the next word.
	n := 0
	for n < len(runes) && unicode.IsUpper(runes[n]) {
		n++
	}

	if n > 1 && n < len(runes) && unicode.IsLower(runes[n]) {
		n--
	}

	for i := range n {
		runes[i] = unicode.ToLower(runes[i])
	}

	return string(runes)
}

// csString returns s as a C# string literal.
func csString(s string) string {
	var b strings.Builder

	b.WriteByte('"')

	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || r > unicode.MaxASCII:
			b.WriteString(`\u`)

			const hex = "0123456789abcdef"

			if r > 0xffff {
				r = unicode.ReplacementChar
			}

			for shift := 12; shift >= 0; shift -= 4 {
				b.WriteByte(hex[(r>>shift)&0xf])
			}
		default:
			b.WriteRune(r)
		}
	}

	b.WriteByte('"')

	return b.String()
}

// csWriter writes C# source and keeps its indentation: a line that ends with an opening brace
// indents what follows, and a line that starts with a closing one ends the indent.
type csWriter struct {
	b     strings.Builder
	depth int
}

const csIndent = "    "

// line writes one line. An empty line is written with no indent.
func (w *csWriter) line(text string) {
	if text == "" {
		w.b.WriteByte('\n')
		return
	}

	if strings.HasPrefix(text, "}") {
		w.depth--
	}

	for range w.depth {
		w.b.WriteString(csIndent)
	}

	w.b.WriteString(text)
	w.b.WriteByte('\n')

	if strings.HasSuffix(text, "{") {
		w.depth++
	}
}

// lines writes each of the lines.
func (w *csWriter) lines(text ...string) {
	for _, l := range text {
		w.line(l)
	}
}

// in and out move the indent for what braces do not show: the body of a case.
func (w *csWriter) in() { w.depth++ }

func (w *csWriter) out() { w.depth-- }
