package debugger

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
)

// Keep the live names in the order reported by the shard. The full lock and
// per-system access lists remain available in the machine-readable response.
func printOverview(out io.Writer, desc *worldv2.IntrospectResponse) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(
		w,
		"%d ticks/s   protocol %d   schema %.6x\n",
		desc.GetTickRate(),
		desc.GetProtocolEpoch(),
		desc.GetSchemaHash(),
	)
	fmt.Fprintln(w, "\nTYPE\tKIND\tACCESS")

	for _, t := range desc.GetTypes() {
		access := t.GetVisibility()
		if len(t.GetSenders()) > 0 {
			access = strings.Join(t.GetSenders(), ", ")
		}

		fmt.Fprintf(w, "%s\t%s\t%s\n", t.GetName(), t.GetKind(), access)
	}

	fmt.Fprintln(w, "\nSYSTEM\tPHASE\tSTAGE")

	for _, system := range desc.GetInitSystems() {
		fmt.Fprintf(w, "%s\tinit\t%s\n", system.GetName(), system.GetStage())
	}

	for _, system := range desc.GetSystems() {
		fmt.Fprintf(w, "%s\ttick\t%s\n", system.GetName(), system.GetStage())
	}

	return w.Flush()
}

// Each value in GetState has both a binary payload and a JSON rendering.
// Print the rendering directly so numbers, bytes and user strings round-trip.
func printState(out io.Writer, state *worldv2.GetStateResponse, filtered bool) error {
	w := bufio.NewWriter(out)

	status := "running"
	if state.GetIsPaused() {
		status = "paused"
	}

	fmt.Fprintf(w, "Tick %d   %s   digest %016x\n", state.GetTickHeight(), status, state.GetDigest())

	entities := indexEntities(state.GetEntities())
	printStateTables(w, state.GetTables(), entities)

	// A type filter can still return metadata for every entity in the world.
	// Show entities without rows only in an unfiltered snapshot.
	if !filtered {
		printOrphanEntities(w, state, entities)
	}

	printStateCollections(w, state)

	return w.Flush()
}

func indexEntities(list []*worldv2.DebugEntity) map[uint64]*worldv2.DebugEntity {
	entities := make(map[uint64]*worldv2.DebugEntity, len(list))
	for _, e := range list {
		entities[e.GetId()] = e
	}

	return entities
}

func printStateTables(w io.Writer, tables []*worldv2.DebugTable, entities map[uint64]*worldv2.DebugEntity) {
	for _, table := range tables {
		fmt.Fprintf(w, "\n%s   %s   rows %d\n", table.GetName(), table.GetVisibility(), len(table.GetRows()))

		for _, row := range table.GetRows() {
			printEntity(w, row.GetEntity(), entities[row.GetEntity()])
			fmt.Fprintln(w, " ", row.GetJson())
		}
	}
}

func printOrphanEntities(w io.Writer, state *worldv2.GetStateResponse, entities map[uint64]*worldv2.DebugEntity) {
	for _, table := range state.GetTables() {
		for _, row := range table.GetRows() {
			delete(entities, row.GetEntity())
		}
	}

	if len(entities) == 0 {
		return
	}

	fmt.Fprintln(w, "\nEntities without components")

	for _, e := range state.GetEntities() {
		if entities[e.GetId()] != nil {
			printEntity(w, e.GetId(), e)
			fmt.Fprintln(w)
		}
	}
}

func printStateCollections(w io.Writer, state *worldv2.GetStateResponse) {
	for _, s := range state.GetSingletons() {
		fmt.Fprintf(w, "\n%s   %s   singleton\n  %s\n", s.GetName(), s.GetVisibility(), s.GetJson())
	}

	for _, q := range state.GetQueues() {
		fmt.Fprintf(w, "\n%s   queued %d\n", q.GetName(), len(q.GetItems()))

		for _, item := range q.GetItems() {
			fmt.Fprintln(w, " ", item.GetJson())
		}
	}

	for _, box := range state.GetOutboxes() {
		fmt.Fprintf(w, "\n%s   pending %d\n", box.GetName(), len(box.GetMessages()))

		for _, msg := range box.GetMessages() {
			fmt.Fprintf(w, "  tick %d #%d to %s  %s\n", msg.GetTick(), msg.GetSeq(), msg.GetTo(), msg.GetJson())
		}
	}
}

func printEntity(w io.Writer, id uint64, e *worldv2.DebugEntity) {
	fmt.Fprintf(w, "  #%d", id)

	if owner := e.GetOwner(); owner != "" {
		fmt.Fprintf(w, " owner=%q", owner)
	}

	if parent := e.GetParent(); parent != 0 {
		fmt.Fprintf(w, " parent=#%d", parent)
	}
}
