// Package gen loads Slim v4 wire schemas from shard binaries, live /schema endpoints, or checked-in
// schema.json files, validates append-only evolution, and emits zero-dependency TypeScript and C#
// client bindings.
package gen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/argus-labs/world-engine/world/msgpack"
)

const (
	httpFetchTimeout = 10 * time.Second
	maxSchemaBytes   = 16 << 20 // 16 MiB

	refBool   = "bool"
	refI8     = "i8"
	refI16    = "i16"
	refI32    = "i32"
	refI64    = "i64"
	refU8     = "u8"
	refU16    = "u16"
	refU32    = "u32"
	refU64    = "u64"
	refID     = "id"
	refF32    = "f32"
	refF64    = "f64"
	refString = "string"
	refBytes  = "bytes"
	refSlice  = "slice"
	refArray  = "array"
	refMap    = "map"
	refStruct = "struct"
)

var (
	// ErrSchemaDrift reports that a checked-in file does not match generated output under --check.
	ErrSchemaDrift = errors.New("gen: generated output is out of date")
	// ErrIdentCollision reports that two schema types sanitize to the same client identifier.
	ErrIdentCollision = errors.New("gen: client identifier collision")
)

// LoadFromPackage runs `go run <pkg> --dump-schema` in dir and parses its canonical schema.json.
func LoadFromPackage(ctx context.Context, dir, pkg string) (*msgpack.Schema, error) {
	if pkg == "" {
		pkg = "."
	}

	cmd := exec.CommandContext(ctx, "go", "run", pkg, "--dump-schema")
	if dir != "" {
		cmd.Dir = dir
	}

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("gen: go run %s --dump-schema: %w\n%s", pkg, err, strings.TrimSpace(stderr.String()))
	}

	return msgpack.ParseSchema(stdout.Bytes())
}

// LoadFromBinary runs `<binPath> --dump-schema` and parses its canonical schema.json.
func LoadFromBinary(ctx context.Context, binPath string) (*msgpack.Schema, error) {
	cmd := exec.CommandContext(ctx, binPath, "--dump-schema")

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("gen: %s --dump-schema: %w\n%s", binPath, err, strings.TrimSpace(stderr.String()))
	}

	return msgpack.ParseSchema(stdout.Bytes())
}

// LoadFromURL fetches schema.json from an HTTP endpoint (e.g. http://127.0.0.1:8081/schema).
func LoadFromURL(ctx context.Context, rawURL string) (*msgpack.Schema, error) {
	ctx, cancel := context.WithTimeout(ctx, httpFetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("gen: build request %s: %w", rawURL, err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gen: fetch %s: %w", rawURL, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gen: fetch %s: HTTP %d", rawURL, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSchemaBytes))
	if err != nil {
		return nil, fmt.Errorf("gen: read %s: %w", rawURL, err)
	}

	return msgpack.ParseSchema(raw)
}

// LoadFromFile reads and parses a schema.json file from disk.
func LoadFromFile(path string) (*msgpack.Schema, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gen: read %s: %w", path, err)
	}

	return msgpack.ParseSchema(raw)
}

// SyncSchemaOptions configures [SyncSchemaWithOptions].
type SyncSchemaOptions struct {
	Breaking      bool
	CheckOnly     bool
	RecordRelease bool
}

// SyncSchema reconciles next against the checked-in schema at schemaPath, enforcing append-only
// compatibility unless breaking is true. When checkOnly is true, no file is written and
// [ErrSchemaDrift] is returned if schemaPath is missing or stale.
func SyncSchema(schemaPath string, next *msgpack.Schema, breaking, checkOnly bool) (*msgpack.Schema, bool, error) {
	return SyncSchemaWithOptions(schemaPath, next, SyncSchemaOptions{
		Breaking:  breaking,
		CheckOnly: checkOnly,
	})
}

