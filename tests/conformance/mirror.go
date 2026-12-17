package conformance

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/wire"
)

// MirrorState returns what a [sync.Mirror] holds as canonical JSON, in the form of the
// "state" member of a corpus expectation: ready, tick, the tables that have rows and every
// singleton. A client in another language that writes its state the same way can be compared
// with a Go mirror of the same session byte for byte.
func MirrorState(cat *wire.Catalog, lock *wire.Lock, m *sync.Mirror) string {
	tables := make(map[uint32]map[world.Entity]string)
	singletons := make(map[uint32]string)

	for _, entry := range cat.Entries() {
		switch entry.Kind { //nolint:exhaustive // only components and singletons belong to mirror state
		case wire.KindComponent:
			rows := make(map[world.Entity]string)
			for e, row := range m.Rows(entry.ID) {
				rows[e] = valueJSON(lock, entry, reflect.NewAt(entry.Type, row).Elem())
			}

			if len(rows) > 0 {
				tables[entry.ID] = rows
			}
		case wire.KindSingleton:
			value := reflect.NewAt(entry.Type, m.Singleton(entry.ID)).Elem()
			singletons[entry.ID] = valueJSON(lock, entry, value)
		}
	}

	var b strings.Builder
	writeStateJSON(&b, m.Ready(), uint64(m.Tick()), cat, tables, singletons)

	return b.String()
}

// writeStateJSON writes canonical state JSON: tables with rows in ascending type-ID and entity
// order, followed by singletons in ascending type-ID order.
func writeStateJSON(
	b *strings.Builder,
	ready bool,
	tick uint64,
	cat *wire.Catalog,
	tables map[uint32]map[world.Entity]string,
	singletons map[uint32]string,
) {
	fmt.Fprintf(b, `{"ready":%t,"tick":"%d","tables":{`, ready, tick)

	first := true

	for _, id := range slices.Sorted(maps.Keys(tables)) {
		rows := tables[id]
		if len(rows) == 0 {
			continue
		}

		if !first {
			b.WriteByte(',')
		}

		first = false
		entry, _ := cat.ByID(id)
		b.WriteString(quoted(entry.Name) + ":{")

		for i, e := range slices.Sorted(maps.Keys(rows)) {
			if i > 0 {
				b.WriteByte(',')
			}

			fmt.Fprintf(b, `"%d":%s`, uint64(e), rows[e])
		}

		b.WriteByte('}')
	}

	b.WriteString(`},"singletons":{`)

	for i, id := range slices.Sorted(maps.Keys(singletons)) {
		if i > 0 {
			b.WriteByte(',')
		}

		entry, _ := cat.ByID(id)
		b.WriteString(quoted(entry.Name) + ":" + singletons[id])
	}

	b.WriteString("}}")
}

// valueJSON returns the canonical JSON of a value of a registered type.
func valueJSON(lock *wire.Lock, entry wire.Entry, v reflect.Value) string {
	t, _ := lock.Type(entry.Name)
	w := &jsonWriter{lock: lock}

	w.message(t, v)

	return w.String()
}
