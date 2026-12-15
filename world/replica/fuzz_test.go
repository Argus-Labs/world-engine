package replica_test

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	worldv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/world/v2"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/replica"
	"github.com/argus-labs/world-engine/world/replica/replicatest"
	"github.com/argus-labs/world-engine/world/wire"
)

// FuzzPrivacy is the privacy fuzz. The input is a script: sessions that come and go, some with an
// interest of their own, and ticks of commands that write every kind of table and singleton and
// emit every kind of event. Every message the builder produces for a session, baseline or frame,
// is checked as the bytes a client would receive, decoded with the stock protobuf decoder:
//
//   - nothing Private is in it: no row, delete or value of a Private table or singleton, nor of
//     the Owner singleton, which has no owner;
//   - every Owner row in it is of an entity owned by the session's identity or a group it hears
//     after the tick, and every delete of one names an entity owned by one it heard before;
//   - every To event in it is addressed to the session's identity or a group it hears after the
//     tick;
//   - every reply in it answers a command of the session's identity, or one the transport refused
//     for that very session.
//
// Each such value also carries a mark naming who may see it, which is searched for in the raw
// bytes, so a leak in a place the decoder does not look would still be found. The mirror property
// is checked along the way.
func FuzzPrivacy(f *testing.F) {
	for seed := range uint64(8) {
		f.Add(seedScript(seed, 96))
	}

	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	// Alice connects, leaves, and Bob takes her place at the same boundary; then Alice's rows change.
	f.Add([]byte{1, 0, 0, 4, 1, 0, 1, 1, 0, 4, 5, 2, 0, 5, 0, 0, 7, 2, 0, 0, 0, 12, 2, 0, 1})
	// Two sessions of one identity, an owner row deleted by destroying its entity, a reset.
	f.Add([]byte{1, 0, 0, 1, 0, 0, 0, 1, 0, 2, 2, 2, 0, 0, 0, 23, 0, 0, 0, 0, 0})

	f.Fuzz(func(t *testing.T, script []byte) {
		runPrivacy(t, script)
	})
}

// seedScript returns a pseudo-random script, for the seed corpus.
func seedScript(seed uint64, n int) []byte {
	rng := rand.New(rand.NewPCG(seed, 0xfa22))
	out := make([]byte, n)

	for i := range out {
		out[i] = byte(rng.UintN(256))
	}

	return out
}

// TestWriteFuzzSeeds writes the checked-in seed corpus of FuzzPrivacy. It runs only when asked:
// REPLICA_WRITE_SEEDS=1 go test -run TestWriteFuzzSeeds ./world/replica.
func TestWriteFuzzSeeds(t *testing.T) {
	t.Parallel()

	if os.Getenv("REPLICA_WRITE_SEEDS") == "" {
		t.Skip("set REPLICA_WRITE_SEEDS=1 to rewrite testdata/fuzz/FuzzPrivacy")
	}

	dir := filepath.Join("testdata", "fuzz", "FuzzPrivacy")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	for seed := range uint64(24) {
		script := seedScript(100+seed, 64+int(seed)*16)
		body := "go test fuzz v1\n[]byte(" + strconv.Quote(string(script)) + ")\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("seed-%02d", seed)), []byte(body), 0o600))
	}
}

// TestPrivacySeeds runs the fuzz body over more scripts than the seed corpus holds, so that a
// plain `go test` exercises it widely too.
func TestPrivacySeeds(t *testing.T) {
	t.Parallel()

	n := 400
	if testing.Short() {
		n = 60
	}

	for seed := range uint64(n) {
		runPrivacy(t, seedScript(1000+seed, 80+int(seed%7)*40))
	}
}

const (
	maxFuzzTicks    = 48
	maxFuzzSessions = 6
)

// script reads a fuzz input a byte at a time; past the end every byte is zero.
type script struct {
	data []byte
	pos  int
}

func (s *script) next() int {
	if s.pos >= len(s.data) {
		s.pos++
		return 0
	}

	b := s.data[s.pos]
	s.pos++

	return int(b)
}

func (s *script) done() bool { return s.pos >= len(s.data) }

type privacy struct {
	*testWorld

	in      script
	clients []*client
	history *syncHistory
	dead    []world.Entity
	// owner maps every entity alive before or after the tick in hand to its owner.
	owner map[world.Entity]world.Identity
	// refused holds, per session, the seq numbers of the replies the transport queued for it.
	refused map[replica.SessionID][]uint64
	sent    uint64
}

