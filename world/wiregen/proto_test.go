package wiregen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/argus-labs/world-engine/tests/fixtures/combat"
	"github.com/argus-labs/world-engine/tests/fixtures/kitchen"
	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"
)

// normalize puts a message description in an order that does not depend on who wrote it, and
// drops what a compiler adds that the generator's own description leaves to defaults.
func normalize(msg *descriptorpb.DescriptorProto) {
	for _, f := range msg.GetField() {
		f.JsonName = nil
	}

	slices.SortFunc(msg.GetNestedType(), func(x, y *descriptorpb.DescriptorProto) int {
		return strings.Compare(x.GetName(), y.GetName())
	})

	for _, nested := range msg.GetNestedType() {
		normalize(nested)
	}
}

// TestProtoSourceIsItsDescription: the .proto text `world gen` writes, compiled by a stock
// protobuf compiler, is exactly the description the codec tests check the wire bytes against. The
// SDKs are generated from the text, so this is what ties them to those tests. It needs buf on the
// PATH and is skipped without it.
func TestProtoSourceIsItsDescription(t *testing.T) {
	t.Parallel()

	buf, err := exec.LookPath("buf")
	if err != nil {
		t.Skip("buf is not installed")
	}

	const priced = `version 1
epoch 1

component shop.Priced = 1 {
  Price fixed = 1
  reserved 2 Old
  Owner entity = 3
  Prices list<fixed> = 4
  ByOwner map<entity,fixed> = 5
  Grid array<2,array<3,fixed>> = 6
}

retired 2 shop.Gone
`

	const shadowedMaps = `version 1
epoch 1

struct shop.ItemsEntry {
  Count sint32 = 1
}

event shop.Bag = 1 {
  Items map<string,sint32> = 1
  Extra shop.ItemsEntry = 2
  Grid list<map<string,shop.ItemsEntry>> = 3
  Nested map<string,map<string,shop.ItemsEntry>> = 4
}
`

	locks := map[string]string{
		"kitchen":  kitchen.WireLock(),
		"combat":   combat.WireLock(),
		"shop":     priced,
		"shadowed": shadowedMaps,
	}
	for name, lockText := range locks {
		pkg := name
		if name == "shadowed" {
			pkg = "shop"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lock, err := wire.ParseLock(lockText)
			require.NoError(t, err)

			file, err := wiregen.Proto(lock, pkg)
			require.NoError(t, err)

			dir := t.TempDir()
			image := filepath.Join(dir, "image.binpb")
			require.NoError(t, os.WriteFile(filepath.Join(dir, file.Name), file.Format(), 0o600))

			out, err := exec.CommandContext(t.Context(), buf, "build", dir, "--exclude-source-info", "-o", image).
				CombinedOutput()
			require.NoError(t, err, "buf does not accept the generated .proto:\n%s", out)

			raw, err := os.ReadFile(image)
			require.NoError(t, err)

			var set descriptorpb.FileDescriptorSet

			require.NoError(t, proto.Unmarshal(raw, &set))
			require.Len(t, set.GetFile(), 1)

			compiled, described := set.GetFile()[0], file.Descriptor()
			require.Len(t, compiled.GetMessageType(), len(described.GetMessageType()))
			assert.Equal(t, described.GetPackage(), compiled.GetPackage())
			assert.Equal(t, described.GetSyntax(), compiled.GetSyntax())

			for i, want := range described.GetMessageType() {
				got := compiled.GetMessageType()[i]

				normalize(want)
				normalize(got)

				if !proto.Equal(want, got) {
					assert.Equal(t, want.String(), got.String(), "message %s", want.GetName())
				}
			}
		})
	}
}

// TestProtoScalars: the wire types the SDKs see for the two that keep their own name in a lock.
func TestProtoScalars(t *testing.T) {
	t.Parallel()

	lock, err := wire.ParseLock(
		"version 1\nepoch 1\n\nevent shop.Sale = 1 {\n  Price fixed = 1\n  Buyer entity = 2\n}\n",
	)
	require.NoError(t, err)

	file, err := wiregen.Proto(lock, "shop")
	require.NoError(t, err)
	assert.Contains(t, string(file.Format()), "  sfixed64 Price = 1;\n  fixed64 Buyer = 2;\n")

	fields := file.Descriptor().GetMessageType()[0].GetField()
	assert.Equal(t, descriptorpb.FieldDescriptorProto_TYPE_SFIXED64, fields[0].GetType())
	assert.Equal(t, descriptorpb.FieldDescriptorProto_TYPE_FIXED64, fields[1].GetType())

	_, err = wiregen.Proto(lock, "not a package")
	require.ErrorIs(t, err, wiregen.ErrProto)

	// Names a protobuf compiler would refuse are refused here, with the reason.
	clash, err := wire.ParseLock(
		"version 1\nepoch 1\n\nevent shop.Sale = 1 {\n  Unit_Price fixed = 1\n  UnitPrice fixed = 2\n}\n",
	)
	require.NoError(t, err)

	_, err = wiregen.Proto(clash, "shop")
	require.ErrorIs(t, err, wiregen.ErrProto)
	require.ErrorContains(t, err, "JSON name")

	mapClash, err := wire.ParseLock(`version 1
epoch 1

event shop.Bag = 1 {
  Items map<string,sint32> = 1
  ItemsEntry sint32 = 2
}
`)
	require.NoError(t, err)

	_, err = wiregen.Proto(mapClash, "shop")
	require.ErrorIs(t, err, wiregen.ErrProto)
	require.ErrorContains(t, err, "map entry")

	shadowed, err := wire.ParseLock(`version 1
epoch 1

struct shop.ItemsEntry {
  Count sint32 = 1
}

event shop.Bag = 1 {
  Items map<string,sint32> = 1
  Extra shop.ItemsEntry = 2
  Grid list<map<string,shop.ItemsEntry>> = 3
  Nested map<string,map<string,shop.ItemsEntry>> = 4
}
`)
	require.NoError(t, err)

	file, err = wiregen.Proto(shadowed, "shop")
	require.NoError(t, err)

	formatted := string(file.Format())
	assert.Contains(t, formatted, "  .shop.ItemsEntry Extra = 2;\n")
	assert.Contains(t, formatted, "    map<string, .shop.ItemsEntry> Items = 1;\n")
	assert.Equal(t, 2, strings.Count(formatted, "    map<string, .shop.ItemsEntry> Items = 1;\n"))
}
