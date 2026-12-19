package conformance_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/tests/conformance/sample"
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/gen"
	"github.com/argus-labs/world-engine/world/server"
)

func repoRoot(t *testing.T) string {
	t.Helper()

	wd, err := os.Getwd()
	require.NoError(t, err)

	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func startConformanceServer(t *testing.T) (*server.Server, string) {
	t.Helper()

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

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	require.Eventually(t, func() bool {
		resp, reqErr := http.Get("http://" + srv.Addr() + "/readyz")
		if reqErr != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	return srv, "ws://" + srv.Addr() + "/ws"
}

func TestCrossRuntimeLiveTypeScriptConformance(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}

	root := repoRoot(t)
	sdkDir := filepath.Join(root, "sdk", "typescript")
	tsxBin := filepath.Join(sdkDir, "node_modules", ".bin", "tsx")

	if _, err := os.Stat(tsxBin); err != nil {
		t.Skip("sdk/typescript node_modules not installed")
	}

	srv, wsURL := startConformanceServer(t)

	tsGen, err := gen.GenerateTypeScript(srv.Schema())
	require.NoError(t, err)

	tmp := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "package.json"), []byte(`{"type":"module"}`), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(sdkDir, "node_modules"), filepath.Join(tmp, "node_modules")))

	// Point generated import directly at the built zero-dep dist/index.js.
	sdkDist := filepath.Join(sdkDir, "dist", "index.js")
	genSrc := replaceImport(string(tsGen), `"@argus-labs/world"`, fmt.Sprintf("%q", sdkDist))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "sample.gen.ts"), []byte(genSrc), 0o600))

	runner := fmt.Sprintf(`
import assert from "node:assert/strict";
import { CommandError, openShard, type StreamEnd } from %q;
import { connect, SCHEMA } from "./sample.gen.ts";

const wsUrl = %q;

const c1 = connect({ url: wsUrl, devPlayer: "ts-alice", reconnect: false });
await c1.ready;

assert.equal(c1.vars.confConfig.get()?.round, 1);
assert.equal(c1.vars.confConfig.get()?.title, "v4-conformance");

await c1.commands.confAction({ op: "seed", count: 0, note: "from-ts" });
assert.equal(c1.maps.confRow.size, 1);
const [id, row] = Array.from(c1.maps.confRow.entries())[0];
assert.equal(typeof id, "bigint");
assert.equal(row.flag, true);
assert.equal(row.i8, -120);
assert.equal(row.i16, -32000);
assert.equal(row.i32, -1000000);
assert.equal(row.i64, -9007199254740993n);
assert.equal(row.u8, 250);
assert.equal(row.u16, 65000);
assert.equal(row.u32, 4000000000);
assert.equal(row.u64, 9007199254740993n);
assert.equal(row.ref, id);
assert.equal(row.f32, 1.5);
assert.equal(row.f64, 3.141592653589793);
assert.equal(row.label, "from-ts");
assert.deepEqual(Array.from(row.raw), [0xde, 0xad, 0xbe, 0xef]);
assert.deepEqual(row.fixed3, [-1, 0, 1]);
assert.deepEqual(row.tags, ["alpha", "beta"]);
assert.equal(row.scores.get("a"), 1);
assert.equal(row.scores.get("b"), 2);
assert.deepEqual(row.pos, { x: 12.5, y: -3.25 });
assert.deepEqual(row.history, [{ x: 1, y: 2 }, { x: 3, y: 4 }]);
assert.equal(c1.playerVars.confSecret.get()?.ownerID, id);
assert.equal(c1.playerVars.confSecret.get()?.tokens, 9007199254740993n);

await assert.rejects(
  c1.commands.confAction({ op: "reject", count: 0, note: "ts-nope" }),
  (err) => err instanceof CommandError && err.code === "rejected" && err.message === "denied: ts-nope",
);

const evs: string[] = [];
c1.events.confNotice.on((p) => evs.push(p.tag + ":" + p.value.toString()));
c1.events.confDirect.on((p) => evs.push(p.tag + ":" + p.value.toString()));
await c1.commands.confAction({ op: "events", count: 0, note: "" });
assert.deepEqual(evs, ["b0:42", "t1:9007199254740993", "b2:-9007199254740993", "t3:0", "b4:7"]);

// Bulk 120 rows -> fresh client must decode CompressedBaseline (kind=5, raw DEFLATE > 4 KiB).
await c1.commands.confAction({ op: "bulk", count: 120, note: "" });
const c2 = connect({ url: wsUrl, devPlayer: "ts-bob", reconnect: false });
await c2.ready;
assert.ok(c2.maps.confRow.size >= 121, "expected >=121 rows from compressed baseline");
c2.close();
c1.close();

// Stale schema must terminate with 4004 update_required.
let end: StreamEnd | undefined;
const bad = openShard(
  { url: wsUrl, devPlayer: "ts-stale", reconnect: false },
  { ...SCHEMA, schemaHash: "deadbeef", schemaRevision: 0n, acceptedHashes: [] },
  () => ({}),
);
bad.onEnd((e) => { end = e; });
await assert.rejects(bad.ready);
assert.equal(end?.kind, "update_required");
assert.equal(end?.code, 4004);
assert.equal(end?.terminal, true);
console.log("TS_CONFORMANCE_OK");
`, sdkDist, wsURL)

	runnerPath := filepath.Join(tmp, "run.ts")
	require.NoError(t, os.WriteFile(runnerPath, []byte(runner), 0o600))

	cmd := exec.CommandContext(t.Context(), tsxBin, runnerPath)
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "TS cross-runtime conformance failed:\n%s", string(out))
	require.Contains(t, string(out), "TS_CONFORMANCE_OK")
}