// seqBase gives every identity a range of command sequence numbers of its own, so that a reply
// names its sender.
func seqBase(identity world.Identity) uint64 {
	return uint64(slices.Index(owners, identity)+1) << 32
}

func runPrivacy(t *testing.T, data []byte) {
	t.Helper()

	w := newHashGroupWorld(t, uint64(len(data)), replica.WithBaselineBytes(128))
	p := &privacy{
		testWorld: w, in: script{data: data}, history: newSyncHistory(w),
		refused: map[replica.SessionID][]uint64{},
	}

	for _, id := range owners {
		w.seq[id] = seqBase(id)
	}

	for tick := 0; tick < maxFuzzTicks && !p.in.done(); tick++ {
		p.churn()
		p.tick()
	}
}

// churn changes who is connected, as the script says.
func (p *privacy) churn() {
	p.t.Helper()

	switch action := p.in.next() % 8; {
	case action == 1 && len(p.clients) < maxFuzzSessions:
		p.join(players[p.in.next()%len(players)], p.in.next())
	case action == 2 && len(p.clients) > 0:
		p.leave(p.in.next() % len(p.clients))
	case action == 3 && len(p.clients) > 0:
		// One identity leaves and another takes its place between the same two ticks.
		i := p.in.next() % len(p.clients)
		gone := p.clients[i].identity
		p.leave(i)
		p.join(players[(slices.Index(players, gone)+1+p.in.next()%3)%len(players)], p.in.next())
	case action == 4 && len(p.clients) > 0:
		c := p.clients[p.in.next()%len(p.clients)]
		p.checkBaseline(c)
		p.history.check(c, nil)
	case action == 5 && len(p.clients) > 0:
		// The transport refuses a command of one session.
		c := p.clients[p.in.next()%len(p.clients)]
		p.sent++
		seq := uint64(0xfe)<<32 | p.sent
		message := toMark(string(c.identity))
		require.NoError(p.t, p.builder.Reply(c.id, seq, worldv2.ReplyCode_REPLY_CODE_MALFORMED, message))
		p.refused[c.id] = append(p.refused[c.id], seq)
	}
}

func (p *privacy) join(identity world.Identity, salt int) {
	p.t.Helper()

	c := &client{identity: identity, mirror: replica.NewMirror(p.catalog), before: replica.AllEntities()}

	var err error

	if salt%3 == 0 {
		c.interest = &hashInterest{shard: p.shard, salt: uint64(salt)}
		c.id, err = p.builder.Connect(identity, c.interest)
		c.before = c.interest.compute()
	} else {
		c.id, err = p.builder.Connect(identity, replica.Everything{})
	}

	require.NoError(p.t, err)
	c.heard = p.heard(identity)
	p.clients = append(p.clients, c)
	p.checkBaseline(c)
	p.history.check(c, nil)
}

func (p *privacy) leave(i int) {
	p.t.Helper()

	require.NoError(p.t, p.builder.Disconnect(p.clients[i].id))
	delete(p.refused, p.clients[i].id)
	p.clients = slices.Delete(p.clients, i, i+1)
}

// checkBaseline takes a baseline for the client, checks its bytes and applies it.
func (p *privacy) checkBaseline(c *client) {
	p.t.Helper()

	parts, err := p.builder.Baseline(c.id)
	require.NoError(p.t, err)

	p.owner = p.owners()

	for _, part := range parts {
		var msg worldv2.ServerMessage
		require.NoError(p.t, proto.Unmarshal(part, &msg))
		require.NotNil(p.t, msg.GetBaseline())

		p.checkMarks(c, part, c.heard)
		p.checkTables(c, msg.GetBaseline().GetTables(), c.heard)
		p.checkSingletons(msg.GetBaseline().GetSingletons())
		require.NoError(p.t, c.mirror.Apply(part))
	}
}

func (p *privacy) owners() map[world.Entity]world.Identity {
	out := map[world.Entity]world.Identity{}
	for _, e := range p.alive() {
		out[e] = p.shard.Owner(e)
	}

	return out
}

