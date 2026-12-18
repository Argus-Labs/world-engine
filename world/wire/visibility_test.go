package wire_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wire"
)

// TestLockRecordsVisibility: the lock writes the visibility of each table and var that
// clients receive in front of its kind, and a private one, the core's default, bare. The mark
// survives the text form, belongs to tables and vars only, and is part of the schema
// hash but not of any codec's fingerprint, since it does not change how a value is encoded.
func TestLockRecordsVisibility(t *testing.T) {
	t.Parallel()

	type (
		Seen   struct{ N int }
		Mine   struct{ N int }
		Hidden struct{ N int }
		Score  struct{ N int }
		Secret struct{ N int }
		Move   struct{ N int }
	)

	shard := []world.SchemaEntry{
		tableOf[Seen]("game.Seen", world.Public),
		tableOf[Mine]("game.Mine", world.Owner),
		tableOf[Hidden]("game.Hidden", world.Private),
		varOf[Score]("game.Score", world.Public),
		varOf[Secret]("game.Secret", world.Private),
		eventOf[Move]("game.Move"),
	}

	schema, err := wire.Reflect(shard)
	require.NoError(t, err)

	lock := wire.NewLock(schema)
	text := body(lock)

	for _, line := range []string{
		"\nowner table game.Mine = ", "\npublic table game.Seen = ", "\ntable game.Hidden = ",
		"\npublic var game.Score = ", "\nvar game.Secret = ", "\nevent game.Move = ",
	} {
		assert.Contains(t, text, line)
	}

	want := map[string]wire.Visibility{
		"game.Seen": wire.VisibilityPublic, "game.Mine": wire.VisibilityOwner, "game.Hidden": wire.VisibilityPrivate,
		"game.Score": wire.VisibilityPublic, "game.Secret": wire.VisibilityPrivate, "game.Move": wire.VisibilityPrivate,
	}
	for name, visibility := range want {
		typ, ok := lock.Type(name)
		require.True(t, ok, name)
		assert.Equal(t, visibility, typ.Visibility, name)
	}

	parsed, err := wire.ParseLock(string(lock.Format()))
	require.NoError(t, err)
	assert.Equal(t, lock, parsed)
	assert.Empty(t, wire.Check(schema, parsed))

	_, err = wire.Bind(shard, parsed, wire.WithReflection())
	require.NoError(t, err)

	// Only a table or a var has a visibility, and a private one is not written.
	const head = "version 3\nepoch 1\n"
	for name, text := range map[string]string{
		"on a command":      head + "public command game.A = 1 {\n}\n",
		"on an event":       head + "owner event game.A = 1 {\n}\n",
		"on a struct":       head + "public struct game.V {\n}\n",
		"written private":   head + "private table game.A = 1 {\n}\n",
		"written twice":     head + "public owner table game.A = 1 {\n}\n",
		"with nothing else": head + "public\n",
	} {
		_, err := wire.ParseLock(text)
		require.ErrorIs(t, err, wire.ErrLockSyntax, name)
	}

	// A lock that differs from the shard only in a visibility is not the shard's: the boot check
	// refuses it.
	flipped, err := wire.ParseLock(strings.Replace(body(lock),
		"public table game.Seen", "table game.Seen", 1))
	require.NoError(t, err)

	_, err = wire.Bind(shard, flipped, wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrLockMismatch)
	require.ErrorContains(t, err, "visibility changed: game.Seen (private -> public)")

	// The visibility is pinned by the hash, and is no part of how a codec encodes.
	assert.NotEqual(t, lock.Hash(), flipped.Hash())

	was, ok := lock.Fingerprint("game.Seen")
	require.True(t, ok)

	now, ok := flipped.Fingerprint("game.Seen")
	require.True(t, ok)
	assert.Equal(t, was, now)
}

