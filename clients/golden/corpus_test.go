package golden_test

import (
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/argus-labs/world-engine/clients/golden"
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

var update = flag.Bool("update", false, "rewrite the golden corpus instead of checking it")

const (
	corpusDir = "corpus"
	howToFix  = "run `go test ./clients/golden -run TestCorpus -update` and commit the result"
)

// scenario is one file of the corpus.
type scenario struct {
	name  string
	build func(t *testing.T) *golden.Script
}

func scenarios() []scenario {
	return slices.Concat(shatterScenarios(), shapesScenarios(), syntheticScenarios())
}

// built is the file of every scenario, by file name.
type built struct {
	files    map[string][]byte
	messages int
	steps    int
}

func build(t *testing.T) built {
	t.Helper()

	out := built{files: make(map[string][]byte)}

	for _, sc := range scenarios() {
		script := sc.build(t)
		out.files[sc.name+golden.FileSuffix] = script.Bytes()
		out.messages += script.Messages()
		out.steps += script.Steps()
	}

	return out
}

// stale returns the names of the files of a corpus directory that are not what the scenarios
// produce: missing, different, or written by no scenario.
func (b built) stale(t *testing.T, dir string) []string {
	t.Helper()

	var names []string

	for name, want := range b.files {
		onDisk, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(onDisk) != string(want) {
			names = append(names, name)
		}
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	for _, entry := range entries {
		if _, ok := b.files[entry.Name()]; !ok {
			names = append(names, entry.Name())
		}
	}

	slices.Sort(names)

	return names
}

// TestCorpusIsCurrent builds every scenario from the frame proto and the real codecs and
// requires the checked-in corpus to hold exactly that. With -update it rewrites the corpus.
func TestCorpusIsCurrent(t *testing.T) {
	t.Parallel()

	corpus := build(t)

	if *update {
		require.NoError(t, os.MkdirAll(corpusDir, 0o755))

		for _, name := range corpus.stale(t, corpusDir) {
			path := filepath.Join(corpusDir, name)

			content, ours := corpus.files[name]
			if !ours {
				require.NoError(t, os.Remove(path))
				continue
			}

			require.NoError(t, os.WriteFile(path, content, 0o644))
		}
	}

	assert.Empty(t, corpus.stale(t, corpusDir), "the golden corpus is stale: "+howToFix)

	t.Logf("%d scenarios, %d server messages, %d steps with an expectation each",
		len(corpus.files), corpus.messages, corpus.steps)
}

// TestCorpusCheckCatchesEveryKindOfDrift: the check above reports a file that was edited, one
// that is missing and one that no scenario writes.
func TestCorpusCheckCatchesEveryKindOfDrift(t *testing.T) {
	t.Parallel()

	const recv = "\nrecv "

	corpus := build(t)
	names := slices.Sorted(maps.Keys(corpus.files))
	require.GreaterOrEqual(t, len(names), 2)

	dir := t.TempDir()
	for name, content := range corpus.files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), content, 0o600))
	}

	require.Empty(t, corpus.stale(t, dir))

	// One hex digit of one message, as a change to an encoder would leave it.
	edited := slices.Clone(corpus.files[names[0]])
	at := strings.Index(string(edited), recv)
	require.Positive(t, at)

	edited[at+len(recv)] ^= 1
	stray := "stray" + golden.FileSuffix

	require.NoError(t, os.WriteFile(filepath.Join(dir, names[0]), edited, 0o600))
	require.NoError(t, os.Remove(filepath.Join(dir, names[1])))
	require.NoError(t, os.WriteFile(filepath.Join(dir, stray), []byte("schema x\n"), 0o600))

	want := []string{names[0], names[1], stray}
	slices.Sort(want)
	assert.Equal(t, want, corpus.stale(t, dir))
}

// fixture is one shard whose types the scenarios carry.
type fixture struct {
	t *testing.T
	// name is what the corpus calls the schema, so that a client's test finds its generated code.
	name string
	cat  *wire.Catalog
	lock *wire.Lock
}