// SyncSchemaWithOptions reconciles next against the checked-in schema at schemaPath and optionally
// pins the resulting schemaHash in ReleasedHashes so subsequent dev edits never evict it.
func SyncSchemaWithOptions(
	schemaPath string, next *msgpack.Schema, opts SyncSchemaOptions,
) (*msgpack.Schema, bool, error) {
	var prev *msgpack.Schema

	if raw, err := os.ReadFile(schemaPath); err == nil {
		prev, err = msgpack.ParseSchema(raw)
		if err != nil {
			return nil, false, fmt.Errorf("gen: parse existing %s: %w", schemaPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("gen: read %s: %w", schemaPath, err)
	}

	merged, err := msgpack.CheckCompatibility(prev, next, opts.Breaking)
	if err != nil {
		return nil, false, err
	}

	if opts.RecordRelease {
		msgpack.RecordRelease(merged)
	}

	raw, err := merged.MarshalJSONIndent()
	if err != nil {
		return nil, false, err
	}

	changed, err := WriteIfChanged(schemaPath, raw, opts.CheckOnly)
	if err != nil {
		return nil, false, err
	}

	return merged, changed, nil
}

// WriteIfChanged writes content to path if missing or changed, or verifies exact equality when
// checkOnly is true.
func WriteIfChanged(path string, content []byte, checkOnly bool) (bool, error) {
	existing, err := os.ReadFile(path)
	switch {
	case err == nil:
		if bytes.Equal(existing, content) {
			return false, nil
		}

		if checkOnly {
			return false, fmt.Errorf("%w: %s", ErrSchemaDrift, path)
		}
	case errors.Is(err, os.ErrNotExist):
		if checkOnly {
			return false, fmt.Errorf("%w: missing %s", ErrSchemaDrift, path)
		}
	default:
		return false, fmt.Errorf("gen: read %s: %w", path, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, fmt.Errorf("gen: mkdir %s: %w", filepath.Dir(path), err)
	}

	if err := os.WriteFile(path, content, 0o600); err != nil { //nolint:gosec // G703: CLI output path
		return false, fmt.Errorf("gen: write %s: %w", path, err)
	}

	return true, nil
}

// pascalIdent turns a wire name like "game.PlayerState" or "session.InputCursor" into a stable
// PascalCase identifier ("GamePlayerState", "SessionInputCursor").
func pascalIdent(name string) string {
	var b strings.Builder

	capNext := true

	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			capNext = true
			continue
		}

		if capNext {
			b.WriteRune(unicode.ToUpper(r))

			capNext = false
		} else {
			b.WriteRune(r)
		}
	}

	out := b.String()
	if out == "" {
		return "Type"
	}

	if unicode.IsDigit(rune(out[0])) {
		return "T" + out
	}

	return out
}

// camelIdent converts a Go exported identifier or PascalCase name to idiomatic lowerCamelCase
// ("X" -> "x", "ID" -> "id", "UserID" -> "userId", "HTTPStatus" -> "httpStatus", "GameScore" -> "gameScore").
func camelIdent(name string) string {
	p := pascalIdent(name)
	runes := []rune(p)

	if len(runes) == 0 {
		return ""
	}

	if len(runes) == 1 {
		return string(unicode.ToLower(runes[0]))
	}

	i := 0
	for i < len(runes) && unicode.IsUpper(runes[i]) {
		i++
	}

	switch {
	case i == 0:
		return p
	case i == len(runes):
		for j := range runes {
			runes[j] = unicode.ToLower(runes[j])
		}
	case i == 1:
		runes[0] = unicode.ToLower(runes[0])
	default:
		for j := range i - 1 {
			runes[j] = unicode.ToLower(runes[j])
		}
	}

	return string(runes)
}

// isReservedGeneratedTypeIdent reports whether id is a built-in TypeScript/C# runtime identifier
// that would shadow generated types or trigger TS2315 / CS0101 compile errors.
func isReservedGeneratedTypeIdent(id string) bool {
	switch id {
	case "Array", "BigInt", "Boolean", "Codec", "ConnectOptions",
		"Date", "Error", "EventStream", "FrameInfo", "Function",
		"Map", "MsgPackReader", "MsgPackWriter", "Number", "Object",
		"Promise", "ReadonlyArray", "ReadonlyMap", "Record", "Result",
		"SchemaDescriptor", "SessionStatus", "Set", "ShardSession",
		"StreamEnd", "String", "Symbol", "SyncMap", "SyncPlayer",
		"SyncVar", "Uint8Array", "WorldList", "WorldMap", "WorldSchema":
		return true
	default:
		return false
	}
}

func checkStructFields(structIdent string, fields []msgpack.FieldDef) error {
	seenCS := make(map[string]string, len(fields))
	seenTS := make(map[string]string, len(fields))

	for _, f := range fields {
		csName := pascalIdent(f.Name)
		if csName == structIdent {
			return fmt.Errorf("%w: struct %s has field %q matching enclosing type name (CS0542)",
				ErrIdentCollision, structIdent, f.Name)
		}

		if prev, exists := seenCS[csName]; exists && prev != f.Name {
			return fmt.Errorf("%w: struct %s fields %q and %q collide as %s",
				ErrIdentCollision, structIdent, prev, f.Name, csName)
		}

		seenCS[csName] = f.Name

		tsName := camelIdent(f.Name)
		if prev, exists := seenTS[tsName]; exists && prev != f.Name {
			return fmt.Errorf("%w: struct %s fields %q and %q collide in TS as %s",
				ErrIdentCollision, structIdent, prev, f.Name, tsName)
		}

		seenTS[tsName] = f.Name
	}

	return nil
}

func registerGeneratedType(
	wireName string,
	fields []msgpack.FieldDef,
	usedTypes map[string]string,
	typeIdents map[string]string,
) error {
	id := pascalIdent(wireName)
	if isReservedGeneratedTypeIdent(id) {
		return fmt.Errorf("%w: type %q maps to reserved runtime identifier %s",
			ErrIdentCollision, wireName, id)
	}

	if prev, exists := usedTypes[id]; exists && prev != wireName {
		return fmt.Errorf("%w: %q and %q both map to type %s", ErrIdentCollision, prev, wireName, id)
	}

	usedTypes[id] = wireName
	typeIdents[wireName] = id

	return checkStructFields(id, fields)
}

// checkIdentCollisions validates that all emitted struct/nested type identifiers, struct fields,
// and per-category member names are unique and do not collide with reserved runtime identifiers.
func checkIdentCollisions(s *msgpack.Schema) (map[string]string, error) {
	typeIdents := make(map[string]string, len(s.Nested)+len(s.Types))
	usedTypes := make(map[string]string, len(s.Nested)+len(s.Types))

	for _, nd := range s.Nested {
		if err := registerGeneratedType(nd.Name, nd.Fields, usedTypes, typeIdents); err != nil {
			return nil, err
		}
	}

	byKind := make(map[msgpack.Kind]map[string]string)

	for _, td := range s.Types {
		if td.ValueType.Kind == refStruct {
			if err := registerGeneratedType(td.Name, td.Fields, usedTypes, typeIdents); err != nil {
				return nil, err
			}
		}

		kindSet := byKind[td.Kind]
		if kindSet == nil {
			kindSet = make(map[string]string)
			byKind[td.Kind] = kindSet
		}

		member := pascalIdent(td.Name)
		if prev, exists := kindSet[member]; exists && prev != td.Name {
			return nil, fmt.Errorf("%w: %q and %q collide as %s", ErrIdentCollision, prev, td.Name, member)
		}

		kindSet[member] = td.Name
	}

	return typeIdents, nil
}
