// Package maprange is the fixture of the maprange analyzer.
package maprange

import (
	"maps"
	"reflect"
	"slices"
	"sort"
	"sync"
)

type inventory map[string]int

func ranges(m map[string]int, inv inventory, nested map[int]map[int]bool) int {
	total := 0

	for k, v := range m { // want `range over a map visits keys in a different order on every run`
		total += len(k) + v
	}

	for k := range inv { // want `range over a map visits keys in a different order on every run`
		total += len(k)
	}

	for range m { // want `range over a map visits keys in a different order on every run`
		total++
	}

	for _, inner := range nested { // want `range over a map visits keys in a different order on every run`
		for k := range inner { // want `range over a map visits keys in a different order on every run`
			total += k
		}
	}

	return total
}

// Slices, arrays, strings, integers and functions iterate in a defined order: no diagnostics.
func ordered(xs []int, text string, seq func(func(int) bool)) int {
	total := 0

	for _, x := range xs {
		total += x
	}

	for i := range text {
		total += i
	}

	for i := range 10 {
		total += i
	}

	for x := range seq {
		total += x
	}

	return total
}

// The two shapes the analyzer accepts as sorted.
func sorted(m map[string]int, weights map[int]float64) int {
	total := 0

	for _, k := range slices.Sorted(maps.Keys(m)) {
		total += m[k]
	}

	for _, v := range slices.Sorted(maps.Values(m)) {
		total += v
	}

	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	ids := make([]int, 0, len(weights))
	for id := range weights {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	var values []float64
	for _, w := range weights {
		values = append(values, w)
	}
	sort.Float64s(values)

	return total + len(keys) + len(ids) + len(values)
}

// Close to the accepted shapes, but not provably sorted.
func almostSorted(m map[string]int, other []string) []string {
	var keys []string
	for k := range m { // want `range over a map visits keys in a different order on every run`
		keys = append(keys, k)
	}
	// Not sorted at all.

	var late []string
	for k := range m { // want `range over a map visits keys in a different order on every run`
		late = append(late, k)
	}
	keys = append(keys, late...)
	sort.Strings(late) // too late: late was already used

	var wrong []string
	for k := range m { // want `range over a map visits keys in a different order on every run`
		wrong = append(wrong, k)
	}
	sort.Strings(other) // sorts another slice

	var custom []string
	for k := range m { // want `range over a map visits keys in a different order on every run`
		custom = append(custom, k)
	}
	sort.Slice(custom, func(i, j int) bool { return len(custom[i]) < len(custom[j]) }) // ties stay in map order

	var busy []string
	for k, v := range m { // want `range over a map visits keys in a different order on every run`
		busy = append(busy, k)
		_ = v
	}
	sort.Strings(busy)

	var doubled []string
	for k := range m { // want `range over a map visits keys in a different order on every run`
		doubled = append(doubled, k+k)
	}
	sort.Strings(doubled)

	return slices.Concat(keys, wrong, custom, busy, doubled)
}

// Map order through an iterator, through reflection and through sync.Map.
func iterators(m map[string]int, shared *sync.Map) []string {
	var out []string

	for k := range maps.Keys(m) { // want `maps\.Keys yields entries in a different order on every run`
		out = append(out, k)
	}

	out = append(out, slices.Collect(maps.Keys(m))...) // want `maps\.Keys yields entries in a different order on every run`

	for _, v := range slices.Collect(maps.Values(m)) { // want `maps\.Values yields entries in a different order on every run`
		_ = v
	}

	for k, v := range maps.All(m) { // want `maps\.All yields entries in a different order on every run`
		_, _ = k, v
	}

	// Explicit multi-type-arg generic instantiations are also caught, unless wrapped in slices.Sorted.
	for k := range maps.Keys[map[string]int, string](m) { // want `maps\.Keys yields entries in a different order on every run`
		out = append(out, k)
	}

	for k, v := range maps.All[map[string]int, string, int](m) { // want `maps\.All yields entries in a different order on every run`
		_, _ = k, v
	}

	for _, k := range slices.Sorted[string](maps.Keys[map[string]int, string](m)) {
		out = append(out, k)
	}

	byLength := slices.SortedFunc(maps.Keys(m), func(a, b string) int { return len(a) - len(b) }) // want `maps\.Keys yields entries`

	for _, key := range reflect.ValueOf(m).MapKeys() { // want `reflect MapKeys visits map entries in a different order on every run`
		out = append(out, key.String())
	}

	iter := reflect.ValueOf(m).MapRange() // want `reflect MapRange visits map entries in a different order on every run`
	_ = iter

	shared.Range(func(key, _ any) bool { // want `sync\.Map\.Range visits entries in a different order on every run`
		return key != nil
	})

	return append(out, byLength...)
}

// The maps functions that do not expose an order are fine. maps.All is reported even when its
// entries go straight back into a map: the analyzer does not follow where an iterator ends up.
func mapHelpers(m map[string]int) map[string]int {
	clone := maps.Clone(m)
	maps.Copy(clone, m)

	if maps.Equal(clone, m) {
		delete(clone, "x")
	}

	return maps.Collect(maps.All(clone)) // want `maps\.All yields entries in a different order on every run`
}

func generic[M ~map[K]V, K comparable, V any](m M) int {
	n := 0
	for range m { // want `range over a map visits keys in a different order on every run`
		n++
	}

	return n
}

// The escape hatch: the documented marker for a loop whose result does not depend on order.
func allowed(m map[string]int) int {
	total := 0

	//world:allow maprange a sum does not depend on the order of its terms
	for _, v := range m {
		total += v
	}

	for k := range m { //world:allow maprange deleting every entry leaves the same map in any order
		delete(m, k)
	}

	//world:allow maprange
	for _, v := range m { // want `range over a map visits keys in a different order on every run`
		total += v
	}

	return total
}
