package testutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSeed(t *testing.T) {
	t.Parallel()

	require.Equal(t, uint64(123), parseSeed("123"))
	require.Equal(t, uint64(0x18b496a8d6c33373), parseSeed("0x18b496a8d6c33373"))

	assert.Panics(t, func() { parseSeed("not-a-seed") })
	assert.Panics(t, func() { parseSeed("-1") })
}
