package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestStalledLoopStopsRoutingBeforeRestart(t *testing.T) {
	t.Parallel()

	var p health
	p.playing.Store(true)
	p.last.Store(int64(time.Minute))
	assert.True(t, p.healthy("/readyz", time.Minute+readyTimeout-1))
	assert.False(t, p.healthy("/readyz", time.Minute+readyTimeout))
	assert.True(t, p.healthy("/livez", time.Minute+readyTimeout))
	assert.False(t, p.healthy("/livez", time.Minute+liveTimeout))
	p.last.Store(int64(2 * time.Minute))
	assert.True(t, p.healthy("/readyz", 2*time.Minute))
}