// tick runs one tick of scripted commands and checks every session's frame.
func (p *privacy) tick() {
	p.t.Helper()

	var inputs []world.Input

	for range p.in.next() % 4 {
		in := p.do(senders[p.in.next()%len(senders)], p.ops()...)
		if p.in.next()%5 == 0 {
			body, _ := in.Body.(Do)
			body.Reject = true
			in.Body = body
		}

		inputs = append(inputs, in)
	}

	p.owner = p.owners()
	rootsBefore := p.roots()
	result := p.testWorld.tick(inputs...)
	p.dead = append(p.dead, result.Changes.Destroyed...)

	maps.Copy(p.owner, p.owners())

	frames, err := p.builder.Build(result)
	require.NoError(p.t, err)
	require.Len(p.t, frames, len(p.clients))

	p.history.record()

	urgent := map[replicatest.Key]struct{}{}

	for _, ch := range result.Changes.Tables {
		entry, _ := p.catalog.ByType(ch.Entry.Type)
		for _, e := range ch.Urgent {
			urgent[replicatest.Key{Type: entry.ID, Entity: e}] = struct{}{}
		}
	}

	rootsAfter := p.roots()

	for i, c := range p.clients {
		require.Equal(p.t, c.id, frames[i].Session, "frames come in the order the sessions connected")

		msg := frames[i].AppendTo(nil)
		heard := p.heard(c.identity)
		p.checkFrame(c, msg, heard)
		require.NoError(p.t, c.mirror.Apply(msg))
		require.Zero(p.t, c.mirror.Gaps())

		after := replica.AllEntities()
		if c.interest != nil {
			after = c.interest.compute()
		}

		p.history.check(c, urgent)
		require.Equal(p.t, expectEvents(result, c, &after, rootsBefore, rootsAfter, heard), gotEvents(c.mirror))

		c.before, c.heard = after, heard
		if result.Changes.Reset {
			c.before = replica.EntitySet{}
		}

		delete(p.refused, c.id)
	}
}

// ops reads the ops of one command from the script.
func (p *privacy) ops() []Op {
	alive := p.alive()

	var ops []Op

	regs := 0

	for range p.in.next() % 8 {
		op := Op{
			Kind: uint8(1 + p.in.next()%int(opKinds-1)),
			Who:  string(owners[p.in.next()%len(owners)]),
			N:    int64(p.in.next() % 4),
		}

		switch pick := p.in.next(); {
		case pick >= 224 && regs > 0:
			op.Reg = uint8(1 + pick%regs)
		case pick >= 208 && len(p.dead) > 0:
			op.Entity = p.dead[pick%len(p.dead)]
		case len(alive) > 0:
			op.Entity = alive[pick%len(alive)]
		}

		if (op.Kind == opSpawn || op.Kind == opSpawnChild) && regs < registers {
			regs++
			op.Out = uint8(regs)
		}

		ops = append(ops, op)
	}

	return ops
}

// checkMarks searches the raw bytes of a message for the marks that say who may see a value: the
// session's identity or a group in heard.
func (p *privacy) checkMarks(c *client, msg []byte, heard []world.Identity) {
	p.t.Helper()

	require.NotContains(p.t, string(msg), markSecret, "session %s was sent private state", c.identity)

	for _, mark := range []string{markOwn, markTo} {
		rest := msg

		for {
			i := bytes.Index(rest, []byte(mark))
			if i < 0 {
				break
			}

			rest = rest[i+len(mark):]
			end := bytes.Index(rest, []byte(markEnd))
			require.GreaterOrEqual(p.t, end, 0)
			require.True(p.t, replicatest.Hears(c.identity, heard, world.Identity(rest[:end])),
				"session %s was sent a value marked %s%s", c.identity, mark, rest[:end])
		}
	}
}

// checkFrame checks a frame of a session that heard c.heard before the tick and heard after it.
func (p *privacy) checkFrame(c *client, msg []byte, heard []world.Identity) {
	p.t.Helper()

	var decoded worldv2.ServerMessage
	require.NoError(p.t, proto.Unmarshal(msg, &decoded))

	frame := decoded.GetTick()
	require.NotNil(p.t, frame)

	p.checkMarks(c, msg, heard)
	p.checkTables(c, frame.GetUpserts(), heard)
	p.checkSingletons(frame.GetSingletons())
	p.checkDeletes(c, frame.GetDeletes(), c.heard)
	p.checkEvents(c, frame.GetEvents(), heard)

	for _, reply := range frame.GetReplies() {
		seq := reply.GetSeq()
		if slices.Contains(p.refused[c.id], seq) {
			continue
		}

		require.Equal(p.t, seqBase(c.identity), seq&^0xffffffff,
			"session %s was sent the reply to command %#x", c.identity, seq)
	}
}

