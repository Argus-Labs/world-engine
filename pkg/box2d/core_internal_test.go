// Ported to Go from Box2D v3.2.0 (https://github.com/erincatto/box2d) — file src/core.c, src/core.h, include/box2d/base.h.

package box2d

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHash_GoldenValues(t *testing.T) {
	t.Parallel()

	require.Equal(t, uint32(5381), Hash(HashInit, []byte{}))
	require.Equal(t, uint32(177670), Hash(HashInit, []byte("a")))
	require.Equal(t, uint32(261238937), Hash(HashInit, []byte("hello")))
	require.Equal(t, uint32(279393645), Hash(HashInit, []byte("world")))

	// Chained hash: feed "hello" then "world" should equal hashing "helloworld".
	h := Hash(HashInit, []byte("hello"))
	require.Equal(t, Hash(HashInit, []byte("helloworld")), Hash(h, []byte("world")))
}
