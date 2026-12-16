package sync

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/argus-labs/world-engine/world"
)

// LimitUpdates gives each viewer a soft byte budget for updates to one remote
// Public component, such as a pose. A component with SyncEvery already has its
// own cadence. Use nil for all roots or for equal priority. A priority of n
// advances a row by n ticks in the queue. Every row ages to avoid starvation.
//
// Owners, urgent rows, entries, deletes and other components are unaffected.
// One oversized row can exceed the budget to guarantee progress. Non-positive
// budgets disable throttling. Only limit rows that can lag events and replies.
func LimitUpdates[T any](
	interest Interest,
	bytesPerTick int,
	priority func(viewer world.Identity, root world.Entity) uint8,
) Interest {
	if interest == nil {
		interest = Everything{}
	}

	if bytesPerTick <= 0 {
		return interest
	}

	return &limited{interest, reflect.TypeFor[T](), bytesPerTick, priority}
}

type limited struct {
	Interest

	component reflect.Type
	bytes     int
	priority  func(world.Identity, world.Entity) uint8
}

type queuedRow struct {
	since world.TickNum
	// Span into the current shared frame. Older rows are read from the table.
	at     span
	urgent bool
}

type candidate struct {
	entity world.Entity
	score  uint64
	urgent bool
}

type updateQueue struct {
	policy  *limited
	table   *table
	pending map[world.Entity]queuedRow
	order   []candidate
}

func (b *Builder) newUpdateQueue(limit *limited) (*updateQueue, error) {
	for _, t := range b.tables {
		if t.view.Entry().Type == limit.component && !t.owner && t.sync == nil {
			return &updateQueue{policy: limit, table: t, pending: make(map[world.Entity]queuedRow)}, nil
		}
	}

	return nil, fmt.Errorf("sync: LimitUpdates expects a Public component without SyncEvery, got %v", limit.component)
}

func (b *Builder) queueUpdates(s *session, cs *world.ChangeSet) {
	q := s.updates
	if cs.Reset {
		clear(q.pending)
		return
	}

	if len(q.pending) == 0 && len(b.shared)-headRoom <= q.policy.bytes {
		return
	}

	for i := range cs.Tables {
		change := &cs.Tables[i]
		if change.Entry != q.table.view.Entry() {
			continue
		}

		for _, row := range change.Updated {
			info := b.info(row.Entity)
			if info == nil || info.owner == s.ident.id || !s.set.Has(info.root) || !s.next.Has(info.root) {
				continue
			}

			if _, waiting := q.pending[row.Entity]; !waiting {
				q.pending[row.Entity] = queuedRow{since: cs.Tick}
			}
		}

		for _, entity := range change.Urgent {
			if row, ok := q.pending[entity]; ok {
				row.urgent = true
				q.pending[entity] = row
			}
		}

		return
	}
}

func (q *updateQueue) deferRow(typeID uint32, item taped) bool {
	if typeID != q.table.typeID {
		return false
	}

	row, ok := q.pending[item.entity]
	if ok {
		row.at = item.at
		q.pending[item.entity] = row
	}

	return ok
}

func firstUpdate(a, b candidate) int {
	if a.urgent != b.urgent {
		if a.urgent {
			return -1
		}

		return 1
	}

	return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.entity, b.entity))
}

func (b *Builder) flushUpdates(s *session, tick world.TickNum, buf []byte) []byte {
	q := s.updates

	q.order = q.order[:0]
	for entity, row := range q.pending {
		info := b.info(entity)
		// Never reveal a deferred row outside its original lifetime or area of interest.
		if info == nil || !s.next.Has(info.root) || !s.set.Has(info.root) {
			delete(q.pending, entity)
			continue
		}

		if _, ok := q.table.view.Lookup(entity); !ok {
			delete(q.pending, entity)
			continue
		}

		score := uint64(tick - row.since)
		if q.policy.priority != nil {
			score += uint64(q.policy.priority(s.ident.id, info.root))
		}

		q.order = append(q.order, candidate{entity, score, row.urgent})
	}

	slices.SortFunc(q.order, firstUpdate)

	return q.emit(buf, b.shared, &b.stage)
}

func (q *updateQueue) emit(buf, shared []byte, stage *batch) []byte {
	stage.reset()

	for _, item := range q.order {
		row := q.pending[item.entity]
		if item.urgent {
			q.add(stage, shared, item.entity, row)
			delete(q.pending, item.entity)

			continue
		}

		// Flush urgent rows separately so they never consume ordinary bandwidth.
		break
	}

	if !stage.empty() {
		buf = appendTable(buf, tagFrameUpserts, q.table.typeID, stage)
		stage.reset()
	}

	full := false

	for _, item := range q.order {
		if item.urgent {
			continue
		}

		row := q.pending[item.entity]

		if !full {
			idx, gen, n := len(stage.idx), len(stage.gen), len(stage.rows)
			q.add(stage, shared, item.entity, row)

			body := stage.tableSize(q.table.typeID)
			if n == 0 || 1+protowire.SizeBytes(body) <= q.policy.bytes {
				delete(q.pending, item.entity)
				continue
			}

			stage.idx, stage.gen, stage.rows = stage.idx[:idx], stage.gen[:gen], stage.rows[:n]
			full = true
		}

		if row.at.to != 0 {
			row.at = span{}
			q.pending[item.entity] = row
		}
	}

	if stage.empty() {
		return buf
	}

	return appendTable(buf, tagFrameUpserts, q.table.typeID, stage)
}

func (q *updateQueue) add(stage *batch, shared []byte, entity world.Entity, row queuedRow) {
	stage.key(entity)

	if row.at.to != 0 {
		stage.frame(shared[row.at.from:row.at.to])
		return
	}

	ptr, _ := q.table.view.Lookup(entity)
	stage.encode(tagTableRows, q.table.codec, ptr)
}