func newFixture(
	t *testing.T, name, lockText string, codecs []wire.Generated, modules ...cardinal.ModuleDef,
) fixture {
	t.Helper()

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, modules...)
	require.NoError(t, err)

	lock, err := wire.ParseLock(lockText)
	require.NoError(t, err)

	cat, err := wire.Bind(shard.Schema(), lock, codecs...)
	require.NoError(t, err)

	return fixture{t: t, name: name, cat: cat, lock: lock}
}

func (f fixture) script() *golden.Script {
	return golden.NewScript(f.name, f.cat, f.lock)
}

// enc returns the type ID and the payload of a registered value.
func (f fixture) enc(v any) (uint32, []byte) {
	f.t.Helper()

	id, payload, err := golden.Encode(f.cat, v)
	require.NoError(f.t, err)

	return id, payload
}

func (f fixture) typeID(v any) uint32 {
	id, _ := f.enc(v)
	return id
}

// command plays the step in which the client sends a command.
func (f fixture) command(s *golden.Script, body any) {
	f.t.Helper()
	require.NoError(f.t, s.Command(body))
}

func ent(index, generation uint32) cardinal.Entity {
	return cardinal.Entity(uint64(index)<<32 | uint64(generation))
}

// row is one row of a table: the entity and its value. In a delete the value only names the
// table.
type row struct {
	e cardinal.Entity
	v any
}

// upserts groups rows into TableUpserts. Consecutive rows of one type share an entry.
func (f fixture) upserts(rows ...row) []*cardinalv2.TableUpserts {
	var out []*cardinalv2.TableUpserts

	for _, r := range rows {
		id, payload := f.enc(r.v)
		if n := len(out); n == 0 || out[n-1].GetTypeId() != id {
			out = append(out, &cardinalv2.TableUpserts{TypeId: id})
		}

		last := out[len(out)-1]
		last.Indexes = append(last.Indexes, r.e.Index())
		last.Generations = append(last.Generations, r.e.Generation())
		last.Rows = append(last.Rows, payload)
	}

	return out
}

// deletes groups rows into TableDeletes. Consecutive rows of one type share an entry.
func (f fixture) deletes(rows ...row) []*cardinalv2.TableDeletes {
	var out []*cardinalv2.TableDeletes

	for _, r := range rows {
		id := f.typeID(r.v)
		if n := len(out); n == 0 || out[n-1].GetTypeId() != id {
			out = append(out, &cardinalv2.TableDeletes{TypeId: id})
		}

		last := out[len(out)-1]
		last.Indexes = append(last.Indexes, r.e.Index())
		last.Generations = append(last.Generations, r.e.Generation())
	}

	return out
}

// events groups events into batches. Consecutive events of one type share a batch.
func (f fixture) events(values ...any) []*cardinalv2.EventBatch {
	var out []*cardinalv2.EventBatch

	for _, v := range values {
		id, payload := f.enc(v)
		if n := len(out); n == 0 || out[n-1].GetTypeId() != id {
			out = append(out, &cardinalv2.EventBatch{TypeId: id})
		}

		out[len(out)-1].Payloads = append(out[len(out)-1].Payloads, payload)
	}

	return out
}

func (f fixture) singletons(values ...any) []*cardinalv2.SingletonUpsert {
	out := make([]*cardinalv2.SingletonUpsert, 0, len(values))

	for _, v := range values {
		id, payload := f.enc(v)
		out = append(out, &cardinalv2.SingletonUpsert{TypeId: id, Value: payload})
	}

	return out
}

func reply(seq uint64, code cardinalv2.ReplyCode, message string) *cardinalv2.Reply {
	return &cardinalv2.Reply{Seq: seq, Code: code, Message: message}
}

// marshal encodes a message the one way a stock encoder does.
func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()

	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	require.NoError(t, err)

	return b
}

// hello is an accepting ServerHello for the fixture's own schema, with no reconnect token: the
// hello of a shard from before the token, which a client reads as the one sequence space its
// identity ever had.
func (f fixture) hello(streamEpoch uint64, tickRate uint32) []byte {
	return f.helloIn(streamEpoch, tickRate, "")
}

