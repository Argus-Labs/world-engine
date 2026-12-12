package golden

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// MirrorState returns what a [replica.Mirror] holds as canonical JSON, in the form of the
// "state" member of a corpus expectation: ready, tick, the tables that have rows and every
// singleton. A client in another language that writes its state the same way can be compared
// with a Go mirror of the same session byte for byte.
func MirrorState(cat *wire.Catalog, lock *wire.Lock, m *replica.Mirror) string {
	var b strings.Builder

	fmt.Fprintf(&b, `{"ready":%t,"tick":"%d","tables":{`, m.Ready(), uint64(m.Tick()))

	entries := slices.Clone(cat.Entries())
	slices.SortFunc(entries, func(a, b wire.Entry) int { return cmp.Compare(a.ID, b.ID) })

	first := true

	for i := range entries {
		entry := &entries[i]
		if entry.Kind != wire.KindComponent {
			continue
		}

		rows := make(map[cardinal.Entity]string)
		for e, row := range m.Rows(entry.ID) {
			rows[e] = valueJSON(lock, entry, reflect.NewAt(entry.Type, row).Elem())
		}

		if len(rows) == 0 {
			continue
		}

		if !first {
			b.WriteByte(',')
		}

		first = false

		b.WriteString(quoted(entry.Name) + ":{")

		for j, e := range slices.Sorted(maps.Keys(rows)) {
			if j > 0 {
				b.WriteByte(',')
			}

			fmt.Fprintf(&b, `"%d":%s`, uint64(e), rows[e])
		}

		b.WriteByte('}')
	}

	b.WriteString(`},"singletons":{`)

	first = true

	for i := range entries {
		entry := &entries[i]
		if entry.Kind != wire.KindSingleton {
			continue
		}

		if !first {
			b.WriteByte(',')
		}

		first = false

		value := reflect.NewAt(entry.Type, m.Singleton(entry.ID)).Elem()
		b.WriteString(quoted(entry.Name) + ":" + valueJSON(lock, entry, value))
	}

	b.WriteString("}}")

	return b.String()
}

// valueJSON returns the canonical JSON of a value of a registered type.
func valueJSON(lock *wire.Lock, entry *wire.Entry, v reflect.Value) string {
	t, _ := lock.Type(entry.Name)
	w := &jsonWriter{lock: lock}

	w.message(t, v)

	return w.String()
}
