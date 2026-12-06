// This file is the "Full example" of the Slice section of README.md, which shows everything below
// the package clause. TestReadme_FullExamplesAreTheCompiledFiles holds the two together, and
// TestReadme_InventoryExample runs the system: change the README and this file as one.

package immutable_test

import (
	"cmp"
	"log/slog"

	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

type Item struct {
	ID  string
	Qty int
}

type Inventory struct {
	Items  immutable.Slice[Item]
	Recent immutable.Slice[string] // IDs picked up, newest last
}

type Pickup struct{ Item Item }

type InventoryChanged struct {
	IDs    immutable.Slice[string] // biggest stack first
	Sorted immutable.Slice[string] // A to Z
	Newest immutable.Slice[string] // newest pickup first
	Total  int
}

// NewInventory starts every player with a map.
func NewInventory() Inventory {
	return Inventory{Items: immutable.SliceOf(Item{ID: "map", Qty: 1})} // SliceOf
}

// InventoryModule registers the types and the system. Each is named after the module and itself:
// "inventory.Pickup".
func InventoryModule() cardinal.ModuleDef {
	return cardinal.Module("inventory",
		cardinal.Component[Inventory](),
		cardinal.Command[Pickup](),
		cardinal.Event[InventoryChanged](),
		cardinal.System[InventorySystem](),
	)
}

type InventorySystem struct {
	Pickups     cardinal.Cmds[Pickup]
	Inventories cardinal.Write[Inventory]
	Changed     cardinal.Emit[InventoryChanged]
	Log         cardinal.Log
}

func (s InventorySystem) Run(cardinal.Tick) {
	var pickups []Item

	s.Pickups.Each(func(cmd cardinal.Cmd[Pickup]) error {
		pickups = append(pickups, cmd.Body.Item)

		return nil
	})

	for e, inv := range s.Inventories.All() { // inv is a copy: nothing below reaches the table until Set
		// Plain assignment: free copies that the edits below never touch.
		oldItems, oldRecent := inv.Items, inv.Recent

		for _, p := range pickups {
			// Stack onto an existing item, or add a new one.
			if i := inv.Items.IndexFunc(func(it Item) bool { return it.ID == p.ID }); i >= 0 { // IndexFunc
				it := inv.Items.At(i) // At: a copy of the element
				it.Qty += p.Qty
				inv.Items.Set(i, it) // Set: put it back
			} else {
				inv.Items.Append(p) // Append
			}

			inv.Recent.Append(p.ID)
		}

		// Everyone keeps a map, in the first slot.
		if !inv.Items.ContainsFunc(func(it Item) bool { return it.ID == "map" }) { // ContainsFunc
			inv.Items.Insert(0, Item{ID: "map", Qty: 1}) // Insert
		}

		// Drop empty stacks, then put the biggest first. Stable: equal stacks keep their order.
		inv.Items.DeleteFunc(func(it Item) bool { return it.Qty <= 0 })                    // DeleteFunc
		inv.Items.SortStableFunc(func(a, b Item) int { return cmp.Compare(b.Qty, a.Qty) }) // SortStableFunc

		// Keep the 5 newest pickups; clear the list on a quiet tick.
		if len(pickups) == 0 {
			inv.Recent.Reset() // Reset
		} else if n := inv.Recent.Len(); n > 5 { // Len
			inv.Recent.Delete(0, n-5) // Delete: removes [0, n-5)
		}

		sameItems := inv.Items.EqualFunc(oldItems, func(a, b Item) bool { return a == b }) // EqualFunc
		sameRecent := immutable.Equal(inv.Recent, oldRecent)                               // Equal

		if sameItems && sameRecent {
			continue // nothing changed: no Set, no event
		}

		s.Inventories.Set(e, inv) // editing inv after this changes nothing stored

		total := 0
		for it := range inv.Items.Values() { // Values
			total += it.Qty
		}

		ids := immutable.Collect(func(yield func(string) bool) { // Collect: from any iterator
			for _, it := range inv.Items.All() { // All: index and element
				if !yield(it.ID) {
					return
				}
			}
		})
		sorted := ids           // a free copy: sorting it leaves ids as it is
		immutable.Sort(&sorted) // Sort

		newest := inv.Recent
		newest.Reverse() // Reverse

		if immutable.Contains(inv.Recent, "golden-key") { // Contains
			slot := immutable.Index(ids, "golden-key") // Index
			s.Log.Info("golden key picked up", slog.Int("slot", slot))
		}

		for i, id := range inv.Recent.Backward() { // Backward: newest to oldest
			s.Log.Debug("recent pickup", slog.Int("index", i), slog.String("id", id))
		}

		// Later edits never change what was sent.
		s.Changed.Send(InventoryChanged{IDs: ids, Sorted: sorted, Newest: newest, Total: total})
	}
}