func TestCrossRuntimeLiveCSharpConformance(t *testing.T) {
	if _, err := exec.LookPath("dotnet"); err != nil {
		t.Skip("dotnet not installed")
	}

	root := repoRoot(t)
	coreProj := filepath.Join(root, "sdk", "csharp", "src", "WorldEngine.World", "WorldEngine.World.csproj")

	srv, wsURL := startConformanceServer(t)

	csGen, err := gen.GenerateCSharp(srv.Schema(), gen.CSharpOptions{
		Namespace: "Conformance",
		ClassName: "Sample",
	})
	require.NoError(t, err)

	tmp := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "Sample.g.cs"), csGen, 0o600))

	csproj := fmt.Sprintf(`<Project Sdk="Microsoft.NET.Sdk">
  <PropertyGroup>
    <OutputType>Exe</OutputType>
    <TargetFramework>net10.0</TargetFramework>
    <Nullable>enable</Nullable>
    <TreatWarningsAsErrors>true</TreatWarningsAsErrors>
  </PropertyGroup>
  <ItemGroup>
    <ProjectReference Include=%q />
  </ItemGroup>
</Project>
`, coreProj)
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "Runner.csproj"), []byte(csproj), 0o600))

	program := fmt.Sprintf(`using System;
using System.Collections.Generic;
using System.Threading;
using System.Threading.Tasks;
using Conformance;
using WorldEngine.World;

static class Program
{
    static async Task PumpUntil(ShardSession s, Func<bool> cond, int timeoutMs = 5000)
    {
        var deadline = Environment.TickCount64 + timeoutMs;
        while (!cond())
        {
            s.Poll();
            s.FlushCommands();
            if (Environment.TickCount64 > deadline)
                throw new TimeoutException("timed out waiting for condition");
            await Task.Delay(5);
        }
    }

    static async Task<Result> SendAndWait(ShardSession s, Task<Result> sendTask)
    {
        s.FlushCommands();
        await PumpUntil(s, () => sendTask.IsCompleted);
        return await sendTask;
    }

    static async Task Main()
    {
        var uri = new Uri(%q);

        using var c1 = new SampleClient();
        await c1.Session.ConnectAsync(uri, new ConnectOptions { DevPlayer = "cs-alice" });
        await PumpUntil(c1.Session, () => c1.Session.Ready);

        if (!c1.Vars.ConfConfig.TryGet(out var cfg) || cfg.Round != 1 || cfg.Title != "v4-conformance")
            throw new Exception("bad config");

        var seedRes = await SendAndWait(c1.Session, c1.Commands.ConfAction(new ConfAction("seed", 0, "from-cs")));
        if (!seedRes.Ok) throw new Exception("seed failed: " + seedRes.Message);
        if (c1.Maps.ConfRow.Count != 1) throw new Exception("expected 1 row");

        ulong firstId = 0;
        ConfRow row = default;
        foreach (var kv in c1.Maps.ConfRow.Entries) { firstId = kv.Key; row = kv.Value; break; }
        if (!row.Flag || row.I8 != -120 || row.I16 != -32000 || row.I32 != -1000000 || row.I64 != -9007199254740993L)
            throw new Exception("signed fields mismatch");
        if (row.U8 != 250 || row.U16 != 65000 || row.U32 != 4000000000u ||
            row.U64 != 9007199254740993UL || row.Ref != firstId)
            throw new Exception("unsigned fields mismatch");
        if (row.F32 != 1.5f || row.F64 != 3.141592653589793 || row.Label != "from-cs")
            throw new Exception("float/string mismatch");
        if (row.Raw.Length != 4 || row.Raw[0] != 0xde || row.Raw[3] != 0xef)
            throw new Exception("raw bytes mismatch");
        if (row.Fixed3.Count != 3 || row.Fixed3[0] != -1 || row.Fixed3[2] != 1)
            throw new Exception("fixed3 mismatch");
        if (row.Tags.Count != 2 || row.Tags[0] != "alpha" || row.Tags[1] != "beta")
            throw new Exception("tags mismatch");
        if (row.Scores.Count != 2 || row.Scores["a"] != 1 || row.Scores["b"] != 2)
            throw new Exception("scores map mismatch");
        if (row.Pos.X != 12.5f || row.Pos.Y != -3.25f || row.History.Count != 2)
            throw new Exception("nested struct mismatch");
        if (!c1.PlayerVars.ConfSecret.TryGet(out var sec) || sec.OwnerID != firstId || sec.Tokens != 9007199254740993UL)
            throw new Exception("player var mismatch");

        var rej = await SendAndWait(c1.Session, c1.Commands.ConfAction(new ConfAction("reject", 0, "cs-nope")));
        if (rej.Code != ReplyCode.Rejected || rej.Message != "denied: cs-nope")
            throw new Exception("reject mismatch: " + rej.Code + " " + rej.Message);

        var evs = new List<string>();
        c1.Events.ConfNotice.Received += (p, _) => evs.Add(p.Tag + ":" + p.Value);
        c1.Events.ConfDirect.Received += (p, _) => evs.Add(p.Tag + ":" + p.Value);
        var evRes = await SendAndWait(c1.Session, c1.Commands.ConfAction(new ConfAction("events", 0, "")));
        if (!evRes.Ok) throw new Exception("events failed");
        var expected = "b0:42,t1:9007199254740993,b2:-9007199254740993,t3:0,b4:7";
        if (string.Join(",", evs) != expected)
            throw new Exception("event order mismatch: " + string.Join(",", evs));

        // Bulk 120 rows -> fresh C# client must decode CompressedBaseline (kind=5, raw DEFLATE > 4 KiB).
        var bulkRes = await SendAndWait(c1.Session, c1.Commands.ConfAction(new ConfAction("bulk", 120, "")));
        if (!bulkRes.Ok) throw new Exception("bulk failed");

        using var c2 = new SampleClient();
        await c2.Session.ConnectAsync(uri, new ConnectOptions { DevPlayer = "cs-bob" });
        await PumpUntil(c2.Session, () => c2.Session.Ready);
        if (c2.Maps.ConfRow.Count < 121)
            throw new Exception("expected >=121 rows from compressed baseline, got " + c2.Maps.ConfRow.Count);

        // Stale schema must terminate with 4004 UpdateRequired.
        var badSchema = new WorldSchema(4u, "deadbeef", 0UL, Array.Empty<string>(), Array.Empty<ITypeDescriptor>());
        using var bad = new ShardSession(badSchema);
        StreamEnd? ended = null;
        bad.Ended += e => ended = e;
        await bad.ConnectAsync(uri, new ConnectOptions { DevPlayer = "cs-stale" });
        await PumpUntil(bad, () => ended.HasValue);
        if (ended!.Value.Kind != StreamEndKind.UpdateRequired ||
            ended.Value.CloseCode != 4004 || !ended.Value.IsTerminal)
            throw new Exception("unexpected stale end: " + ended.Value.Kind + " " + ended.Value.CloseCode);

        Console.WriteLine("CS_CONFORMANCE_OK");
    }
}
`, wsURL)
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "Program.cs"), []byte(program), 0o600))

	cmd := exec.CommandContext(t.Context(), "dotnet", "run", "--configuration", "Release")
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "C# cross-runtime conformance failed:\n%s", string(out))
	require.Contains(t, string(out), "CS_CONFORMANCE_OK")
}

func replaceImport(src, oldStr, newStr string) string {
	for i := 0; i+len(oldStr) <= len(src); i++ {
		if src[i:i+len(oldStr)] == oldStr {
			return src[:i] + newStr + src[i+len(oldStr):]
		}
	}

	return src
}