func (p *privacy) checkTables(c *client, tables []*worldv2.TableUpserts, heard []world.Identity) {
	p.t.Helper()

	for _, up := range tables {
		require.Len(p.t, up.GetGenerations(), len(up.GetIndexes()))
		require.Len(p.t, up.GetRows(), len(up.GetIndexes()))

		id := up.GetTypeId()
		require.Contains(
			p.t,
			[]uint32{
				typeID[Pub](p.testWorld),
				typeID[Slow](p.testWorld),
				typeID[Own](p.testWorld),
				typeID[OwnSlow](p.testWorld),
			},
			id,
			"a frame holds rows of a table that is not replicated",
		)

		for i, row := range up.GetRows() {
			e := world.Entity(uint64(up.GetIndexes()[i])<<32 | uint64(up.GetGenerations()[i]))

			switch id {
			case typeID[Own](p.testWorld):
				p.checkOwned(c, e, decodeAs[Own](p.testWorld, row).Mark, heard)
			case typeID[OwnSlow](p.testWorld):
				p.checkOwned(c, e, decodeAs[OwnSlow](p.testWorld, row).Mark, heard)
			}
		}
	}
}

// checkOwned fails unless e is owned by the client's identity or a group in heard, by the shard's
// own word and by the mark the row carries.
func (p *privacy) checkOwned(c *client, e world.Entity, mark string, heard []world.Identity) {
	p.t.Helper()

	owner, known := p.owner[e]
	require.True(p.t, known, "an Owner row of an entity that is not alive")
	require.True(p.t, replicatest.Hears(c.identity, heard, owner),
		"session %s was sent an Owner row of %s, owned by %q", c.identity, e, owner)
	require.Equal(p.t, ownMark(owner), mark)
}

func (p *privacy) checkSingletons(singles []*worldv2.SingletonUpsert) {
	p.t.Helper()

	for _, up := range singles {
		require.Contains(p.t, []uint32{typeID[Score](p.testWorld), typeID[Season](p.testWorld)}, up.GetTypeId(),
			"a frame holds a singleton that is not Public")
	}
}

// checkDeletes fails unless every deleted Owner row is of an entity owned by the client's identity
// or a group in heard, the groups it heard before the tick.
func (p *privacy) checkDeletes(c *client, deletes []*worldv2.TableDeletes, heard []world.Identity) {
	p.t.Helper()

	for _, del := range deletes {
		require.Len(p.t, del.GetGenerations(), len(del.GetIndexes()))

		id := del.GetTypeId()
		require.NotEqual(p.t, typeID[Secret](p.testWorld), id, "a frame names rows of a Private table")

		if id != typeID[Own](p.testWorld) && id != typeID[OwnSlow](p.testWorld) {
			continue
		}

		for i, idx := range del.GetIndexes() {
			e := world.Entity(uint64(idx)<<32 | uint64(del.GetGenerations()[i]))
			require.True(p.t, replicatest.Hears(c.identity, heard, p.owner[e]),
				"session %s was told of an Owner row of %s, owned by %q", c.identity, e, p.owner[e])
		}
	}
}

func (p *privacy) checkEvents(c *client, batches []*worldv2.EventBatch, heard []world.Identity) {
	p.t.Helper()

	for _, batch := range batches {
		for _, payload := range batch.GetPayloads() {
			switch batch.GetTypeId() {
			case typeID[Whisper](p.testWorld):
				to := world.Identity(decodeAs[Whisper](p.testWorld, payload).To)
				require.True(p.t, replicatest.Hears(c.identity, heard, to),
					"session %s was sent a Whisper to %s", c.identity, to)
			case typeID[Note](p.testWorld):
				to := world.Identity(decodeAs[Note](p.testWorld, payload).To)
				require.True(p.t, replicatest.Hears(c.identity, heard, to),
					"session %s was sent a Note to %s", c.identity, to)
			case typeID[Shout](p.testWorld), typeID[Seen](p.testWorld):
			default:
				require.Fail(p.t, "a frame holds an event of a type that is not an event")
			}
		}
	}
}

func decodeAs[T any](w *testWorld, b []byte) T {
	w.t.Helper()

	codec, err := wire.CodecFor[T](w.catalog)
	require.NoError(w.t, err)

	var v T
	require.NoError(w.t, codec.Decode(b, &v))

	return v
}