// helloIn is an accepting ServerHello whose reconnect token names the sequence space the shard
// counts the client's commands in.
func (f fixture) helloIn(streamEpoch uint64, tickRate uint32, token string) []byte {
	hash := f.cat.SchemaHash()

	return f.helloWith(&cardinalv2.ServerHello{
		ProtocolEpoch:  f.cat.Epoch(),
		SchemaHash:     hash[:],
		StreamEpoch:    streamEpoch,
		Status:         cardinalv2.HelloStatus_HELLO_STATUS_OK,
		TickRate:       tickRate,
		ReconnectToken: []byte(token),
	})
}

func (f fixture) helloWith(hello *cardinalv2.ServerHello) []byte {
	return marshal(f.t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Hello{Hello: hello}})
}

func (f fixture) baseline(b *cardinalv2.Baseline) []byte {
	return marshal(f.t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Baseline{Baseline: b}})
}

func (f fixture) tick(frame *cardinalv2.TickFrame) []byte {
	return marshal(f.t, &cardinalv2.ServerMessage{Kind: &cardinalv2.ServerMessage_Tick{Tick: frame}})
}

// The helpers below write protobuf by hand, for the encodings FRAME.md allows and a stock
// encoder never produces.

// field appends a length-delimited field.
func field(b []byte, num protowire.Number, body []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), body)
}

// varint appends a varint field.
func varint(b []byte, num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), v)
}

// packed returns the body of a packed varint field.
func packed(values ...uint64) []byte {
	var b []byte
	for _, v := range values {
		b = protowire.AppendVarint(b, v)
	}

	return b
}

// fixed32 appends a 32-bit field: a float.
func fixed32(b []byte, num protowire.Number, v uint32) []byte {
	return protowire.AppendFixed32(protowire.AppendTag(b, num, protowire.Fixed32Type), v)
}

// fixed64 appends a 64-bit field: a double, an entity or a fixed-point number.
func fixed64(b []byte, num protowire.Number, v uint64) []byte {
	return protowire.AppendFixed64(protowire.AppendTag(b, num, protowire.Fixed64Type), v)
}

// zz is the zigzag encoding a signed integer travels in.
func zz(v int64) uint64 { return protowire.EncodeZigZag(v) }

// unknowns appends one field of every wire type under numbers no message uses: a varint, bytes,
// 32 bits, 64 bits, and a group that holds a field and another group.
func unknowns(b []byte, from protowire.Number) []byte {
	b = varint(b, from, 1<<40)
	b = field(b, from+1, []byte("from the future"))
	b = fixed32(b, from+2, 0xdeadbeef)
	b = fixed64(b, from+3, 0xfeedfacecafef00d)

	b = protowire.AppendTag(b, from+4, protowire.StartGroupType)
	b = varint(b, 1, 7)
	b = protowire.AppendTag(b, 2, protowire.StartGroupType)
	b = field(b, 3, []byte("in a group"))
	b = protowire.AppendTag(b, 2, protowire.EndGroupType)
	b = protowire.AppendTag(b, from+4, protowire.EndGroupType)

	return b
}

// nums returns the field numbers of a type of the lock, by field name.
func (f fixture) nums(typeName string) map[string]protowire.Number {
	f.t.Helper()

	t, ok := f.lock.Type(typeName)
	require.True(f.t, ok, typeName)

	out := make(map[string]protowire.Number, len(t.Fields))
	for _, field := range t.Fields {
		out[field.Name] = protowire.Number(field.Number)
	}

	return out
}

// rawUpserts is one row whose payload is written by hand, of the table of v's type.
func (f fixture) rawUpserts(v any, e cardinal.Entity, payload []byte) []*cardinalv2.TableUpserts {
	return []*cardinalv2.TableUpserts{{
		TypeId:      f.typeID(v),
		Indexes:     []uint32{e.Index()},
		Generations: []uint32{e.Generation()},
		Rows:        [][]byte{payload},
	}}
}
