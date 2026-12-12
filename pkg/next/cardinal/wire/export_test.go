package wire

import (
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// The random-schema tests build struct types with reflect.StructOf, which have no names. These
// variants name an anonymous struct after the place it is found, which the real ones refuse.

// ReflectAnonymous is Reflect for types that hold anonymous structs.
func ReflectAnonymous(entries []cardinal.SchemaEntry) (Schema, error) {
	schema, _, err := reflectDecls(entries, true)
	return schema, err
}

// BindAnonymous is Bind for types that hold anonymous structs.
func BindAnonymous(entries []cardinal.SchemaEntry, lock *Lock, generated ...Generated) (*Catalog, error) {
	return bind(entries, lock, generated, true)
}

// DecodeStored decodes the way a snapshot's rows are decoded: without checking strings.
func (c *RowCodec) DecodeStored(b []byte, p unsafe.Pointer) error {
	return c.decodeStored(b, p)
}

// The NaN the encoder writes, for each width.
const (
	CanonicalNaN32 = canonicalNaN32
	CanonicalNaN64 = canonicalNaN64
)

// DescendsFrom reports, as a nil error, that data written under old reads the same under l.
func (l *Lock) DescendsFrom(old *Lock) error {
	return l.descendsFrom(old)
}
