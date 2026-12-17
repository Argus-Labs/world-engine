package micro_test

import (
	"testing"

	"github.com/argus-labs/world-engine/internal/micro"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAddress(t *testing.T) {
	t.Parallel()

	t.Run("valid address", func(t *testing.T) {
		t.Parallel()

		addr, err := micro.ParseAddress("example.gameplay-usw1-3")
		require.NoError(t, err)
		assert.Equal(t, "example", addr.GetProject())
		assert.Equal(t, "gameplay-usw1-3", addr.GetServiceId())
		assert.Equal(t, "example.gameplay-usw1-3", micro.String(addr))
		assert.Equal(t, "example.gameplay-usw1-3.inbox.other", micro.Endpoint(addr, "inbox.other"))
	})

	for _, bad := range []string{
		"",
		"example",
		".",
		"example.",
		".gameplay",
		"a.b.c",
		"..",
	} {
		t.Run("rejects "+bad, func(t *testing.T) {
			t.Parallel()

			_, err := micro.ParseAddress(bad)
			require.ErrorIs(t, err, micro.ErrInvalidAddress)
		})
	}
}
