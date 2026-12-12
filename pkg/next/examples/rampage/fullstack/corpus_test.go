package fullstack_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/replica/replicatest"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

var update = flag.Bool("update", false, "record the session again and rewrite the corpus file")

// corpusFile is the recorded session, where the C# client's tests read it. It is not in
// clients/golden/corpus: that directory holds what the scenarios of package golden write, and
// its test removes every file no scenario wrote. A recording of a real run is not something a
// scenario can write again.
const corpusFile = "../../../../../clients/csharp/tests/WorldEngine.Cardinal.Tests/fullstack-rampage.golden"

// corpusSchema is the name by which a client's test finds its generated code for the frames:
// the code generated from combat's lock.
const corpusSchema = "rampage"

// combatOnly returns the catalog and the lock of a client that was generated from combat's own
// lock: it knows combat's types and none of the arena's or the framework's.
func combatOnly(tb testing.TB) (*wire.Catalog, *wire.Lock) {
	tb.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, combat.Module(combat.Config{}), combat.ProjectileStub())
	require.NoError(tb, err)

	lock, err := wire.ParseLock(combat.WireLock())
	require.NoError(tb, err)

	catalog, err := wire.Bind(shard.Schema(), lock, combat.WireCodecs()...)
	require.NoError(tb, err)

	return catalog, lock
}

// taped is one thing a recorded session did or received.
type taped struct {
	step    string
	message []byte
	body    any
}

// tape is everything one player's sessions did and received, in order.
type tape struct {
	mu    sync.Mutex
	steps []taped
}

func (t *tape) add(step string, message []byte, body any) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.steps = append(t.steps, taped{step: step, message: message, body: body})
}

// TestRecordedSession checks the corpus file that holds one real session of the shard: every
// server message a client received over the real transport, from a shard binary that ran the
// whole game, across a reconnect, with the commands the client sent in between.
//
// The file is in the format package golden writes. After every step it says what a client must
// then hold, as the reference client of that package holds it. The reference client here is one
// generated, so to speak, from combat's lock alone, as the C# client's Rampage code is: the
// frames carry the arena's types too, with type IDs it does not know, and it passes over them.
// The C# test FullStackCorpusTests plays the same file to the generated C# code.
//
// Without -update the test plays the checked-in file to the reference client and requires every
// expectation in it, so that a change to the frame format or to the reference shows here as well
// as in C#. With -update it records the session again from a real run and rewrites the file:
//
//	go test ./pkg/next/examples/rampage/fullstack -run TestRecordedSession -update
func TestRecordedSession(t *testing.T) {
	if *update {
		record := recordSession(t)

		require.NoError(t, os.WriteFile(corpusFile, record, 0o644))
	}

	text, err := os.ReadFile(corpusFile)
	require.NoError(t, err)

	catalog, lock := combatOnly(t)
	client := golden.NewClient(catalog, lock)

	// A second reader of the same frames: the mirror, bound to combat's catalog too.
	mirror := replica.NewMirror(catalog)

	attack, err := wire.CodecFor[combat.AttackPlayerCommand](catalog)
	require.NoError(t, err)

	var (
		counts  = map[string]int{}
		checked int
		last    string
		schema  string
	)

	lines := bufio.NewScanner(strings.NewReader(string(text)))
	lines.Buffer(nil, 64<<20)

	for n := 1; lines.Scan(); n++ {
		line := lines.Text()
		if line == "" || line[0] == '#' {
			continue
		}

		verb, rest, _ := strings.Cut(line, " ")

		switch verb {
		case "schema":
			schema = rest
		case "connect":
			hello := client.Connect()
			require.Equal(t, rest, hex.EncodeToString(hello), "line %d: the hello a client sends", n)
		case "recv":
			message, err := hex.DecodeString(rest)
			require.NoError(t, err, "line %d", n)

			client.Receive(message)
			require.NoError(t, mirror.Apply(message), "line %d", n)
		case "command":
			// The session sent attacks only. The reference client sends what the bytes decode to,
			// and must then have sent those bytes.
			message, err := hex.DecodeString(rest)
			require.NoError(t, err, "line %d", n)

			var carried cardinalv2.ClientMessage

			require.NoError(t, proto.Unmarshal(message, &carried), "line %d", n)

			var body combat.AttackPlayerCommand

			require.NoError(t, attack.Decode(carried.GetCommand().GetPayload(), &body), "line %d", n)

			sent, err := client.Send(body)
			require.NoError(t, err, "line %d", n)
			require.Equal(t, message, sent, "line %d: the command a client sends", n)
		case "close":
			client.Close()
		case "want":
			require.Equal(t, rest, last, "line %d", n)

			checked++
		case "want-sha256":
			sum := sha256.Sum256([]byte(last))
			require.Equal(t, rest, hex.EncodeToString(sum[:]), "line %d", n)

			checked++
		default:
			require.FailNow(t, "an unknown line", "line %d: %q", n, verb)
		}

		if verb != "want" && verb != "want-sha256" && verb != "schema" {
			counts[verb]++
			last = client.Want()
		}
	}

	require.NoError(t, lines.Err())
	require.Equal(t, corpusSchema, schema)

	// It is a session worth decoding: two streams, commands, and a state at the end.
	assert.Equal(t, 2, counts["connect"], "the session has one reconnect in it")
	assert.Equal(t, 2, counts["close"])
	assert.Greater(t, counts["recv"], 100)
	assert.Positive(t, counts["command"])
	assert.Equal(t, counts["connect"]+counts["recv"]+counts["command"]+counts["close"], checked,
		"every step has an expectation")

	held := replicatest.Held(mirror, catalog)
	assert.Greater(t, len(held.Rows), 100, "the mirror holds a fight at the end")

	t.Logf("%s: %d bytes; %d server messages, %d commands, %d streams, %d expectations checked; "+
		"the mirror ends at tick %d with %d rows of combat's tables",
		filepath.Base(corpusFile), len(text), counts["recv"], counts["command"], counts["connect"], checked,
		mirror.Tick(), len(held.Rows))
}

