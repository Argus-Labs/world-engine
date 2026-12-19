package conformance_test

import (
	"context"
	"net/http"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/tests/conformance/sample"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/gen"
	"github.com/argus-labs/world-engine/world/msgpack"
	"github.com/argus-labs/world-engine/world/server"
	"github.com/argus-labs/world-engine/world/session"
	worldsync "github.com/argus-labs/world-engine/world/sync"
)

func TestSchemaExcludesHostInputsAndGeneratesBothSDKs(t *testing.T) {
	t.Parallel()

	w, err := world.New(world.MakeFactory(sample.New))
	require.NoError(t, err)

	defer func() { _ = w.Close() }()

	s := w.Schema()
	for _, td := range s.Types {
		assert.NotEqual(t, "conf.HostNote", td.Name, "host Input must never enter client schema")
		assert.NotEqual(t, "session.Connected", td.Name)
		assert.NotEqual(t, "session.Disconnected", td.Name)
	}

	tsOut, err := gen.GenerateTypeScript(s)
	require.NoError(t, err)
	assert.Contains(t, string(tsOut), "export interface ConfRow")
	assert.Contains(t, string(tsOut), "i64: bigint;")
	assert.Contains(t, string(tsOut), "u64: bigint;")
	assert.Contains(t, string(tsOut), "ref: bigint;")

	csOut, err := gen.GenerateCSharp(s, gen.CSharpOptions{Namespace: "Conformance", ClassName: "Sample"})
	require.NoError(t, err)
	assert.Contains(t, string(csOut), "public readonly struct ConfRow")
	assert.Contains(t, string(csOut), "public sealed class SampleClient")
}

func TestMsgPackTolerantEvolutionAndMaliciousBounds(t *testing.T) {
	t.Parallel()

	type v1 struct {
		A int32
		B string
	}

	type v2 struct {
		A int32
		B string
		C map[string]int32
		D []string
	}

	c1, err := msgpack.CompileTyped[v1]()
	require.NoError(t, err)

	c2, err := msgpack.CompileTyped[v2]()
	require.NoError(t, err)

	// V2 bytes decoded by V1 client skips trailing fields cleanly.
	src2 := v2{A: 9, B: "hi", C: map[string]int32{"x": 1}, D: []string{"z"}}
	raw2 := c2.Append(nil, unsafe.Pointer(&src2))

	var dst1 v1
	require.NoError(t, c1.Decode(raw2, unsafe.Pointer(&dst1)))
	assert.Equal(t, v1{A: 9, B: "hi"}, dst1)

	// V1 bytes decoded by V2 client leaves missing fields zero with NON-NIL map!
	src1 := v1{A: 7, B: "old"}
	raw1 := c1.Append(nil, unsafe.Pointer(&src1))

	var dst2 v2
	require.NoError(t, c2.Decode(raw1, unsafe.Pointer(&dst2)))
	assert.Equal(t, int32(7), dst2.A)
	assert.Equal(t, "old", dst2.B)
	assert.NotNil(t, dst2.C, "missing trailing map must decode non-nil to prevent nil-map panic")

	// Malicious huge array header must fail pre-allocation bounds check immediately.
	malicious := []byte{0xdd, 0x7f, 0xff, 0xff, 0xff}
	require.ErrorIs(t, c2.Decode(malicious, unsafe.Pointer(&dst2)), msgpack.ErrLengthBound)

	// Malicious 70-deep nested array must fail MaxDepth=64 check.
	deep := make([]byte, 70)
	for i := range deep {
		deep[i] = 0x91
	}

	r := msgpack.NewReader(deep)
	require.ErrorIs(t, r.Skip(), msgpack.ErrMaxDepth)
}

func TestLiveWebSocketConformanceFullFlow(t *testing.T) {
	t.Parallel()

	srv, err := server.New(
		world.MakeFactory(sample.New),
		server.WithAddr("127.0.0.1:0"),
		server.WithAdminAddr("127.0.0.1:0"),
		server.WithTickRate(50),
		server.WithDevMode(true),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx) }()

	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	require.Eventually(t, func() bool {
		resp, reqErr := http.Get("http://" + srv.Addr() + "/readyz")
		if reqErr != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	wsURL := "ws://" + srv.Addr() + "/ws"

	// 1. Live client connects, seeds full-type row + private secret, verifies reject & orderIdx events.
	cli, err := session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash:     srv.SchemaHash(),
		SchemaRevision: 1,
		DevPlayer:      "alice",
	})
	require.NoError(t, err)

	defer func() { _ = cli.Close() }()

	pingCoder, err := msgpack.CompileTyped[sample.Ping]()
	require.NoError(t, err)

	sendAction := func(c *session.Client, a sample.Action) worldsync.DecodedReply {
		t.Helper()

		seq, sendErr := session.Send(c, "conf.Action", a)
		require.NoError(t, sendErr)

		for {
			tf, recvErr := c.NextTick(time.Now().Add(2 * time.Second))
			require.NoError(t, recvErr)

			for _, r := range tf.Replies {
				if r.Seq == seq {
					return r
				}
			}
		}
	}

	reply := sendAction(cli, sample.Action{Op: "seed", Note: "hello-v4"})
	assert.Equal(t, world.ReplyOK, reply.Code)

	rej := sendAction(cli, sample.Action{Op: "reject", Note: "nope"})
	assert.Equal(t, world.ReplyRejected, rej.Code)
	assert.Equal(t, "denied: nope", rej.Message)

	// Verify interleaved Broadcast + To events preserve strict orderIdx order 0..4!
	evSeq, err := session.Send(cli, "conf.Action", sample.Action{Op: "events"})
	require.NoError(t, err)

	var tags []string

	for len(tags) == 0 {
		tf, recvErr := cli.NextTick(time.Now().Add(2 * time.Second))
		require.NoError(t, recvErr)

		for _, ev := range tf.Events {
			var p sample.Ping
			require.NoError(t, pingCoder.Decode(ev.Payload, unsafe.Pointer(&p)))
			tags = append(tags, p.Tag)
		}

		for _, r := range tf.Replies {
			if r.Seq == evSeq {
				assert.Equal(t, world.ReplyOK, r.Code)
			}
		}
	}

	assert.Equal(t, []string{"b0", "t1", "b2", "t3", "b4"}, tags)

	// 2. Bulk seed 120 rows so a fresh client receives CompressedBaseline (kind=5, raw DEFLATE > 4 KiB).
	bulkReply := sendAction(cli, sample.Action{Op: "bulk", Count: 120})
	assert.Equal(t, world.ReplyOK, bulkReply.Code)

	cli2, err := session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash:     srv.SchemaHash(),
		SchemaRevision: 1,
		DevPlayer:      "bob",
	})
	require.NoError(t, err)

	defer func() { _ = cli2.Close() }()

	rowMapID := msgpack.TypeID("conf.Row")
	rows := cli2.Mirror().Maps[rowMapID]
	assert.GreaterOrEqual(t, len(rows), 121)

	// 3. Incompatible older client gets terminal 4004 UpdateRequired.
	_, err = session.Dial(t.Context(), wsURL, session.ClientOptions{
		SchemaHash:     "deadbeef",
		SchemaRevision: 0,
		DevPlayer:      "stale",
	})
	require.Error(t, err)

	var closeErr *session.CloseError
	require.ErrorAs(t, err, &closeErr)
	assert.Equal(t, session.EndUpdateRequired, closeErr.End)
	assert.Equal(t, session.CloseUpdateRequired, closeErr.Code)
}
