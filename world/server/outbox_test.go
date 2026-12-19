package server_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/server"
)

func mailerFactory() world.Factory {
	return game(0, withMailer)
}

func readMailLog(t *testing.T, shard *world.World) MailLog {
	t.Helper()

	view := shard.View()
	for i := range view.Vars() {
		v := view.Var(i)
		if v.Entry().Name == "mailer.MailLog" {
			return *(*MailLog)(v.Ptr())
		}
	}

	require.FailNow(t, "mailer.MailLog var not found")

	return MailLog{}
}

// mailFor serves a host from opts until the shard has run ticks ticks, stops it cleanly and
// returns the mailer's log.
func mailFor(t *testing.T, opts server.Options, ticks world.TickNum) MailLog {
	t.Helper()

	factory := mailerFactory()
	r := serve(t, opts, factory)

	var log MailLog

	require.Eventually(t, func() bool {
		var now world.TickNum

		require.NoError(t, r.host.State(t.Context(), func(shard *world.World) {
			now = shard.TickNum()
			log = readMailLog(t, shard)
		}))

		return now >= ticks
	}, 30*time.Second, time.Millisecond)

	require.NoError(t, r.stop())

	return log
}

// TestOutboxLimitsFromTheEnvironmentReachTheShard: WORLD_OUTBOX_MESSAGES, WORLD_OUTBOX_BYTES and
// WORLD_OUTBOX_MESSAGE_BYTES bound what the shard's outboxes may post, using the wire-encoded byte
// length of each message. Negative limits are refused before anything is opened. Not parallel: it
// sets the environment.
func TestOutboxLimitsFromTheEnvironmentReachTheShard(t *testing.T) {
	clearHostEnv(t)

	factory := mailerFactory()
	base := options(t, t.TempDir(), factory)

	fromEnv := func() server.Options {
		opts := server.FromEnv()
		opts.Lock, opts.Codecs = base.Lock, base.Codecs
		opts.TickRate, opts.Listen = base.TickRate, base.Listen
		opts.Authenticator, opts.Log = base.Authenticator, base.Log

		return opts
	}

	const ticks = 40

	run := func(env map[string]string) MailLog {
		t.Helper()

		for _, name := range []string{
			"WORLD_OUTBOX_MESSAGES", "WORLD_OUTBOX_BYTES", "WORLD_OUTBOX_MESSAGE_BYTES",
		} {
			t.Setenv(name, env[name])
		}

		t.Setenv("WORLD_SNAPSHOT_DIR", t.TempDir())

		return mailFor(t, fromEnv(), ticks)
	}

	// No limit: every letter is posted.
	log := run(nil)
	assert.Zero(t, log.Full+log.TooLarge)
	assert.GreaterOrEqual(t, log.Posted, uint64(ticks))

	// Three messages for the destination, then nothing more.
	log = run(map[string]string{"WORLD_OUTBOX_MESSAGES": "3"})
	assert.Equal(t, uint64(3), log.Posted)
	assert.GreaterOrEqual(t, log.Full, uint64(ticks-3))

	// Bytes measured by wire encoding: Letter{N: 1} and Letter{N: 2} are 2 bytes each, so two fit
	// in 5 bytes and the third is refused.
	log = run(map[string]string{"WORLD_OUTBOX_BYTES": "5"})
	assert.Equal(t, uint64(2), log.Posted)
	assert.GreaterOrEqual(t, log.Full, uint64(ticks-2))

	// No letter fits in a single-message limit of 1 byte.
	log = run(map[string]string{"WORLD_OUTBOX_MESSAGE_BYTES": "1"})
	assert.Zero(t, log.Posted)
	assert.GreaterOrEqual(t, log.TooLarge, uint64(ticks))

	// Negative limits are refused before anything is opened.
	t.Setenv("WORLD_OUTBOX_MESSAGE_BYTES", "")
	t.Setenv("WORLD_OUTBOX_MESSAGES", "-1")

	_, err := server.New(fromEnv(), factory)
	require.ErrorContains(t, err, "negative")
}
