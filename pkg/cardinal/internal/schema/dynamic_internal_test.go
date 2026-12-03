package schema

import (
	"reflect"
	"testing"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/stretchr/testify/assert"
	"github.com/vmihailenco/msgpack/v5"
)

type planned struct {
	inner // embedded, so msgpack encodes its exported fields inline

	hidden  any //nolint:unused // Present only for the walk to skip.
	Shown   any
	Skipped any `msgpack:"-"`
	Count   int
}

type inner struct{ Value any }

type encodesByPointer struct{ Value any }

func (*encodesByPointer) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeNil() }

type encodesByValue struct{ Value any }

func (encodesByValue) EncodeMsgpack(e *msgpack.Encoder) error { return e.EncodeNil() }

// The walk must read exactly what msgpack encodes field by field. This checks the plan itself, so a
// broken filter fails here on one CPU and without -race, where the concurrent tests may miss it.
func TestPlanWalkReadsOnlyWhatMsgpackEncodes(t *testing.T) {
	t.Parallel()

	p := planWalk(reflect.TypeFor[planned]())
	if assert.NotNil(t, p) {
		var indices []int
		for _, f := range p.fields {
			indices = append(indices, f.index)
		}

		assert.Equal(t, []int{0, 2}, indices, "only the embedded inner and Shown")
	}

	for _, typ := range []reflect.Type{
		reflect.TypeFor[encodesByPointer](),
		reflect.TypeFor[*encodesByPointer](),
		reflect.TypeFor[encodesByValue](),
		reflect.TypeFor[*encodesByValue](),
		reflect.TypeFor[struct{ hidden map[string]any }](),
		reflect.TypeFor[msgpack.CustomEncoder](), // an interface msgpack encodes through its method
		reflect.TypeFor[[]int](),
	} {
		assert.Nil(t, planWalk(typ), "%s", typ)
	}

	// The immutable containers encode themselves, but keep their items in unexported fields.
	assert.NotNil(t, planWalk(reflect.TypeFor[immutable.Slice[any]]()))
	assert.NotNil(t, planWalk(reflect.TypeFor[immutable.Map[string, any]]()))
}
