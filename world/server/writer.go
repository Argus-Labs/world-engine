package server

import (
	"fmt"
	"sync"
	"time"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/snapshot"
)

// snapshotWriter is the async snapshot writer used by Server. In production this is
// *snapshot.Writer directly; when Options.BeforeSnapshotWrite is set by a test, gatedWriter wraps
// it to inject stalls or write failures off the tick loop.
type snapshotWriter interface {
	Buffer() []byte
	Submit(tick world.TickNum, data []byte)
	DurableTick() (world.TickNum, bool)
	Err() error
	Close() error
}

var _ snapshotWriter = (*snapshot.Writer)(nil)

// snapshotMeta records submission timing and size for a snapshot tick so the Durable callback can
// record MetricSnapshotDuration and MetricSnapshotSize accurately.
type snapshotMeta struct {
	submittedAt time.Time
	size        int64
}

type snapshotTracker struct {
	mu      sync.Mutex
	pending map[world.TickNum]snapshotMeta
}

func newSnapshotTracker() *snapshotTracker {
	return &snapshotTracker{pending: make(map[world.TickNum]snapshotMeta)}
}

func (t *snapshotTracker) submitted(tick world.TickNum, size int) {
	t.mu.Lock()
	t.pending[tick] = snapshotMeta{submittedAt: time.Now(), size: int64(size)}
	t.mu.Unlock()
}

func (t *snapshotTracker) durable(through world.TickNum) (snapshotMeta, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	meta, ok := t.pending[through]

	for tick := range t.pending {
		if tick <= through {
			delete(t.pending, tick)
		}
	}

	return meta, ok
}

// gatedWriter wraps *snapshot.Writer with an off-loop hook (Options.BeforeSnapshotWrite). Like
// snapshot.Writer it holds a single latest-wins slot, never blocks Submit, and stops permanently on
// the first error.
type gatedWriter struct {
	inner  *snapshot.Writer
	before func(tick world.TickNum, data []byte) error
	failed func(error)

	mu      sync.Mutex
	cond    *sync.Cond
	slot    *gatedJob
	closed  bool
	err     error
	done    chan struct{}
	writing bool
}

type gatedJob struct {
	tick world.TickNum
	data []byte
}

func newGatedWriter(
	inner *snapshot.Writer,
	before func(tick world.TickNum, data []byte) error,
	failed func(error),
) *gatedWriter {
	g := &gatedWriter{
		inner:  inner,
		before: before,
		failed: failed,
		done:   make(chan struct{}),
	}
	g.cond = sync.NewCond(&g.mu)

	go g.run()

	return g
}

func (g *gatedWriter) Buffer() []byte {
	return g.inner.Buffer()
}

func (g *gatedWriter) Submit(tick world.TickNum, data []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.closed || g.err != nil {
		return
	}

	g.slot = &gatedJob{tick: tick, data: data}
	g.cond.Broadcast()
}

func (g *gatedWriter) DurableTick() (world.TickNum, bool) {
	return g.inner.DurableTick()
}

func (g *gatedWriter) Err() error {
	g.mu.Lock()
	err := g.err
	g.mu.Unlock()

	if err != nil {
		return err
	}

	return g.inner.Err()
}

func (g *gatedWriter) Close() error {
	g.mu.Lock()
	g.closed = true
	g.cond.Broadcast()
	g.mu.Unlock()

	<-g.done

	innerErr := g.inner.Close()
	if err := g.Err(); err != nil {
		return err
	}

	return innerErr
}

func (g *gatedWriter) run() {
	defer close(g.done)

	for {
		g.mu.Lock()

		for g.slot == nil && !g.closed && g.err == nil {
			g.cond.Wait()
		}

		if g.slot == nil || g.err != nil {
			g.mu.Unlock()
			return
		}

		job := g.slot
		g.slot = nil
		g.writing = true
		g.mu.Unlock()

		if err := g.before(job.tick, job.data); err != nil {
			wrapped := fmt.Errorf("%w: tick %d: %w", snapshot.ErrWriterFailed, job.tick, err)

			g.mu.Lock()
			g.err = wrapped
			g.slot = nil
			g.writing = false
			g.cond.Broadcast()
			g.mu.Unlock()

			if g.failed != nil {
				g.failed(wrapped)
			}

			return
		}

		g.inner.Submit(job.tick, job.data)

		if err := g.inner.Flush(); err != nil {
			g.mu.Lock()
			g.err = err
			g.slot = nil
			g.writing = false
			g.cond.Broadcast()
			g.mu.Unlock()

			return
		}

		g.mu.Lock()
		g.writing = false
		g.cond.Broadcast()
		g.mu.Unlock()
	}
}
