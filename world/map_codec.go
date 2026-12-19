package world

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/vmihailenco/msgpack/v5"
)

const mapDecodePreallocCap = 4096

var (
	_ msgpack.CustomEncoder = (*Map[int, int])(nil)
	_ msgpack.CustomDecoder = (*Map[int, int])(nil)
)

// EncodeMsgpack writes live entries in deterministic insertion order as a MessagePack map.
// Tombstoned entries are omitted so uncompacted and compacted maps produce identical bytes.
func (m *Map[K, V]) EncodeMsgpack(enc *msgpack.Encoder) error {
	if m == nil {
		return enc.EncodeNil()
	}

	if err := enc.EncodeMapLen(m.live); err != nil {
		return fmt.Errorf("world: encode map length: %w", err)
	}

	var (
		k K
		v V
	)

	kv := reflect.ValueOf(&k).Elem()
	vv := reflect.ValueOf(&v).Elem()

	for i := range m.len {
		e := m.entry(i)
		if e.dead {
			continue
		}

		k = e.key
		v = e.val

		if err := enc.EncodeValue(kv); err != nil {
			return fmt.Errorf("world: encode map key: %w", err)
		}

		if err := enc.EncodeValue(vv); err != nil {
			return fmt.Errorf("world: encode map value: %w", err)
		}
	}

	return nil
}

// DecodeMsgpack clears m and restores entries from dec in exact wire order.
// It works on both pre-allocated maps (preserving the pointer for commit hooks) and freshly
// allocated zero-value maps.
func (m *Map[K, V]) DecodeMsgpack(dec *msgpack.Decoder) error {
	if m == nil {
		return errors.New("world: decode into nil Map")
	}

	n, err := dec.DecodeMapLen()
	if err != nil {
		return fmt.Errorf("world: decode map length: %w", err)
	}

	if n < -1 {
		return fmt.Errorf("world: invalid map length %d", n)
	}

	m.Clear()

	if n <= 0 {
		if m.index == nil {
			m.index = make(map[K]int)
		}

		return nil
	}

	if m.index == nil {
		m.index = make(map[K]int, min(n, mapDecodePreallocCap))
	}

	for range n {
		var pair mapEntry[K, V]

		if err := dec.DecodeValue(reflect.ValueOf(&pair.key).Elem()); err != nil {
			return fmt.Errorf("world: decode map key: %w", err)
		}

		if err := dec.DecodeValue(reflect.ValueOf(&pair.val).Elem()); err != nil {
			return fmt.Errorf("world: decode map value: %w", err)
		}

		m.Set(pair.key, pair.val)
	}

	return nil
}
