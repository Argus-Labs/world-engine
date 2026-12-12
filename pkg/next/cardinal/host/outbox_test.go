package host_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
)

// Letter is what the mailer posts, to a shard nobody serves: nothing acknowledges it, so the
// outbox keeps every letter it admits.
type Letter struct {
	N uint64
}

// MailLog is what the mailer did with its letters: posted, or refused by Post.To because the
// destination holds its limit or the letter is larger than one message may be.
type MailLog struct {
	Posted   uint64
	Full     uint64
	TooLarge uint64
}

// Mailer posts one letter in every tick and logs what Post.To said.
type Mailer struct {
	Out cardinal.Post[Letter]
	Log cardinal.WriteSingleton[MailLog]
}

// Run implements the system.
func (s Mailer) Run(cardinal.Tick) {
	log := s.Log.Get()

	err := s.Out.To(cardinal.ShardAddress("test", "far"), Letter{N: log.Posted + 1})

	switch {
	case err == nil:
		log.Posted++
	case errors.Is(err, cardinal.ErrOutboxFull):
		log.Full++
	case errors.Is(err, cardinal.ErrMessageTooLarge):
		log.TooLarge++
	}

	s.Log.Set(log)
}

// letterBytes is the size the test's Size gives every letter.
const letterBytes = 100

// mailer is the test game with the mailer in it.
func mailer() []cardinal.ModuleDef {
	return game(0, cardinal.Module("mailer",
		cardinal.Outbox[Letter](), cardinal.Singleton[MailLog](), cardinal.System[Mailer](),
	))
}

// sizeLetters is an OutboxSizer that gives every message letterBytes.
func sizeLetters([]cardinal.SchemaEntry) (func(cardinal.OutboxMessage) int, error) {
	return func(cardinal.OutboxMessage) int { return letterBytes }, nil
}

// mailFor serves a host from opts until the shard has run ticks ticks, stops it cleanly and
// returns the mailer's log and the host's simulation version.
func mailFor(t *testing.T, opts host.Options, ticks cardinal.TickNum) (MailLog, [32]byte) {
	t.Helper()

	r := serve(t, opts, mailer())

	var log MailLog

	require.Eventually(t, func() bool {
		var now cardinal.TickNum

		require.NoError(t, r.host.State(t.Context(), func(shard *cardinal.Shard) {
			now = shard.TickNum()
			log, _ = cardinal.GetSingleton[MailLog](shard)
		}))

		return now >= ticks
	}, 30*time.Second, time.Millisecond)

	version := r.host.SimVersion()
	require.NoError(t, r.stop())

	return log, version
}

