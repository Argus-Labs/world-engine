package immutable

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// TestErased_HeadersDoNotDependOnElementTypes pins what erased.go relies on: the header and the
// nodes of a Slice and of a Map are laid out the same whatever they hold, so reading any of them
// through the erased instantiation reads the right fields.
func TestErased_HeadersDoNotDependOnElementTypes(t *testing.T) {
	t.Parallel()

	type wide struct {
		Words [5]uint64
		Name  string
		Flag  bool
	}

	var (
		es erasedSlice
		ws Slice[wide]
		en erasedNode
		wn vnode[wide]
		em erasedMap
		wm Map[string, wide]
		eo erasedMapNode
		wo mnode[string, wide]
	)

	require.Equal(t, unsafe.Sizeof(es), unsafe.Sizeof(ws))
	require.Equal(t, unsafe.Offsetof(es.root), unsafe.Offsetof(ws.root))
	require.Equal(t, unsafe.Offsetof(es.tail), unsafe.Offsetof(ws.tail))
	require.Equal(t, unsafe.Offsetof(es.n), unsafe.Offsetof(ws.n))
	require.Equal(t, unsafe.Offsetof(es.shift), unsafe.Offsetof(ws.shift))

	require.Equal(t, unsafe.Sizeof(en), unsafe.Sizeof(wn))
	require.Equal(t, unsafe.Offsetof(en.kids), unsafe.Offsetof(wn.kids))
	require.Equal(t, unsafe.Offsetof(en.items), unsafe.Offsetof(wn.items))

	require.Equal(t, unsafe.Sizeof(em), unsafe.Sizeof(wm))
	require.Equal(t, unsafe.Offsetof(em.one), unsafe.Offsetof(wm.one))
	require.Equal(t, unsafe.Offsetof(em.root), unsafe.Offsetof(wm.root))
	require.Equal(t, unsafe.Offsetof(em.n), unsafe.Offsetof(wm.n))

	require.Equal(t, unsafe.Sizeof(eo), unsafe.Sizeof(wo))
	require.Equal(t, unsafe.Offsetof(eo.keys), unsafe.Offsetof(wo.keys))
	require.Equal(t, unsafe.Offsetof(eo.kids), unsafe.Offsetof(wo.kids))
	require.Equal(t, unsafe.Offsetof(eo.chunks), unsafe.Offsetof(wo.chunks))
}
