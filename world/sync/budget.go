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
// Public table, such as a pose. Use nil for all roots or for equal priority. A
// priority of n advances a row by n ticks in the queue. Every row ages to avoid
// starvation.
//
// Owners, entries, deletes and other tables are unaffected. One oversized row
// can exceed the budget to guarantee progress. Non-positive budgets disable
// throttling. Only limit rows that can lag events and replies.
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
	at span
}

type candidate struct {
	entity world.Entity
	score  uint64
}

type updateQueue struct {
	policy  *limited
	table   *table
	pending map[world.Entity]queuedRow
	order   []candidate
}

func (b *Builder) newUpdateQueue(limit *limited) (*updateQueue, error) {
	for _, t := range b.tables {
		if t.view.Entry().Type == limit.component && !t.owner {
			return &updateQueue{policy: limit, table: t, pending: make(map[world.Entity]queuedRow)}, nil
		}
	}

	return nil, fmt.Errorf("sync: LimitUpdates expects a Public table, got %v", limit.component)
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

		q.order = append(q.order, candidate{entity, score})
	}

	slices.SortFunc(q.order, firstUpdate)

	return q.emit(buf, b.shared, &b.stage)
}

func (q *updateQueue) emit(buf, shared []byte, stage *batch) []byte {
	stage.reset()

	full := false

	for _, item := range q.order {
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
	stage.encode(q.table.codec, ptr)
}