// TestCheckClassifiesVisibility: making a table or var private is breaking, since
// clients stop receiving it, and raises the epoch. Making one public or owner-only only adds a
// type for clients, and moving between public and owner-only changes who receives it, not how it
// is encoded: neither breaks anything.
func TestCheckClassifiesVisibility(t *testing.T) {
	t.Parallel()

	cases := []struct {
		was, now string
		breaking bool
	}{
		{"public", "", true},
		{"owner", "", true},
		{"", "public", false},
		{"", "owner", false},
		{"public", "owner", false},
		{"owner", "public", false},
	}

	for _, kind := range []string{"table", "var"} {
		for _, tc := range cases {
			name := strings.TrimSpace(tc.was+" "+kind) + " -> " + strings.TrimSpace(tc.now+" "+kind)

			before := wire.NewLock(schemaOf(t, strings.TrimSpace(tc.was+" "+kind+" game.A: N sint64")))
			schema := schemaOf(t, strings.TrimSpace(tc.now+" "+kind+" game.A: N sint64"))

			after, findings := before.Update(schema)
			require.Len(t, findings, 1, name)
			assert.Equal(t, wire.VisibilityChanged, findings[0].Change, name)
			assert.Equal(t, tc.breaking, findings[0].Breaking, name)
			assert.False(t, findings[0].Private, name)

			wantEpoch := before.Epoch
			if tc.breaking {
				wantEpoch++
			}

			assert.Equal(t, wantEpoch, after.Epoch, name)
			assert.Empty(t, wire.Check(schema, after), name)
			require.NoError(t, after.DescendsFrom(before), name)

			// Nothing on the wire moved: the field keeps its number.
			typ, ok := after.Type("game.A")
			require.True(t, ok)
			assert.Equal(t, []wire.Field{{Name: "N", Number: 1, Type: wire.TypeRef{Kind: wire.RefSint64}}},
				typ.Fields, name)
		}
	}

	before := wire.NewLock(schemaOf(t, "public table game.A: N sint64"))
	findings := wire.Check(schemaOf(t, "table game.A: N sint64"), before)
	require.Len(t, findings, 1)
	assert.Equal(t, "BREAKING: visibility changed: game.A (public -> private)", findings[0].String())
}

// TestPrivateBreakingKeepsTheEpoch: no client receives a private table or var, or a
// struct that only those hold, so a breaking change to one is breaking for the data the server
// stored, which `world gen` will not drop without being told, and not for clients: the protocol
// epoch stays. Numbers are reserved and retired as for any breaking change, so a snapshot written
// before it still loads. A change that reaches a type a client receives, before or after, raises
// the epoch.
func TestPrivateBreakingKeepsTheEpoch(t *testing.T) {
	t.Parallel()

	base := []string{
		"public table game.Health: HP sint64, At game.Vec",
		"table game.Brain: Plan game.Plan, Mood sint32, Near game.Vec",
		"struct game.Plan: Steps list<string>",
		"struct game.Vec: X double",
		"var game.Seed: Value uint64",
		"command game.Move: To game.Vec",
	}

	// edit returns base with the lines of the types given replaced.
	typeName := func(line string) string {
		head, _, _ := strings.Cut(line, ":")
		words := strings.Fields(head)

		return words[len(words)-1]
	}

	edit := func(replacements ...string) []string {
		out := slices.Clone(base)

		for _, r := range replacements {
			i := slices.IndexFunc(out, func(line string) bool { return typeName(line) == typeName(r) })
			require.GreaterOrEqual(t, i, 0, r)
			out[i] = r
		}

		return out
	}

	cases := []struct {
		name     string
		schema   []string
		want     []string
		private  bool
		retired  string
		reserved string
	}{
		{
			name:     "a private table's field retyped",
			schema:   edit("table game.Brain: Plan game.Plan, Mood sint8, Near game.Vec"),
			want:     []string{"field retyped game.Brain.Mood"},
			private:  true,
			reserved: "game.Brain",
		},
		{
			name:     "a field removed from a struct only a private table holds",
			schema:   edit("struct game.Plan: "),
			want:     []string{"field removed game.Plan.Steps"},
			private:  true,
			reserved: "game.Plan",
		},
		{
			name:     "a private var retyped",
			schema:   edit("var game.Seed: Value sint64"),
			want:     []string{"field retyped game.Seed.Value"},
			private:  true,
			reserved: "game.Seed",
		},
		{
			name: "a private table removed with the struct only it held",
			schema: []string{
				"public table game.Health: HP sint64, At game.Vec",
				"struct game.Vec: X double",
				"var game.Seed: Value uint64",
				"command game.Move: To game.Vec",
			},
			want:    []string{"type removed game.Brain", "type removed game.Plan"},
			private: true,
			retired: "game.Brain",
		},
		{
			name:     "a field retyped in a struct a private and a public type both hold",
			schema:   edit("struct game.Vec: X float"),
			want:     []string{"field retyped game.Vec.X"},
			reserved: "game.Vec",
		},
		{
			name:     "a private table made public as its field is retyped",
			schema:   edit("public table game.Brain: Plan game.Plan, Mood sint8, Near game.Vec"),
			want:     []string{"visibility changed game.Brain", "field retyped game.Brain.Mood"},
			reserved: "game.Brain",
		},
		{
			name: "a struct only a private table held, now held by a public one and retyped",
			schema: edit(
				"public table game.Health: HP sint64, At game.Vec, Plan game.Plan",
				"struct game.Plan: Steps list<sint32>",
			),
			want:     []string{"field added game.Health.Plan", "field retyped game.Plan.Steps"},
			reserved: "game.Plan",
		},
	}

	before := wire.NewLock(schemaOf(t, base...))

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			schema := schemaOf(t, tc.schema...)

			after, findings := before.Update(schema)
			assert.ElementsMatch(t, tc.want, changes(findings))
			require.True(t, wire.Breaking(findings), "`world gen` refuses it without --allow-breaking")
			assert.Equal(t, !tc.private, wire.RaisesEpoch(findings))

			for _, f := range findings {
				if f.Breaking {
					assert.Equal(t, tc.private, f.Private, f.String())
					assert.Equal(t, tc.private, strings.HasPrefix(f.String(), "BREAKING (private): "), f.String())
				}
			}

			wantEpoch := before.Epoch
			if !tc.private {
				wantEpoch++
			}

			assert.Equal(t, wantEpoch, after.Epoch)
			assert.Empty(t, wire.Check(schema, after))
			require.NoError(t, after.DescendsFrom(before), "a snapshot from before still loads")

			if tc.reserved != "" {
				typ, ok := after.Type(tc.reserved)
				require.True(t, ok)
				assert.NotEmpty(t, typ.Reserved, "the old number is never used again")
			}

			if tc.retired != "" {
				gone, _ := before.Type(tc.retired)
				assert.Contains(t, after.Retired, wire.Retired{ID: gone.ID, Name: tc.retired})
			}
		})
	}
}

