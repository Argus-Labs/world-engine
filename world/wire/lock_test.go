package wire_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/tests/testutil"
	"github.com/argus-labs/world-engine/world/wire"
)

// field builds a schema field from a name and a type in lock spelling.
func field(tb testing.TB, name, typ string) wire.Field {
	tb.Helper()

	ref, err := wire.ParseTypeRef(typ)
	require.NoError(tb, err)

	return wire.Field{Name: name, Type: ref}
}

// schemaOf builds a schema from types written as "kind name: Field type, Field type", with a
// component's or singleton's visibility in front when it is not private: "public component ...".
func schemaOf(tb testing.TB, types ...string) wire.Schema {
	tb.Helper()

	var schema wire.Schema

	for _, line := range types {
		head, body, _ := strings.Cut(line, ":")

		// A component or singleton is private unless its line starts with its visibility, as in
		// a lock.
		words := strings.Fields(head)
		visibility := wire.VisibilityPrivate

		for _, v := range []wire.Visibility{wire.VisibilityPublic, wire.VisibilityOwner} {
			if len(words) > 0 && words[0] == v.String() {
				visibility, words = v, words[1:]
			}
		}

		require.Len(tb, words, 2, line)

		typ := wire.Type{Name: words[1], Kind: wire.Kind(words[0]), Visibility: visibility}

		// Fields are separated by a comma and a space; a type's own commas have no space.
		for f := range strings.SplitSeq(body, ", ") {
			if f = strings.TrimSpace(f); f != "" {
				fieldName, fieldType, _ := strings.Cut(f, " ")
				typ.Fields = append(typ.Fields, field(tb, fieldName, fieldType))
			}
		}

		schema.Types = append(schema.Types, typ)
	}

	slices.SortFunc(schema.Types, func(x, y wire.Type) int { return strings.Compare(x.Name, y.Name) })

	return schema
}

func baseSchema(tb testing.TB) wire.Schema {
	tb.Helper()

	return schemaOf(tb,
		"public component game.Health: HP sint64, Max sint64",
		"public component game.Pos: At game.Vec, Tags list<string>",
		"struct game.Vec: X double, Y double",
		"command game.Move: To game.Vec, Run bool",
		"event game.Hit: Target entity, Amount sint32",
		"public singleton game.Round: Number uint32",
	)
}

func changes(findings []wire.Finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		subject := f.Type
		if f.Field != "" {
			subject += "." + f.Field
		}

		out = append(out, string(f.Change)+" "+subject)
	}

	return out
}

