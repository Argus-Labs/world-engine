package server

import (
	"net/http"
	"sync/atomic"
	"time"
)

// Let a transient stall take the shard out of rotation before suggesting a
// restart. Even a one-Hz shard has several tick intervals to make progress.
const (
	readyTimeout = 5 * time.Second
	liveTimeout  = 30 * time.Second
)

// Probes must not wait on the very loop whose progress they measure. Store
// elapsed time on a monotonic clock so wall-clock corrections cannot age a tick.
type health struct {
	start   time.Time
	done    <-chan struct{}
	last    atomic.Int64
	playing atomic.Bool
}

func (p *health) progress() {
	p.last.Store(int64(time.Since(p.start)))
}

func (p *health) probe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if p.healthy(r.URL.Path, time.Since(p.start)) {
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (p *health) healthy(path string, elapsed time.Duration) bool {
	age := elapsed - time.Duration(p.last.Load())
	if path == "/livez" {
		return age < liveTimeout
	}

	select {
	case <-p.done:
		return false
	default:
		return p.playing.Load() && age < readyTimeout
	}
}