// TestWithoutPrivate: the part of a lock clients use leaves out the private tables and vars, the
// timer, outbox, input and snapshotter types, and the structs only those hold. It keeps everything
// a client's type holds, even a private table, and every command and event.
func TestWithoutPrivate(t *testing.T) {
	t.Parallel()

	lock := wire.NewLock(schemaOf(t,
		"public table game.Health: HP sint64, At game.Vec, Mind game.Brain",
		"table game.Brain: Mood sint32",
		"table game.Memory: Plan game.Plan, Near game.Spot",
		"struct game.Plan: Steps list<string>",
		"struct game.Spot: X double",
		"struct game.Vec: X double",
		"var game.Seed: Value uint64",
		"public var game.Purse: Gold sint64",
		"command game.Move: To game.Spot",
		"event game.Hit: Amount sint32",
		"timers game.Later: N sint32",
		"outbox game.Mail: N sint32",
		"input game.Bell: N sint32",
		"snapshotter game.Lua:",
	))

	client := lock.WithoutPrivate()

	names := make([]string, 0, len(client.Types))
	for _, typ := range client.Types {
		names = append(names, typ.Name)
	}

	assert.Equal(t, []string{
		"game.Brain", "game.Health", "game.Hit", "game.Move", "game.Purse", "game.Spot", "game.Vec",
	}, names)
	assert.Equal(t, lock.Epoch, client.Epoch)

	// What a client is given of a type is all of it.
	health, _ := lock.Type("game.Health")
	clientHealth, ok := client.Type("game.Health")
	require.True(t, ok)
	assert.Equal(t, health, clientHealth)

	// A lock with nothing a client receives leaves nothing.
	assert.Empty(t, wire.NewLock(schemaOf(t, "table game.Brain: Mood sint32")).WithoutPrivate().Types)
}

// TestBootAcrossAVisibilityChange: a table made private stays on the server. The old lock no
// longer boots it; once `world gen` has updated the lock, under the higher epoch clients are told
// about, a row written before the change still reads.
func TestBootAcrossAVisibilityChange(t *testing.T) {
	t.Parallel()

	type Health struct{ HP int }

	shard := func(visibility world.Visibility) []world.SchemaEntry {
		return []world.SchemaEntry{tableOf[Health]("game.Health", visibility)}
	}

	before := reflectCatalog(t, shard(world.Public)...)
	written := before.Lock()
	row := encode(t, before, Health{HP: 70})

	after := shard(world.Private)

	_, err := wire.Bind(after, written, wire.WithReflection())
	require.ErrorIs(t, err, wire.ErrLockMismatch)
	require.ErrorContains(t, err, "BREAKING: visibility changed: game.Health (public -> private)")

	lock, findings := written.Update(reflectSchema(t, after...))
	require.True(t, wire.RaisesEpoch(findings))
	require.Equal(t, written.Epoch+1, lock.Epoch)
	require.NoError(t, lock.CheckLineage(written))

	updated, err := wire.Bind(after, lock, wire.WithReflection())
	require.NoError(t, err)
	assert.Equal(t, Health{HP: 70}, decode[Health](t, updated, row))
}