// TestCheckClassifies is the classifier's table: what each kind of change to the Go types is,
// measured against the lock of the base schema, and what Update does to the lock for it.
func TestCheckClassifies(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		schema   []string
		renames  []wire.Rename
		want     []string
		breaking bool
	}{
		{
			name: "nothing changed",
			schema: []string{
				"public component game.Health: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
		},
		{
			name: "a field appended",
			schema: []string{
				"public component game.Health: HP sint64, Max sint64, Shield sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want: []string{"field added game.Health.Shield"},
		},
		{
			name: "a field added in the middle and to a struct",
			schema: []string{
				"public component game.Health: HP sint64, Regen float, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: Z double, X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want: []string{"field added game.Health.Regen", "field added game.Vec.Z"},
		},
		{
			name: "fields reordered",
			schema: []string{
				"public component game.Health: Max sint64, HP sint64",
				"public component game.Pos: Tags list<string>, At game.Vec",
				"struct game.Vec: Y double, X double",
				"command game.Move: Run bool, To game.Vec",
				"event game.Hit: Amount sint32, Target entity",
				"public singleton game.Round: Number uint32",
			},
		},
		{
			name: "a table, a command, an event, a singleton and a struct added",
			schema: []string{
				"public component game.Health: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
				"public component game.Mana: MP sint64, Pool game.Pool",
				"struct game.Pool: Size uint32",
				"command game.Cast: Spell string",
				"event game.Died: Who entity",
				"public singleton game.Clock: Now uint64",
			},
			want: []string{
				"type added game.Cast", "type added game.Clock", "type added game.Died",
				"type added game.Mana", "type added game.Pool",
			},
		},
		{
			name: "a field retyped",
			schema: []string{
				"public component game.Health: HP sint32, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"field retyped game.Health.HP"},
			breaking: true,
		},
		{
			name: "a list turned into an array",
			schema: []string{
				"public component game.Health: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags array<3,string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"field retyped game.Pos.Tags"},
			breaking: true,
		},
		{
			name: "a field removed",
			schema: []string{
				"public component game.Health: HP sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"field removed game.Health.Max"},
			breaking: true,
		},
		{
			name: "a table removed",
			schema: []string{
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"type removed game.Health"},
			breaking: true,
		},
		{
			name: "a field renamed with no note",
			schema: []string{
				"public component game.Health: Current sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"field added game.Health.Current", "field removed game.Health.HP"},
			breaking: true,
		},
		{
			name: "a field renamed with a note",
			schema: []string{
				"public component game.Health: Current sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			renames: []wire.Rename{{From: "game.Health.HP", To: "Current"}},
			want:    []string{"field renamed game.Health.Current"},
		},
		{
			name: "a type renamed with no note",
			schema: []string{
				"public component game.Life: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"type added game.Life", "type removed game.Health"},
			breaking: true,
		},
		{
			name: "a table and a struct renamed with notes",
			schema: []string{
				"public component game.Life: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec2, Tags list<string>",
				"struct game.Vec2: X double, Y double",
				"command game.Move: To game.Vec2, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			renames: []wire.Rename{{From: "game.Health", To: "game.Life"}, {From: "game.Vec", To: "game.Vec2"}},
			want:    []string{"type renamed game.Life", "type renamed game.Vec2"},
		},
		{
			name: "a note that names nothing",
			schema: []string{
				"public component game.Health: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			renames: []wire.Rename{{From: "game.Health.Stamina", To: "Energy"}},
			want:    []string{"rename does not apply "},
		},
		{
			name: "a note with a typo leaves the rename uncovered",
			schema: []string{
				"public component game.Health: Current sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			renames: []wire.Rename{{From: "game.Health.Hp", To: "Current"}},
			want: []string{
				"rename does not apply ", "field added game.Health.Current", "field removed game.Health.HP",
			},
			breaking: true,
		},
		{
			name: "a note that would give two fields one name",
			schema: []string{
				"public component game.Health: Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			renames:  []wire.Rename{{From: "game.Health.HP", To: "Max"}},
			want:     []string{"rename does not apply ", "field removed game.Health.HP"},
			breaking: true,
		},
		{
			name: "a component turned into a singleton",
			schema: []string{
				"public singleton game.Health: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"struct game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"kind changed game.Health"},
			breaking: true,
		},
		{
			name: "a struct registered as a component",
			schema: []string{
				"public component game.Health: HP sint64, Max sint64",
				"public component game.Pos: At game.Vec, Tags list<string>",
				"public component game.Vec: X double, Y double",
				"command game.Move: To game.Vec, Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want: []string{"kind changed game.Vec"},
		},
		{
			name: "the last field holding a struct removed",
			schema: []string{
				"public component game.Health: HP sint64, Max sint64",
				"public component game.Pos: Tags list<string>",
				"command game.Move: Run bool",
				"event game.Hit: Target entity, Amount sint32",
				"public singleton game.Round: Number uint32",
			},
			want:     []string{"field removed game.Move.To", "field removed game.Pos.At", "type removed game.Vec"},
			breaking: true,
		},
	}

	base := wire.NewLock(baseSchema(t))
	require.Equal(t, uint32(1), base.Epoch)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			schema := schemaOf(t, tc.schema...)

			findings := wire.Check(schema, base, tc.renames...)
			assert.ElementsMatch(t, tc.want, changes(findings))
			assert.Equal(t, tc.breaking, wire.Breaking(findings))

			next, updateFindings := base.Update(schema, tc.renames...)
			assert.Equal(t, findings, updateFindings)

			// A breaking change raises the epoch; nothing else does.
			wantEpoch := base.Epoch
			if tc.breaking {
				wantEpoch++
			}

			assert.Equal(t, wantEpoch, next.Epoch)

			// The updated lock pins the schema exactly, and survives its own text form.
			assert.Empty(t, wire.Check(schema, next))

			parsed, err := wire.ParseLock(string(next.Format()))
			require.NoError(t, err)
			assert.Equal(t, string(next.Format()), string(parsed.Format()))
			assert.Equal(t, next.Hash(), parsed.Hash())

			assertNumbersKept(t, base, next, tc.renames)
		})
	}
}

// assertNumbersKept checks the rule everything else rests on: a number, once given, means the
// same thing forever. Every type ID and field number of the old lock is, in the new lock, either
// still held by the same thing (perhaps renamed, with a note) or retired, and never given to
// something else.
func assertNumbersKept(t *testing.T, old, next *wire.Lock, renames []wire.Rename) {
	t.Helper()

	typeName := func(name string) string {
		for _, r := range renames {
			if r.From == name {
				return r.To
			}
		}

		return name
	}

	fieldName := func(typ, name string) string {
		for _, r := range renames {
			if r.From == typ+"."+name {
				return r.To
			}
		}

		return name
	}

	retired := map[uint32]bool{}
	for _, r := range next.Retired {
		retired[r.ID] = true
	}

	inUse := map[uint32]string{}

	for _, nt := range next.Types {
		if nt.ID != 0 {
			require.False(t, retired[nt.ID], "type ID %d of %s is also retired", nt.ID, nt.Name)
			require.Empty(t, inUse[nt.ID], "type ID %d is used twice", nt.ID)
			inUse[nt.ID] = nt.Name
		}
	}

	for _, ot := range old.Types {
		name := typeName(ot.Name)

		if ot.ID != 0 && inUse[ot.ID] != name {
			assert.True(t, retired[ot.ID], "type ID %d of %s was lost or handed to %q", ot.ID, ot.Name, inUse[ot.ID])
		}

		nt, ok := next.Type(name)
		if !ok {
			continue
		}

		reserved := map[uint32]bool{}
		for _, r := range nt.Reserved {
			reserved[r.Number] = true
		}

		for _, of := range ot.Fields {
			kept := false

			for _, nf := range nt.Fields {
				if nf.Number != of.Number {
					continue
				}

				require.Equal(t, fieldName(ot.Name, of.Name), nf.Name,
					"field number %d of %s was handed to another field", of.Number, ot.Name)

				kept = true
			}

			if !kept {
				assert.True(t, reserved[of.Number], "field number %d of %s.%s was lost", of.Number, ot.Name, of.Name)
			}
		}
	}
}

// TestUpdateNumbers pins the numbering itself down on one sequence of changes.
func TestUpdateNumbers(t *testing.T) {
	t.Parallel()

	first := wire.NewLock(schemaOf(t,
		"public component game.Health: HP sint64, Max sint64",
		"struct game.Vec: X double, Y double",
		"public component game.Pos: At game.Vec",
	))
	require.Equal(t, `version 1
epoch 1

public component game.Health = 1 {
  HP sint64 = 1
  Max sint64 = 2
}

public component game.Pos = 2 {
  At game.Vec = 1
}

struct game.Vec {
  X double = 1
  Y double = 2
}
`, body(first))

	// Remove Max, retype HP, add Shield first in the struct; drop Pos; add Mana.
	second, findings := first.Update(schemaOf(t,
		"public component game.Health: Shield float, HP sint32",
		"public component game.Mana: MP uint32",
	))
	require.True(t, wire.Breaking(findings))
	require.Equal(t, `version 1
epoch 2

public component game.Health = 1 {
  reserved 1 HP
  reserved 2 Max
  Shield float = 3
  HP sint32 = 4
}

public component game.Mana = 3 {
  MP uint32 = 1
}

retired 2 game.Pos
`, body(second))

	// Bring back a field called Max, and a type called Pos: both get new numbers.
	third, findings := second.Update(schemaOf(t,
		"public component game.Health: Shield float, HP sint32, Max sint64",
		"public component game.Mana: MP uint32",
		"public component game.Pos: X double",
	))
	require.False(t, wire.Breaking(findings))
	require.Equal(t, `version 1
epoch 2

public component game.Health = 1 {
  reserved 1 HP
  reserved 2 Max
  Shield float = 3
  HP sint32 = 4
  Max sint64 = 5
}

public component game.Mana = 3 {
  MP uint32 = 1
}

public component game.Pos = 4 {
  X double = 1
}

retired 2 game.Pos
`, body(third))

	// The hash covers what the lock pins and not the comment above it.
	assert.NotEqual(t, second.Hash(), third.Hash())

	reparsed, err := wire.ParseLock("# another comment\n\n" + body(third))
	require.NoError(t, err)
	assert.Equal(t, third.Hash(), reparsed.Hash())

	// Each run that changed the lock added one revision, at the epoch it left the lock at, with the
	// hash of what it pinned. The history is not part of the hash: without it the lock is the same
	// schema with a history of its own.
	history := third.History()
	require.Len(t, history, 3)
	assert.Equal(t, []uint32{1, 2, 2}, []uint32{history[0].Epoch, history[1].Epoch, history[2].Epoch})
	assert.Equal(t, first.Revision(), history[0])
	assert.Equal(t, second.Revision(), history[1])
	assert.Equal(t, third.Hash(), history[2].SchemaHash)
	assert.Equal(t, second.History(), history[:2])
	assert.NotEqual(t, third.Revision(), reparsed.Revision())
	assert.Equal(t, []wire.Revision{reparsed.Revision()}, reparsed.History())

	again, err := wire.ParseLock(string(third.Format()))
	require.NoError(t, err)
	assert.Equal(t, history, again.History())
	assert.True(t, strings.HasSuffix(string(third.Format()), fmt.Sprintf(
		"\n\nrevision %x epoch 1 schema %x\nrevision %x epoch 2 schema %x\nrevision %x epoch 2 schema %x\n",
		history[0].ID, history[0].SchemaHash, history[1].ID, history[1].SchemaHash,
		history[2].ID, history[2].SchemaHash)), string(third.Format()))
}

// body returns what a lock pins, in its text: without the comment at the top and without the
// history at the end. Parsed, it is a lock with the same schema hash and a new history.
func body(lock *wire.Lock) string {
	_, rest, _ := strings.Cut(string(lock.Format()), "version ")
	pinned, _, _ := strings.Cut(rest, "\nrevision ")

	return "version " + pinned
}

// TestCheckIsMonotone: a compatible change followed by a compatible change is compatible. After
// any run of compatible changes, the result is compatible with every earlier lock in the run, the
// epoch has not moved, no number has changed its meaning, and the result's history holds every
// earlier lock's revision, so that it descends from each and accepts a client of each.
func TestCheckIsMonotone(t *testing.T) {
	t.Parallel()

	r := testutil.NewRand(t)

	for run := range 200 {
		schema := baseSchema(t)
		locks := []*wire.Lock{wire.NewLock(schema)}

		// notes[i] are the rename notes that take the schema lock i pins to the latest schema.
		notes := [][]wire.Rename{nil}

		for step := range 1 + r.IntN(8) {
			var note []wire.Rename

			schema, note = compatibleChange(t, r, schema, fmt.Sprintf("r%ds%d", run, step))

			for i := range notes {
				notes[i] = append(notes[i], note...)
			}

			for i, old := range locks {
				findings := wire.Check(schema, old, notes[i]...)
				require.False(t, wire.Breaking(findings),
					"run %d: after %d compatible changes the schema breaks lock %d: %v", run, step+1, i, findings)
			}

			latest := locks[len(locks)-1]
			next, findings := latest.Update(schema, note...)
			require.False(t, wire.Breaking(findings))
			require.Equal(t, latest.Epoch, next.Epoch)
			require.Empty(t, wire.Check(schema, next))
			assertNumbersKept(t, latest, next, note)

			// The new lock reads what every older one wrote.
			for i, old := range locks {
				require.NoError(t, next.DescendsFrom(old), "run %d: lock %d", run, i)
				require.NoError(t, next.CheckLineage(old), "run %d: lock %d", run, i)
				require.Contains(t, next.Accepted(), old.Revision(), "run %d: lock %d", run, i)
			}

			locks = append(locks, next)
			notes = append(notes, nil)
		}
	}
}

// compatibleChange applies one random compatible change to the schema and returns the rename
// notes it needs.
func compatibleChange(t *testing.T, r *rand.Rand, schema wire.Schema, tag string) (wire.Schema, []wire.Rename) {
	t.Helper()

	types := slices.Clone(schema.Types)
	for i := range types {
		types[i].Fields = slices.Clone(types[i].Fields)
	}

	target := &types[r.IntN(len(types))]
	scalars := []string{
		"bool", "sint8", "sint16", "sint32", "sint64", "uint8", "uint16", "uint32", "uint64", "float", "double",
		"string", "entity", "bytes",
	}

	var notes []wire.Rename

	switch r.IntN(6) {
	case 0: // add a field, anywhere
		at := r.IntN(len(target.Fields) + 1)
		target.Fields = slices.Insert(target.Fields, at, field(t, "New"+tag, pick(r, scalars)))
	case 1: // reorder the fields
		r.Shuffle(len(target.Fields), func(i, j int) {
			target.Fields[i], target.Fields[j] = target.Fields[j], target.Fields[i]
		})
	case 2: // add a registered type
		kind := pick(r, []wire.Kind{wire.KindComponent, wire.KindSingleton, wire.KindCommand, wire.KindEvent})
		types = append(types, wire.Type{
			Name: "game.Added" + tag, Kind: kind,
			Fields: []wire.Field{field(t, "A", pick(r, scalars)), field(t, "B", "list<"+pick(r, scalars)+">")},
		})
	case 3: // rename a field, with a note
		if len(target.Fields) == 0 {
			break
		}

		f := &target.Fields[r.IntN(len(target.Fields))]
		notes = append(notes, wire.Rename{From: target.Name + "." + f.Name, To: "Renamed" + tag})
		f.Name = "Renamed" + tag
	case 4: // rename a type, with a note
		from, to := target.Name, "game.Renamed"+tag
		notes = append(notes, wire.Rename{From: from, To: to})
		target.Name = to

		for i := range types {
			for j := range types[i].Fields {
				spelling := types[i].Fields[j].Type.String()
				types[i].Fields[j] = field(t, types[i].Fields[j].Name, renameIn(spelling, from, to))
			}
		}
	case 5: // register a struct
		if target.Kind == wire.KindStruct {
			target.Kind = wire.KindComponent
		}
	}

	slices.SortFunc(types, func(x, y wire.Type) int { return strings.Compare(x.Name, y.Name) })

	return wire.Schema{Types: types}, notes
}

// renameIn replaces the type name from by to in a type's spelling, as a whole name only.
func renameIn(spelling, from, to string) string {
	var out strings.Builder

	for len(spelling) > 0 {
		end := strings.IndexAny(spelling, "<>,")
		if end < 0 {
			end = len(spelling)
		}

		if name := spelling[:end]; name == from {
			out.WriteString(to)
		} else {
			out.WriteString(name)
		}

		if end < len(spelling) {
			out.WriteByte(spelling[end])
			end++
		}

		spelling = spelling[end:]
	}

	return out.String()
}

// TestParseLockRejects lists text that is not a usable lock.
func TestParseLockRejects(t *testing.T) {
	t.Parallel()

	const head = "version 1\nepoch 1\n"

	for name, text := range map[string]string{
		"empty":                  "",
		"no epoch":               "version 1\n",
		"epoch zero":             "version 1\nepoch 0\n",
		"a later format":         "version 2\nepoch 1\n",
		"unknown line":           head + "table game.Health = 1 {\n}\n",
		"unclosed type":          head + "component game.Health = 1 {\n  HP sint64 = 1\n",
		"type with no ID":        head + "component game.Health {\n}\n",
		"struct with an ID":      head + "struct game.Vec = 1 {\n}\n",
		"type ID zero":           head + "component game.Health = 0 {\n}\n",
		"name with no prefix":    head + "component Health = 1 {\n}\n",
		"type ID used twice":     head + "component game.A = 1 {\n}\ncomponent game.B = 1 {\n}\n",
		"type ID also retired":   head + "component game.A = 1 {\n}\nretired 1 game.Old\n",
		"type named twice":       head + "component game.A = 1 {\n}\ncomponent game.A = 2 {\n}\n",
		"field number zero":      head + "component game.A = 1 {\n  X bool = 0\n}\n",
		"field number too large": head + "component game.A = 1 {\n  X bool = 536870912\n}\n",
		"protobuf's own numbers": head + "component game.A = 1 {\n  X bool = 19000\n}\n",
		"field number twice":     head + "component game.A = 1 {\n  X bool = 1\n  Y bool = 1\n}\n",
		"field number reserved":  head + "component game.A = 1 {\n  reserved 1 Old\n  X bool = 1\n}\n",
		"field named twice":      head + "component game.A = 1 {\n  X bool = 1\n  X bool = 2\n}\n",
		"unknown field type":     head + "component game.A = 1 {\n  X int = 1\n}\n",
		"unclosed list":          head + "component game.A = 1 {\n  X list<bool = 1\n}\n",
		"float map key":          head + "component game.A = 1 {\n  X map<double,bool> = 1\n}\n",
		"array of length zero":   head + "component game.A = 1 {\n  X array<0,bool> = 1\n}\n",
		"struct not in the lock": head + "component game.A = 1 {\n  X game.Missing = 1\n}\n",
		"number with a sign":     head + "component game.A = +1 {\n}\n",
	} {
		_, err := wire.ParseLock(text)
		require.ErrorIs(t, err, wire.ErrLockSyntax, name)
	}
}

// TestLockTextRoundTrips: every type spelling survives the lock's text form.
func TestLockTextRoundTrips(t *testing.T) {
	t.Parallel()

	lock := wire.NewLock(schemaOf(t,
		"public component game.All: A bool, B sint32, C sint64, D uint32, E uint64, F float, G double, H string,"+
			" I bytes, J bytes<16>, K entity, L fixed, M game.Vec, N list<game.Vec>, O array<3,float>,"+
			" P map<string,game.Vec>, Q list<list<array<2,map<entity,list<bytes>>>>>, R map<fixed,bytes<4>>,"+
			" S sint8, T sint16, U uint8, V uint16, W map<uint16,list<sint8>>",
		"struct game.Vec: X double, Y double",
	))

	parsed, err := wire.ParseLock(string(lock.Format()))
	require.NoError(t, err)
	assert.Equal(t, lock, parsed)
	assert.Equal(t, lock.Hash(), parsed.Hash())

	all, ok := parsed.Type("game.All")
	require.True(t, ok)
	require.Len(t, all.Fields, 23)

	fp1, ok := lock.Fingerprint("game.All")
	require.True(t, ok)

	// A fingerprint covers a type and the structs it holds, and nothing else.
	grown, _ := lock.Update(schemaOf(t,
		"public component game.All: A bool",
		"struct game.Vec: X double, Y double",
		"public component game.Other: X bool",
	))
	_, ok = grown.Fingerprint("game.Missing")
	assert.False(t, ok)

	fp2, _ := grown.Fingerprint("game.All")
	assert.NotEqual(t, fp1, fp2)

	other1, _ := grown.Fingerprint("game.Other")
	regrown, _ := grown.Update(schemaOf(t,
		"public component game.All: A bool, Z bool",
		"struct game.Vec: X double, Y double",
		"public component game.Other: X bool",
	))
	other2, _ := regrown.Fingerprint("game.Other")
	assert.Equal(t, other1, other2)
}

// TestLockLineage: a lock descends from another when every number the older one handed out
// still means the same thing or is given up. That is what lets a snapshot written under the older
// lock load: see DecodeStateFrom.
func TestLockLineage(t *testing.T) {
	t.Parallel()

	first := wire.NewLock(baseSchema(t))
	require.NoError(t, first.DescendsFrom(first))

	// Breaking changes still descend: what went is reserved or retired, and never read as
	// something else.
	second, findings := first.Update(schemaOf(t,
		"public component game.Health: Shield float, HP sint32",
		"public component game.Place: At game.Point, Tags list<string>",
		"struct game.Point: X double, Y double, Z double",
		"command game.Move: To game.Point",
		"event game.Round: Number uint32",
		"public component game.Mana: MP uint32",
	), wire.Rename{From: "game.Pos", To: "game.Place"}, wire.Rename{From: "game.Vec", To: "game.Point"})
	require.True(t, wire.Breaking(findings))
	require.NoError(t, second.DescendsFrom(first))
	require.Error(t, first.DescendsFrom(second), "an older lock does not descend from a newer one")

	third, _ := second.Update(schemaOf(t, "public component game.Mana: MP uint32, Max uint32"))
	require.NoError(t, third.DescendsFrom(first))
	require.NoError(t, third.DescendsFrom(second))

	// Locks that give a number another meaning do not descend.
	strangers := map[string]wire.Schema{
		"a field of another type": schemaOf(t,
			"public component game.Health: HP double, Max sint64",
			"public component game.Pos: At game.Vec, Tags list<string>",
			"struct game.Vec: X double, Y double",
			"command game.Move: To game.Vec, Run bool",
			"event game.Hit: Target entity, Amount sint32",
			"public singleton game.Round: Number uint32",
		),
		"a field gone without a trace": schemaOf(t,
			"public component game.Health: HP sint64",
			"public component game.Pos: At game.Vec, Tags list<string>",
			"struct game.Vec: X double, Y double",
			"command game.Move: To game.Vec, Run bool",
			"event game.Hit: Target entity, Amount sint32",
			"public singleton game.Round: Number uint32",
		),
		"a held struct with another field": schemaOf(t,
			"public component game.Health: HP sint64, Max sint64",
			"public component game.Pos: At game.Vec, Tags list<string>",
			"struct game.Vec: X double, Y float",
			"command game.Move: To game.Vec, Run bool",
			"event game.Hit: Target entity, Amount sint32",
			"public singleton game.Round: Number uint32",
		),
		"an element of another type": schemaOf(t,
			"public component game.Health: HP sint64, Max sint64",
			"public component game.Pos: At game.Vec, Tags list<bytes>",
			"struct game.Vec: X double, Y double",
			"command game.Move: To game.Vec, Run bool",
			"event game.Hit: Target entity, Amount sint32",
			"public singleton game.Round: Number uint32",
		),
		"a type of another kind": schemaOf(t,
			"public singleton game.Health: HP sint64, Max sint64",
			"public component game.Pos: At game.Vec, Tags list<string>",
			"struct game.Vec: X double, Y double",
			"command game.Move: To game.Vec, Run bool",
			"event game.Hit: Target entity, Amount sint32",
			"public singleton game.Round: Number uint32",
		),
		"a type gone without a trace": schemaOf(t,
			"public component game.Health: HP sint64, Max sint64",
			"public component game.Pos: At game.Vec, Tags list<string>",
			"struct game.Vec: X double, Y double",
			"command game.Move: To game.Vec, Run bool",
			"public singleton game.Round: Number uint32",
		),
	}
	for name, schema := range strangers {
		// A first lock of the changed schema: it never saw the lock it would have to descend from.
		require.Error(t, wire.NewLock(schema).DescendsFrom(first), name)
	}
}

func TestParseLockRejectsInvalidReservedName(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"1bad", "foo-bar", "a.b"} {
		src := "version 1\nepoch 1\n\ncomponent game.Pos = 1 {\n\tX sint32 = 1\n\treserved 2 " + bad + "\n}\n"
		_, err := wire.ParseLock(src)
		require.ErrorIs(t, err, wire.ErrLockSyntax, bad)
	}
}