// recordSession serves the shard binary, lets four clients fight in its arena, and records what a
// fifth, with a hero of its own, is sent: on one stream, and then on a second it opens with the
// mirror of the first. It returns the corpus file of that session.
//
// Before it writes anything it checks the recording against the journal: what the full mirror of
// the recorded session held at its last tick is what its identity may see of the replayed state,
// and what a mirror that knows only combat's types made of the same messages is the combat part
// of it.
func recordSession(t *testing.T) []byte {
	t.Helper()

	const (
		fighters = 4
		recorded = fighters
		// frames is how many frames each of the two streams is recorded for.
		frames = 70
	)

	// A small arena, so that the file is a few hundred kilobytes: a frame carries every mob that
	// moved. The run ends once while the session is recorded, so a frame in it resets the run.
	s := setup{tickRate: 20, seats: fighters + 1, mobs: 24, runTicks: 90, chaos: false, snapshotRate: 100}

	_, catalog := s.build(t)
	dir := t.TempDir()

	srv, start := serve(t, s, dir)

	f := &field{catalog: catalog, orders: newOrders(t, catalog)}
	f.url.Store(&start.url)

	var wg sync.WaitGroup

	for i := range fighters {
		p := newPlayer(t, f, i)

		t.Cleanup(p.closeIdle)

		wg.Go(func() { p.play(steady) })
	}

	t.Cleanup(func() {
		f.until.Store(1)
		wg.Wait()
	})

	// The fight is under way before the recording starts.
	waitFor(t, f, srv, start.streamEpoch, 30)

	rec := &tape{}

	p := newPlayer(t, f, recorded)
	p.tape = func(step string, message []byte) { rec.add(step, message, nil) }

	t.Cleanup(p.closeIdle)

	var l *stream

	for range 2 {
		l = p.reopen(l)

		deadline := time.Now().Add(2 * time.Minute)
		next := 3

		for l.applied() < frames || p.unanswered() > 0 {
			require.True(t, l.open(), "the recorded stream ended by itself")
			require.False(t, time.Now().After(deadline), "the recorded session got %d frames", l.applied())

			// One command at a time, and none that the stream's end would leave unanswered: what a
			// client does with those is the subject of other scenarios.
			if applied := l.applied(); applied >= next && applied < frames-5 && p.unanswered() == 0 {
				next = applied + 6

				body := combat.AttackPlayerCommand{TargetNickname: playerName(applied % (fighters + 1)), Damage: 7}
				rec.add("command", nil, body)
				p.send(l, f.orders.attack(&body))
			}

			time.Sleep(time.Millisecond)
		}

		l.close()
	}

	last := l.tick()
	full := l.held()

	// The others play on until the recorded session's last tick is behind them, and the shard is
	// stopped.
	f.until.Store(uint64(last + 5))
	wg.Wait()
	srv.stop()

	// The reference, as in the other tests: the journal, replayed here.
	var want replicatest.State

	replay := replayJournal(t, s, dir, func(res cardinal.TickResult, shard *cardinal.Shard) {
		if res.Tick == last {
			want = visible(shard, catalog, recorded)
		}
	})
	require.GreaterOrEqual(t, replay.last, last)

	// The arena's Heading rows are sent every few ticks and the session did not end on one of
	// those: they are left out here, and are no part of what a combat client holds.
	heading, ok := catalog.ByName("arena.Heading")
	require.True(t, ok)

	for key := range want.Rows {
		if key.Type == heading.ID {
			delete(want.Rows, key)
			delete(full.Rows, key)
		}
	}

	require.Empty(t, replicatest.Diff(catalog, want, full), "the recorded session at its last tick (%d)", last)

	// The corpus, and the mirror of a client that knows combat's types only.
	combatCatalog, combatLock := combatOnly(t)

	script := golden.NewScript(corpusSchema, combatCatalog, combatLock)
	script.Digest = true

	script.Comment("One real session of the Rampage example shard, recorded by")
	script.Comment("pkg/next/examples/rampage/fullstack (TestRecordedSession -update): every server message a")
	script.Comment("client received from the shard binary over the real transport while four other clients")
	script.Comment("fought in a small arena, on one stream and then, after a reconnect, on a second. The run")
	script.Comment("of the arena ends once on the way. The frames carry the arena's types as well as")
	script.Comment("combat's, under type IDs a client generated from combat's lock does not know.")

	narrow := replica.NewMirror(combatCatalog)
	commands := 0

	for _, step := range rec.steps {
		switch step.step {
		case "connect":
			script.Connect()
		case "recv":
			script.Recv(step.message)
			require.NoError(t, narrow.Apply(step.message))
		case "command":
			require.NoError(t, script.Command(step.body))

			commands++
		case "close":
			script.Close()
		}
	}

	require.Positive(t, commands)

	// Combat's types have the same type IDs in both catalogs, and the same encodings.
	got := replicatest.Held(narrow, combatCatalog)
	wantCombat := replicatest.State{Rows: map[replicatest.Key][]byte{}, Singletons: map[uint32][]byte{}}

	for key, value := range full.Rows {
		if _, known := combatCatalog.ByID(key.Type); known {
			wantCombat.Rows[key] = value
		}
	}

	for id, value := range full.Singletons {
		if _, known := combatCatalog.ByID(id); known {
			wantCombat.Singletons[id] = value
		}
	}

	require.Empty(t, replicatest.Diff(combatCatalog, wantCombat, got),
		"a mirror that knows combat's types only, against the full mirror")
	require.Equal(t, last, narrow.Tick())

	t.Logf("recorded %d server messages and %d commands up to tick %d: %s", script.Messages(), commands, last,
		fmt.Sprintf("%d steps, %d bytes", script.Steps(), len(script.Bytes())))

	return script.Bytes()
}
