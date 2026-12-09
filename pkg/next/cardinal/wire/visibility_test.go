package wire_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// TestLockRecordsVisibility: the lock writes the visibility of each component and singleton that
// clients receive in front of its kind, and a private one, the core's default, bare. The mark
// survives the text form, belongs to components and singletons only, and is part of the schema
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

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("game",
		cardinal.Component[Seen](cardinal.Public),
		cardinal.Component[Mine](cardinal.Owner),
		cardinal.Component[Hidden](),
		cardinal.Singleton[Score](cardinal.Public),
		cardinal.Singleton[Secret](cardinal.Private),
		cardinal.Event[Move](),
	))
	require.NoError(t, err)

	schema, err := wire.Reflect(shard.Schema())
	require.NoError(t, err)

	lock := wire.NewLock(schema)
	text := body(lock)

	for _, line := range []string{
		"\nowner component game.Mine = ", "\npublic component game.Seen = ", "\ncomponent game.Hidden = ",
		"\npublic singleton game.Score = ", "\nsingleton game.Secret = ", "\nevent game.Move = ",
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

	_, err = wire.Bind(shard.Schema(), parsed)
	require.NoError(t, err)

	// Only a component or a singleton has a visibility, and a private one is not written.
	const head = "version 1\nepoch 1\n"
	for name, text := range map[string]string{
		"on a command":      head + "public command game.A = 1 {\n}\n",
		"on an event":       head + "owner event game.A = 1 {\n}\n",
		"on a struct":       head + "public struct game.V {\n}\n",
		"written private":   head + "private component game.A = 1 {\n}\n",
		"written twice":     head + "public owner component game.A = 1 {\n}\n",
		"with nothing else": head + "public\n",
	} {
		_, err := wire.ParseLock(text)
		require.ErrorIs(t, err, wire.ErrLockSyntax, name)
	}

	// A lock that differs from the shard only in a visibility is not the shard's: the boot check
	// refuses it.
	flipped, err := wire.ParseLock(strings.Replace(string(lock.Format()),
		"public component game.Seen", "component game.Seen", 1))
	require.NoError(t, err)

	_, err = wire.Bind(shard.Schema(), flipped)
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

// TestCheckClassifiesVisibility: making a component or singleton private is breaking, since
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

	for _, kind := range []string{"component", "singleton"} {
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

	before := wire.NewLock(schemaOf(t, "public component game.A: N sint64"))
	findings := wire.Check(schemaOf(t, "component game.A: N sint64"), before)
	require.Len(t, findings, 1)
	assert.Equal(t, "BREAKING: visibility changed: game.A (public -> private)", findings[0].String())
}

// TestPrivateBreakingKeepsTheEpoch: no client receives a private component or singleton, or a
// struct that only those hold, so a breaking change to one is breaking for the data the server
// stored, which `world gen` will not drop without being told, and not for clients: the protocol
// epoch stays. Numbers are reserved and retired as for any breaking change, so a snapshot written
// before it still loads. A change that reaches a type a client receives, before or after, raises
// the epoch.
func TestPrivateBreakingKeepsTheEpoch(t *testing.T) {
	t.Parallel()

	base := []string{
		"public component game.Health: HP sint64, At game.Vec",
		"component game.Brain: Plan game.Plan, Mood sint32, Near game.Vec",
		"struct game.Plan: Steps list<string>",
		"struct game.Vec: X double",
		"singleton game.Seed: Value uint64",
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
			name:     "a private component's field retyped",
			schema:   edit("component game.Brain: Plan game.Plan, Mood sint8, Near game.Vec"),
			want:     []string{"field retyped game.Brain.Mood"},
			private:  true,
			reserved: "game.Brain",
		},
		{
			name:     "a field removed from a struct only a private component holds",
			schema:   edit("struct game.Plan: "),
			want:     []string{"field removed game.Plan.Steps"},
			private:  true,
			reserved: "game.Plan",
		},
		{
			name:     "a private singleton retyped",
			schema:   edit("singleton game.Seed: Value sint64"),
			want:     []string{"field retyped game.Seed.Value"},
			private:  true,
			reserved: "game.Seed",
		},
		{
			name: "a private component removed with the struct only it held",
			schema: []string{
				"public component game.Health: HP sint64, At game.Vec",
				"struct game.Vec: X double",
				"singleton game.Seed: Value uint64",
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
			name:     "a private component made public as its field is retyped",
			schema:   edit("public component game.Brain: Plan game.Plan, Mood sint8, Near game.Vec"),
			want:     []string{"visibility changed game.Brain", "field retyped game.Brain.Mood"},
			reserved: "game.Brain",
		},
		{
			name: "a struct only a private component held, now held by a public one and retyped",
			schema: edit(
				"public component game.Health: HP sint64, At game.Vec, Plan game.Plan",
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

// TestWithoutPrivate: the part of a lock clients receive leaves out the private components and
// singletons and the structs only they hold, and keeps everything a client's type holds, even a
// private component, and every message kind.
func TestWithoutPrivate(t *testing.T) {
	t.Parallel()

	lock := wire.NewLock(schemaOf(t,
		"public component game.Health: HP sint64, At game.Vec, Mind game.Brain",
		"component game.Brain: Mood sint32",
		"component game.Memory: Plan game.Plan, Near game.Spot",
		"struct game.Plan: Steps list<string>",
		"struct game.Spot: X double",
		"struct game.Vec: X double",
		"singleton game.Seed: Value uint64",
		"owner singleton game.Purse: Gold sint64",
		"command game.Move: To game.Spot",
		"event game.Hit: Amount sint32",
		"queue game.Later: N sint32",
		"outbox game.Mail: N sint32",
		"signal game.Bell: N sint32",
	))

	client := lock.WithoutPrivate()

	names := make([]string, 0, len(client.Types))
	for _, typ := range client.Types {
		names = append(names, typ.Name)
	}

	assert.Equal(t, []string{
		"game.Bell", "game.Brain", "game.Health", "game.Hit", "game.Later", "game.Mail", "game.Move",
		"game.Purse", "game.Spot", "game.Vec",
	}, names)
	assert.Equal(t, lock.Epoch, client.Epoch)

	// What a client is given of a type is all of it.
	health, _ := lock.Type("game.Health")
	clientHealth, ok := client.Type("game.Health")
	require.True(t, ok)
	assert.Equal(t, health, clientHealth)

	// A lock with nothing a client receives leaves nothing.
	assert.Empty(t, wire.NewLock(schemaOf(t, "component game.Brain: Mood sint32")).WithoutPrivate().Types)
}

// TestBootAcrossAVisibilityChange: a table made private stays on the server. Once `world gen`
// has updated the lock, a snapshot written before the change loads with every row, under the
// higher epoch clients are told about.
func TestBootAcrossAVisibilityChange(t *testing.T) {
	t.Parallel()

	type Health struct{ HP int }

	module := func(visibility cardinal.Visibility) *cardinal.Shard {
		shard, err := cardinal.NewShard(cardinal.ShardOptions{},
			cardinal.Module("game", cardinal.Component[Health](visibility), cardinal.System[bootSystem]()))
		require.NoError(t, err)

		return shard
	}

	before := module(cardinal.Public)

	alice, err := before.Spawn("p:alice", Health{HP: 70})
	require.NoError(t, err)

	written, catalog := bindShard(t, before)

	data, err := wire.EncodeState(catalog, before.View())
	require.NoError(t, err)

	after := module(cardinal.Private)

	_, err = wire.Bind(after.Schema(), written)
	require.ErrorIs(t, err, wire.ErrLockMismatch)
	require.ErrorContains(t, err, "BREAKING: visibility changed: game.Health (public -> private)")

	schema, err := wire.Reflect(after.Schema())
	require.NoError(t, err)

	lock, findings := written.Update(schema)
	require.True(t, wire.RaisesEpoch(findings))
	require.Equal(t, written.Epoch+1, lock.Epoch)

	updated, err := wire.Bind(after.Schema(), lock)
	require.NoError(t, err)

	snapshot, err := wire.DecodeStateFrom(updated, data, written)
	require.NoError(t, err)
	require.NoError(t, after.Load(snapshot))

	got, ok := cardinal.Get[Health](after, alice)
	require.True(t, ok)
	assert.Equal(t, Health{HP: 70}, got)
}