// TestOutboxLimitsFromTheEnvironmentReachTheShard: CARDINAL_OUTBOX_MESSAGES,
// CARDINAL_OUTBOX_BYTES and CARDINAL_OUTBOX_MESSAGE_BYTES bound what the shard's systems may
// post, with the Size the game registers with Configure; bytes without a Size, and a negative
// limit, are refused before anything is opened (review F12). Not parallel: it sets the
// environment and the process-wide registry.
func TestOutboxLimitsFromTheEnvironmentReachTheShard(t *testing.T) {
	t.Cleanup(host.ResetRegistry)

	mods := mailer()
	base := options(t, t.TempDir(), mods)

	host.Wire(base.Lock, base.Codecs...)
	host.Configure(func(o *host.Options) {
		o.TickRate, o.Listen, o.Authenticator, o.Log = base.TickRate, base.Listen, base.Authenticator, base.Log
	})

	const ticks = 40

	run := func(env map[string]string, sized bool) MailLog {
		t.Helper()

		for _, name := range []string{
			"CARDINAL_OUTBOX_MESSAGES", "CARDINAL_OUTBOX_BYTES", "CARDINAL_OUTBOX_MESSAGE_BYTES",
		} {
			t.Setenv(name, env[name])
		}

		t.Setenv("CARDINAL_JOURNAL_DIR", t.TempDir())

		opts := host.FromEnv()
		if sized {
			opts.Outbox.Size = sizeLetters
		}

		log, _ := mailFor(t, opts, ticks)

		return log
	}

	// No limit: every letter is posted.
	log := run(nil, false)
	assert.Zero(t, log.Full+log.TooLarge)
	assert.GreaterOrEqual(t, log.Posted, uint64(ticks))

	// Three messages for the destination, then nothing more.
	log = run(map[string]string{"CARDINAL_OUTBOX_MESSAGES": "3"}, false)
	assert.Equal(t, uint64(3), log.Posted)
	assert.GreaterOrEqual(t, log.Full, uint64(ticks-3))

	// Bytes, measured by the game's Size: two letters fit in 250.
	log = run(map[string]string{"CARDINAL_OUTBOX_BYTES": "250"}, true)
	assert.Equal(t, uint64(2), log.Posted)
	assert.GreaterOrEqual(t, log.Full, uint64(ticks-2))

	// No letter fits in a message of 50 bytes.
	log = run(map[string]string{"CARDINAL_OUTBOX_MESSAGE_BYTES": "50"}, true)
	assert.Zero(t, log.Posted)
	assert.GreaterOrEqual(t, log.TooLarge, uint64(ticks))

	// Bytes need a Size, which only the game can give: the host says so before it opens anything.
	t.Setenv("CARDINAL_OUTBOX_MESSAGE_BYTES", "")
	t.Setenv("CARDINAL_OUTBOX_BYTES", "250")

	_, err := host.New(host.FromEnv(), mods...)
	require.ErrorContains(t, err, "CARDINAL_OUTBOX_BYTES")
	require.ErrorContains(t, err, "Options.Outbox.Size")

	t.Setenv("CARDINAL_OUTBOX_BYTES", "")
	t.Setenv("CARDINAL_OUTBOX_MESSAGES", "-1")

	_, err = host.New(host.FromEnv(), mods...)
	require.ErrorContains(t, err, "negative")
}

// TestOutboxLimitsAreInTheConfigHash: the outbox limits are part of the journal's config hash at
// every site that builds it. A journal written under limits replays as verified under the same
// limits and as unverified, another build's, under others or none; and the simulation version
// follows the limits (review F12). TestMainVersion holds a shard without limits to the config hash
// it had before limits existed.
func TestOutboxLimitsAreInTheConfigHash(t *testing.T) {
	t.Parallel()

	mods := mailer()
	dir := t.TempDir()

	limited := options(t, dir, mods)
	limited.KeepSnapshots = -1
	limited.Outbox = cardinal.OutboxLimits{Messages: 3}

	log, version := mailFor(t, limited, 60)
	require.Equal(t, uint64(3), log.Posted)

	// The same limits: this build's journal, every tick verified.
	same := runMain(limited, mods, "replay", "--journal", dir)
	require.Equal(t, host.ExitOK, same.code, same.stdout+same.stderr)
	require.Regexp(t, replayOK, same.stdout)

	// Other limits, or none: the config hash is not the journal's.
	for _, other := range []cardinal.OutboxLimits{{Messages: 4}, {}} {
		opts := limited
		opts.Outbox = other

		got := runMain(opts, mods, "replay", "--journal", dir)
		require.Equal(t, host.ExitUnverified, got.code, "%+v: %s%s", other, got.stdout, got.stderr)

		m := replayUnverified.FindStringSubmatch(got.stdout)
		require.NotNil(t, m, "stdout: %q", got.stdout)
		assert.Equal(t, "0", m[4], "%+v: verified", other)
	}

	// The simulation version follows the limits: the same limits are the same version, other ones
	// another.
	_, again := mailFor(t, limited, 1)
	assert.Equal(t, version, again)

	four := options(t, t.TempDir(), mods)
	four.Outbox = cardinal.OutboxLimits{Messages: 4}

	_, other := mailFor(t, four, 1)
	assert.NotEqual(t, version, other)
}
