using System;
using System.Collections.Generic;
using System.IO;
using System.IO.Compression;
using System.Net;
using System.Net.Sockets;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    internal sealed class FakeTransport : ITransport
    {
        public readonly List<byte[]> Sent = new List<byte[]>();
        public Uri? ConnectedUri { get; private set; }
        public int CloseCode { get; private set; }
        public string CloseReason { get; private set; } = string.Empty;
        public bool IsDisposed { get; private set; }

        public event Action<byte[]>? MessageReceived;
        public event Action<StreamEnd>? Closed;

        public Task ConnectAsync(Uri uri, CancellationToken ct = default)
        {
            ConnectedUri = uri;
            return Task.CompletedTask;
        }

        public Task SendAsync(ReadOnlyMemory<byte> payload, CancellationToken ct = default)
        {
            Sent.Add(payload.ToArray());
            return Task.CompletedTask;
        }

        public Task CloseAsync(int code = WebSocketCloseCodes.Normal, string reason = "", CancellationToken ct = default)
        {
            CloseCode = code;
            CloseReason = reason;
            Closed?.Invoke(StreamEnd.FromClose(code, reason));
            return Task.CompletedTask;
        }

        public void Deliver(byte[] frame) => MessageReceived?.Invoke(frame);

        public void SimulateClose(int code, string reason = "") => Closed?.Invoke(StreamEnd.FromClose(code, reason));

        public void Dispose() => IsDisposed = true;
    }

    internal static class WireFrameHelper
    {
        public static List<ulong> DecodeBatchSeqs(List<byte[]> sentFrames)
        {
            var seqs = new List<ulong>();
            // Skip frame 0 (ClientHello).
            for (int i = 1; i < sentFrames.Count; i++)
            {
                var r = new MsgPackReader(sentFrames[i]);
                Assert.That(r.ReadArrayHeader(), Is.EqualTo(2));
                if (r.ReadUInt32() != 2u) continue;
                int count = r.ReadArrayHeader();
                for (int j = 0; j < count; j++)
                {
                    Assert.That(r.ReadArrayHeader(), Is.EqualTo(3));
                    seqs.Add(r.ReadUInt64());
                    r.ReadUInt32();
                    r.ReadBytesSpan();
                }
            }

            return seqs;
        }

        public static byte[] ServerHello(
            HelloStatus status,
            string hash = "hash-v1",
            ulong rev = 1,
            uint tickRate = 20,
            string sessionId = "sess-1",
            string message = "")
        {
            var w = new MsgPackWriter();
            w.WriteArrayHeader(2);
            w.WriteUInt64(1);
            w.WriteArrayHeader(6);
            w.WriteUInt64((ulong)status);
            w.WriteString(hash);
            w.WriteUInt64(rev);
            w.WriteUInt64(tickRate);
            w.WriteString(sessionId);
            w.WriteString(message);
            return w.ToArray();
        }

        public static byte[] BaselineBody(
            ulong tick,
            bool reset,
            (uint TypeId, byte[] Rows)[]? maps = null,
            (uint TypeId, byte[] Value)[]? vars = null,
            (uint TypeId, byte[] Value)[]? players = null)
        {
            maps ??= Array.Empty<(uint, byte[])>();
            vars ??= Array.Empty<(uint, byte[])>();
            players ??= Array.Empty<(uint, byte[])>();

            var w = new MsgPackWriter();
            w.WriteArrayHeader(5);
            w.WriteUInt64(tick);
            w.WriteBool(reset);

            w.WriteArrayHeader(maps.Length);
            foreach (var (tid, rows) in maps)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(tid);
                w.WriteBytes(rows);
            }

            w.WriteArrayHeader(vars.Length);
            foreach (var (tid, val) in vars)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(tid);
                w.WriteBytes(val);
            }

            w.WriteArrayHeader(players.Length);
            foreach (var (tid, val) in players)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(tid);
                w.WriteBytes(val);
            }

            return w.ToArray();
        }

        public static byte[] BaselineFrame(byte[] body)
        {
            var w = new MsgPackWriter();
            w.WriteArrayHeader(2);
            w.WriteUInt64(2);
            var env = w.ToArray();
            var full = new byte[env.Length + body.Length];
            Buffer.BlockCopy(env, 0, full, 0, env.Length);
            Buffer.BlockCopy(body, 0, full, env.Length, body.Length);
            return full;
        }

        public static byte[] CompressedBaselineFrame(byte[] body)
        {
            using var ms = new MemoryStream();
            using (var ds = new DeflateStream(ms, CompressionLevel.Fastest, leaveOpen: true))
            {
                ds.Write(body, 0, body.Length);
            }

            byte[] compressed = ms.ToArray();
            var w = new MsgPackWriter();
            w.WriteArrayHeader(2);
            w.WriteUInt64(5);
            w.WriteArrayHeader(1);
            w.WriteBytes(compressed);
            return w.ToArray();
        }

        public static byte[] SharedBlock(
            (uint TypeId, byte[] Rows)[]? mapUpserts = null,
            (uint TypeId, byte[] Keys)[]? mapDeletes = null,
            (uint TypeId, byte[] Value)[]? vars = null,
            (uint OrderIdx, uint TypeId, byte[] Payload)[]? bcastEvents = null)
        {
            mapUpserts ??= Array.Empty<(uint, byte[])>();
            mapDeletes ??= Array.Empty<(uint, byte[])>();
            vars ??= Array.Empty<(uint, byte[])>();
            bcastEvents ??= Array.Empty<(uint, uint, byte[])>();

            var w = new MsgPackWriter();
            w.WriteArrayHeader(4);

            w.WriteArrayHeader(mapUpserts.Length);
            foreach (var (tid, rows) in mapUpserts)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(tid);
                w.WriteBytes(rows);
            }

            w.WriteArrayHeader(mapDeletes.Length);
            foreach (var (tid, keys) in mapDeletes)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(tid);
                w.WriteBytes(keys);
            }

            w.WriteArrayHeader(vars.Length);
            foreach (var (tid, val) in vars)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(tid);
                w.WriteBytes(val);
            }

            w.WriteArrayHeader(bcastEvents.Length);
            foreach (var (ord, tid, payload) in bcastEvents)
            {
                w.WriteArrayHeader(3);
                w.WriteUInt64(ord);
                w.WriteUInt64(tid);
                w.WriteBytes(payload);
            }

            return w.ToArray();
        }

        public static byte[] OwnBlock(
            (uint TypeId, byte[] Value)[]? playerUpserts = null,
            uint[]? playerDeletes = null,
            (uint OrderIdx, uint TypeId, byte[] Payload)[]? toEvents = null,
            (ulong Seq, ReplyCode Code, string Message)[]? replies = null)
        {
            playerUpserts ??= Array.Empty<(uint, byte[])>();
            playerDeletes ??= Array.Empty<uint>();
            toEvents ??= Array.Empty<(uint, uint, byte[])>();
            replies ??= Array.Empty<(ulong, ReplyCode, string)>();

            var w = new MsgPackWriter();
            w.WriteArrayHeader(4);

            w.WriteArrayHeader(playerUpserts.Length);
            foreach (var (tid, val) in playerUpserts)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(tid);
                w.WriteBytes(val);
            }

            w.WriteArrayHeader(playerDeletes.Length);
            foreach (uint tid in playerDeletes)
            {
                w.WriteUInt64(tid);
            }

            w.WriteArrayHeader(toEvents.Length);
            foreach (var (ord, tid, payload) in toEvents)
            {
                w.WriteArrayHeader(3);
                w.WriteUInt64(ord);
                w.WriteUInt64(tid);
                w.WriteBytes(payload);
            }

            w.WriteArrayHeader(replies.Length);
            foreach (var (seq, code, msg) in replies)
            {
                w.WriteArrayHeader(3);
                w.WriteUInt64(seq);
                w.WriteUInt64((ulong)code);
                w.WriteString(msg);
            }

            return w.ToArray();
        }

        public static byte[] TickFrame(ulong tick, bool reset, byte[]? sharedBlock, byte[]? ownBlock = null)
        {
            var w = new MsgPackWriter();
            w.WriteArrayHeader(2);
            w.WriteUInt64(3);
            w.WriteArrayHeader(4);
            w.WriteUInt64(tick);
            w.WriteBool(reset);
            w.WriteBytes(sharedBlock);
            w.WriteBytes(ownBlock);
            return w.ToArray();
        }

        public static byte[] GoodbyeFrame(GoodbyeReason reason, string message)
        {
            var w = new MsgPackWriter();
            w.WriteArrayHeader(2);
            w.WriteUInt64(4);
            w.WriteArrayHeader(2);
            w.WriteUInt64((ulong)reason);
            w.WriteString(message);
            return w.ToArray();
        }

        public static byte[] EncodeInt32(int v)
        {
            var w = new MsgPackWriter();
            w.WriteInt64(v);
            return w.ToArray();
        }

        public static byte[] EncodeString(string s)
        {
            var w = new MsgPackWriter();
            w.WriteString(s);
            return w.ToArray();
        }

        public static byte[] EncodeMapRows(params (ulong Key, int Value)[] rows)
        {
            var w = new MsgPackWriter();
            w.WriteArrayHeader(rows.Length);
            foreach (var (k, v) in rows)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(k);
                w.WriteInt64(v);
            }

            return w.ToArray();
        }

        public static byte[] EncodeDeleteKeys(params ulong[] keys)
        {
            var w = new MsgPackWriter();
            w.WriteArrayHeader(keys.Length);
            foreach (ulong k in keys)
            {
                w.WriteUInt64(k);
            }

            return w.ToArray();
        }
    }

    public sealed class SessionTests
    {
        private static readonly SyncMapType<ulong, int> ScoresMap = new SyncMapType<ulong, int>(
            101u, "game.Score", (ref MsgPackReader r) => r.ReadUInt64(), (ref MsgPackReader r) => r.ReadInt32());

        private static readonly SyncVarType<uint> RoundVar = new SyncVarType<uint>(
            102u, "game.Round", (ref MsgPackReader r) => r.ReadUInt32());

        private static readonly SyncPlayerType<int> HandVar = new SyncPlayerType<int>(
            103u, "game.Hand", (ref MsgPackReader r) => r.ReadInt32());

        private static readonly CommandType<int> MoveCmd = new CommandType<int>(
            104u, "game.Move",
            (ref MsgPackReader r) => r.ReadInt32(),
            (MsgPackWriter w, in int v) => w.WriteInt64(v));

        private static readonly EventType<string> PingEvent = new EventType<string>(
            105u, "game.Ping", (ref MsgPackReader r) => r.ReadString());

        private static readonly WorldSchema TestSchema = new WorldSchema(
            4u,
            "hash-v2",
            2UL,
            new[] { "hash-v1" },
            new ITypeDescriptor[] { ScoresMap, RoundVar, HandVar, MoveCmd, PingEvent });

        [Test]
        public async Task ClientHelloEncodesExactV4WireEnvelope()
        {
            var tr = new FakeTransport();
            using var session = new ShardSession(TestSchema);

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions
            {
                AuthToken = "jwt-secret",
                DevPlayer = "alice",
                Transport = tr,
            });

            Assert.That(session.Status, Is.EqualTo(SessionStatus.Connecting));
            Assert.That(tr.Sent.Count, Is.EqualTo(1));

            var r = new MsgPackReader(tr.Sent[0]);
            Assert.That(r.ReadArrayHeader(), Is.EqualTo(2));
            Assert.That(r.ReadUInt32(), Is.EqualTo(1u)); // ClientFrameHello
            Assert.That(r.ReadArrayHeader(), Is.EqualTo(6));
            Assert.That(r.ReadUInt32(), Is.EqualTo(4u));
            Assert.That(r.ReadString(), Is.EqualTo("hash-v2"));
            Assert.That(r.ReadUInt64(), Is.EqualTo(2UL));
            Assert.That(r.ReadArrayHeader(), Is.EqualTo(1));
            Assert.That(r.ReadString(), Is.EqualTo("hash-v1"));
            Assert.That(r.ReadString(), Is.EqualTo("jwt-secret"));
            Assert.That(r.ReadString(), Is.EqualTo("alice"));
            Assert.That(r.Remaining, Is.Zero);
        }

        [Test]
        public async Task ServerHelloHandlesAllFiveStatusesAndUpdateRequiredIsTerminal()
        {
            var cases = new[]
            {
                (HelloStatus.UpdateRequired, StreamEndKind.UpdateRequired, 4004, SessionStatus.UpdateRequired, true, false),
                (HelloStatus.Unauthorized, StreamEndKind.Unauthorized, 4003, SessionStatus.Disconnected, false, false),
                (HelloStatus.Rejected, StreamEndKind.Failed, 4008, SessionStatus.Failed, true, false),
                (HelloStatus.ServerOlder, StreamEndKind.Unavailable, 4007, SessionStatus.Disconnected, false, true),
            };

            foreach (var (helloStatus, expectedKind, expectedCode, expectedSessionStatus, terminal, mayReconnect) in cases)
            {
                var tr = new FakeTransport();
                using var session = new ShardSession(TestSchema);
                StreamEnd? ended = null;
                session.Ended += e => ended = e;

                await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
                tr.Deliver(WireFrameHelper.ServerHello(helloStatus, "srv-hash", 5, 20, "", "reason-" + helloStatus));
                session.Poll();

                Assert.That(ended.HasValue, Is.True);
                Assert.That(ended!.Value.Kind, Is.EqualTo(expectedKind));
                Assert.That(ended.Value.CloseCode, Is.EqualTo(expectedCode));
                Assert.That(ended.Value.IsTerminal, Is.EqualTo(terminal));
                Assert.That(ended.Value.MayReconnect, Is.EqualTo(mayReconnect));
                Assert.That(session.Status, Is.EqualTo(expectedSessionStatus));
                Assert.That(session.Ready, Is.False);

                if (helloStatus == HelloStatus.UpdateRequired)
                {
                    Assert.ThrowsAsync<InvalidOperationException>(() =>
                        session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = new FakeTransport() }));
                }
            }

            // HelloOK transitions to Syncing and records server metadata.
            {
                var tr = new FakeTransport();
                using var session = new ShardSession(TestSchema);
                await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
                tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok, "hash-v2", 2, 30, "sess-42"));
                session.Poll();

                Assert.That(session.Status, Is.EqualTo(SessionStatus.Syncing));
                Assert.That(session.TickRate, Is.EqualTo(30u));
                Assert.That(session.SessionId, Is.EqualTo("sess-42"));
                Assert.That(session.ServerSchemaHash, Is.EqualTo("hash-v2"));
                Assert.That(session.ServerSchemaRevision, Is.EqualTo(2UL));
            }
        }

        [TestCase(false)]
        [TestCase(true)]
        public async Task BaselineAndCompressedBaselinePopulateStoresAndSkipUnknownTypeIds(bool compressed)
        {
            var tr = new FakeTransport();
            using var session = new ShardSession(TestSchema);
            bool baselineFired = false;
            session.BaselineApplied += () => baselineFired = true;

            var scores = session.Map(ScoresMap);
            var round = session.Var(RoundVar);
            var hand = session.PlayerVar(HandVar);

            Assert.That(round.HasValue, Is.False);
            Assert.That(hand.HasValue, Is.False);
            Assert.Throws<InvalidOperationException>(() => _ = round.Value);
            Assert.Throws<InvalidOperationException>(() => _ = hand.Value);

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok, tickRate: 20, sessionId: "s-1"));

            // Include known + unknown typeIds (9999) in maps, vars, and playerVars.
            var rows = new (ulong, int)[compressed ? 200 : 3];
            for (int i = 0; i < rows.Length; i++)
            {
                rows[i] = ((ulong)(100 - i + 1000), i * 10);
            }

            byte[] body = WireFrameHelper.BaselineBody(
                tick: 50,
                reset: false,
                maps: new[]
                {
                    (9999u, WireFrameHelper.EncodeMapRows((1UL, 999))),
                    (ScoresMap.TypeId, WireFrameHelper.EncodeMapRows(rows)),
                },
                vars: new[]
                {
                    (9998u, WireFrameHelper.EncodeInt32(123)),
                    (RoundVar.TypeId, WireFrameHelper.EncodeInt32(7)),
                },
                players: new[]
                {
                    (9997u, WireFrameHelper.EncodeInt32(55)),
                    (HandVar.TypeId, WireFrameHelper.EncodeInt32(42)),
                });

            tr.Deliver(compressed ? WireFrameHelper.CompressedBaselineFrame(body) : WireFrameHelper.BaselineFrame(body));
            Assert.That(session.Poll(), Is.EqualTo(2));

            Assert.That(baselineFired, Is.True);
            Assert.That(session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(session.Ready, Is.True);
            Assert.That(session.Tick, Is.EqualTo(50UL));
            Assert.That(scores.Count, Is.EqualTo(rows.Length));

            // Verify insertion order is preserved identically to baseline wire order.
            int idx = 0;
            foreach (ulong k in scores.Keys)
            {
                Assert.That(k, Is.EqualTo(rows[idx].Item1));
                Assert.That(scores[k], Is.EqualTo(rows[idx].Item2));
                idx++;
            }

            Assert.That(round.HasValue, Is.True);
            Assert.That(round.Value, Is.EqualTo(7u));
            Assert.That(hand.HasValue, Is.True);
            Assert.That(hand.Value, Is.EqualTo(42));
        }

        [Test]
        public async Task TickAppliesDeltasSkipsUnknownTypeIdsMergesEventsInOrderAndCompletesAllReplyCodes()
        {
            var tr = new FakeTransport();
            using var session = new ShardSession(TestSchema);

            var scores = session.Map(ScoresMap);
            var round = session.Var(RoundVar);
            var hand = session.PlayerVar(HandVar);
            var pings = session.Events(PingEvent);

            var mapChanges = new List<(ulong Key, RowChange Change)>();
            scores.Changed += (k, c) => mapChanges.Add((k, c));

            var playerChanges = new List<bool>();
            hand.Changed += present => playerChanges.Add(present);

            var receivedEvents = new List<(string Tag, ulong Tick)>();
            pings.Received += (tag, tick) => receivedEvents.Add((tag, tick));

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));
            tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(
                tick: 10,
                reset: false,
                maps: new[] { (ScoresMap.TypeId, WireFrameHelper.EncodeMapRows((10UL, 1), (20UL, 2), (30UL, 3))) },
                vars: new[] { (RoundVar.TypeId, WireFrameHelper.EncodeInt32(1)) },
                players: new[] { (HandVar.TypeId, WireFrameHelper.EncodeInt32(100)) })));
            session.Poll();
            mapChanges.Clear();
            playerChanges.Clear();

            // Send 5 commands: they should coalesce into a SINGLE CommandBatch frame!
            Task<Result> c1 = session.Send(MoveCmd, 1);
            Task<Result> c2 = session.Send(MoveCmd, 2);
            Task<Result> c3 = session.Send(MoveCmd, 3);
            Task<Result> c4 = session.Send(MoveCmd, 4);
            Task<Result> c5 = session.Send(MoveCmd, 5);
            Assert.That(session.PendingCommands, Is.EqualTo(5));

            session.FlushCommands();
            Assert.That(tr.Sent.Count, Is.EqualTo(2)); // [0] = ClientHello, [1] = single CommandBatch with 5 items!

            var batchReader = new MsgPackReader(tr.Sent[1]);
            Assert.That(batchReader.ReadArrayHeader(), Is.EqualTo(2));
            Assert.That(batchReader.ReadUInt32(), Is.EqualTo(2u)); // ClientFrameCommandBatch
            Assert.That(batchReader.ReadArrayHeader(), Is.EqualTo(5));

            // Deliver tick 12 with:
            // - map upsert: update 20 -> 22, insert 40 -> 44, unknown typeId 8888
            // - map delete: delete 10, unknown typeId 8888
            // - var update: round -> 2, unknown typeId 8887
            // - player delete: HandVar, unknown typeId 8886
            // - interleaved broadcast (order 0, 2) + toEvents (order 1, 3) + unknown event (order 4)
            // - replies for all 5 ReplyCodes (0..4)
            byte[] shared = WireFrameHelper.SharedBlock(
                mapUpserts: new[]
                {
                    (8888u, WireFrameHelper.EncodeMapRows((1UL, 1))),
                    (ScoresMap.TypeId, WireFrameHelper.EncodeMapRows((20UL, 22), (40UL, 44))),
                },
                mapDeletes: new[]
                {
                    (8888u, WireFrameHelper.EncodeDeleteKeys(1UL)),
                    (ScoresMap.TypeId, WireFrameHelper.EncodeDeleteKeys(10UL)),
                },
                vars: new[]
                {
                    (8887u, WireFrameHelper.EncodeInt32(0)),
                    (RoundVar.TypeId, WireFrameHelper.EncodeInt32(2)),
                },
                bcastEvents: new[]
                {
                    (0u, PingEvent.TypeId, WireFrameHelper.EncodeString("bcast-0")),
                    (2u, PingEvent.TypeId, WireFrameHelper.EncodeString("bcast-2")),
                    (4u, 7777u, WireFrameHelper.EncodeString("unknown-event")),
                });

            byte[] own = WireFrameHelper.OwnBlock(
                playerDeletes: new[] { 8886u, HandVar.TypeId },
                toEvents: new[]
                {
                    (1u, PingEvent.TypeId, WireFrameHelper.EncodeString("to-1")),
                    (3u, PingEvent.TypeId, WireFrameHelper.EncodeString("to-3")),
                },
                replies: new[]
                {
                    (1UL, ReplyCode.Ok, ""),
                    (2UL, ReplyCode.Rejected, "blocked"),
                    (3UL, ReplyCode.BadRequest, "bad"),
                    (4UL, ReplyCode.Unhandled, "nope"),
                    (5UL, ReplyCode.Internal, "oops"),
                });

            FrameInfo? lastFrame = null;
            session.FrameApplied += fi => lastFrame = fi;

            tr.Deliver(WireFrameHelper.TickFrame(12, reset: false, shared, own));
            session.Poll();

            Assert.That(lastFrame.HasValue, Is.True);
            Assert.That(lastFrame!.Value.Tick, Is.EqualTo(12UL));
            Assert.That(lastFrame.Value.PreviousTick, Is.EqualTo(10UL));
            Assert.That(lastFrame.Value.TicksSkipped, Is.EqualTo(1UL));
            Assert.That(lastFrame.Value.Reset, Is.False);

            // Insertion order preserved: 10 deleted, 20 updated in place, 30 unchanged, 40 appended!
            var keys = new List<ulong>();
            foreach (ulong k in scores.Keys) keys.Add(k);
            Assert.That(keys, Is.EqualTo(new[] { 20UL, 30UL, 40UL }));
            Assert.That(scores[20UL], Is.EqualTo(22));
            Assert.That(scores[30UL], Is.EqualTo(3));
            Assert.That(scores[40UL], Is.EqualTo(44));
            Assert.That(mapChanges, Is.EqualTo(new[]
            {
                (20UL, RowChange.Update),
                (40UL, RowChange.Insert),
                (10UL, RowChange.Delete),
            }));

            Assert.That(round.Value, Is.EqualTo(2u));
            Assert.That(hand.HasValue, Is.False);
            Assert.That(playerChanges, Is.EqualTo(new[] { false }));

            Assert.That(receivedEvents, Is.EqualTo(new[]
            {
                ("bcast-0", 12UL),
                ("to-1", 12UL),
                ("bcast-2", 12UL),
                ("to-3", 12UL),
            }));

            Assert.That(c1.Result.Ok, Is.True);
            Assert.That(c1.Result.Code, Is.EqualTo(ReplyCode.Ok));
            Assert.That(c2.Result.Code, Is.EqualTo(ReplyCode.Rejected));
            Assert.That(c2.Result.Message, Is.EqualTo("blocked"));
            Assert.That(c3.Result.Code, Is.EqualTo(ReplyCode.BadRequest));
            Assert.That(c4.Result.Code, Is.EqualTo(ReplyCode.Unhandled));
            Assert.That(c5.Result.Code, Is.EqualTo(ReplyCode.Internal));
            Assert.That(session.PendingCommands, Is.Zero);
        }

        [Test]
        public async Task RunResetClearsStateAndFiresRunResetEvent()
        {
            var tr = new FakeTransport();
            using var session = new ShardSession(TestSchema);
            bool resetFired = false;
            session.RunReset += () => resetFired = true;

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));
            tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(
                tick: 5, reset: false,
                maps: new[] { (ScoresMap.TypeId, WireFrameHelper.EncodeMapRows((1UL, 10))) })));
            session.Poll();

            Assert.That(session.Map(ScoresMap).Count, Is.EqualTo(1));

            tr.Deliver(WireFrameHelper.TickFrame(1, reset: true, WireFrameHelper.SharedBlock(
                mapUpserts: new[] { (ScoresMap.TypeId, WireFrameHelper.EncodeMapRows((2UL, 20))) })));
            session.Poll();

            Assert.That(resetFired, Is.True);
            Assert.That(session.Map(ScoresMap).ContainsKey(1UL), Is.False);
            Assert.That(session.Map(ScoresMap)[2UL], Is.EqualTo(20));
        }

        [Test]
        public async Task CloseCodes4001Through4008AndGoodbyeMapOneToOneAndFailPendingCommands()
        {
            var codeCases = new[]
            {
                (WebSocketCloseCodes.Replaced, StreamEndKind.Superseded, true, false),
                (WebSocketCloseCodes.Flooded, StreamEndKind.Failed, true, false),
                (WebSocketCloseCodes.Unauthorized, StreamEndKind.Unauthorized, false, false),
                (WebSocketCloseCodes.UpdateRequired, StreamEndKind.UpdateRequired, true, false),
                (WebSocketCloseCodes.Lagged, StreamEndKind.Unavailable, false, true),
                (WebSocketCloseCodes.Stopping, StreamEndKind.Unavailable, false, true),
                (WebSocketCloseCodes.GoingAway, StreamEndKind.Unavailable, false, true),
                (WebSocketCloseCodes.ServerOlder, StreamEndKind.Unavailable, false, true),
                (WebSocketCloseCodes.Rejected, StreamEndKind.Failed, true, false),
                (WebSocketCloseCodes.Abnormal, StreamEndKind.Closed, false, true),
            };

            foreach (var (code, kind, terminal, mayReconnect) in codeCases)
            {
                StreamEnd end = StreamEnd.FromClose(code, "msg");
                Assert.That(end.Kind, Is.EqualTo(kind), "close code " + code);
                Assert.That(end.CloseCode, Is.EqualTo(code));
                Assert.That(end.IsTerminal, Is.EqualTo(terminal));
                Assert.That(end.MayReconnect, Is.EqualTo(mayReconnect));

                var tr = new FakeTransport();
                using var session = new ShardSession(TestSchema);
                StreamEnd? seen = null;
                session.Ended += e => seen = e;

                await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
                tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));
                tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(1, false)));
                session.Poll();

                Task<Result> pending = session.Send(MoveCmd, 99);
                tr.SimulateClose(code, "closed-" + code);
                session.Poll();

                Assert.That(seen.HasValue, Is.True);
                Assert.That(seen!.Value.Kind, Is.EqualTo(kind));
                Assert.That(pending.IsCompleted, Is.True);
                Assert.That(pending.Result.Code, Is.EqualTo(ReplyCode.Disconnected));
            }

            // Goodbye frame delivers its exact reason and suppresses duplicate End from subsequent close.
            {
                var tr = new FakeTransport();
                using var session = new ShardSession(TestSchema);
                int endCount = 0;
                StreamEnd? seen = null;
                session.Ended += e => { endCount++; seen = e; };

                await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
                tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));
                tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(1, false)));
                session.Poll();

                tr.Deliver(WireFrameHelper.GoodbyeFrame(GoodbyeReason.Replaced, "other device"));
                tr.SimulateClose(WebSocketCloseCodes.Replaced, "other device");
                session.Poll();

                Assert.That(endCount, Is.EqualTo(1));
                Assert.That(seen!.Value.Kind, Is.EqualTo(StreamEndKind.Superseded));
                Assert.That(seen.Value.CloseCode, Is.EqualTo(4001));
                Assert.That(seen.Value.IsTerminal, Is.True);
            }
        }

        [Test]
        public async Task MalformedFrameAndInboundOverflowEndSessionCleanly()
        {
            // Malformed CompressedBaseline -> StreamEndKind.Failed (terminal)
            {
                var tr = new FakeTransport();
                using var session = new ShardSession(TestSchema);
                StreamEnd? ended = null;
                session.Ended += e => ended = e;

                await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
                tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));

                var badComp = new MsgPackWriter();
                badComp.WriteArrayHeader(2);
                badComp.WriteUInt64(5);
                badComp.WriteArrayHeader(1);
                badComp.WriteBytes(new byte[] { 0xff, 0xff, 0xff, 0xff }); // invalid raw deflate
                tr.Deliver(badComp.ToArray());
                session.Poll();

                Assert.That(ended.HasValue, Is.True);
                Assert.That(ended!.Value.Kind, Is.EqualTo(StreamEndKind.Failed));
                Assert.That(ended.Value.IsTerminal, Is.True);
                Assert.That(session.Status, Is.EqualTo(SessionStatus.Failed));
            }

            // Inbound queue overflow -> StreamEndKind.Unavailable (recoverable via reconnect)
            {
                var tr = new FakeTransport();
                using var session = new ShardSession(TestSchema);
                StreamEnd? ended = null;
                session.Ended += e => ended = e;

                await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions
                {
                    Transport = tr,
                    MaxInboundMessages = 2,
                });
                tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));
                tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(1, false)));
                tr.Deliver(WireFrameHelper.TickFrame(2, false, null)); // exceeds MaxInboundMessages=2
                session.Poll();

                Assert.That(ended.HasValue, Is.True);
                Assert.That(ended!.Value.Kind, Is.EqualTo(StreamEndKind.Unavailable));
                Assert.That(ended.Value.CloseCode, Is.EqualTo(WebSocketCloseCodes.Lagged));
                Assert.That(session.MayReconnect, Is.True);
            }
        }

        [Test]
        public async Task WebSocketTransportRoundTripsBinaryFramesAndCustomCloseCode4004OverLoopback()
        {
            var listener = new TcpListener(IPAddress.Loopback, 0);
            listener.Start();
            int port = ((IPEndPoint)listener.LocalEndpoint).Port;

            try
            {
                Task serverTask = Task.Run(async () =>
                {
                    using TcpClient client = await listener.AcceptTcpClientAsync();
                    using NetworkStream stream = client.GetStream();

                    // Read HTTP upgrade request and respond with RFC 6455 101 Switching Protocols.
                    string req = await ReadHttpHeadersAsync(stream);
                    string key = ExtractWebSocketKey(req);
                    string accept = Convert.ToBase64String(SHA1.HashData(Encoding.ASCII.GetBytes(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")));
                    byte[] resp = Encoding.ASCII.GetBytes(
                        "HTTP/1.1 101 Switching Protocols\r\n" +
                        "Upgrade: websocket\r\n" +
                        "Connection: Upgrade\r\n" +
                        "Sec-WebSocket-Accept: " + accept + "\r\n\r\n");
                    await stream.WriteAsync(resp);

                    // Read ClientHello masked frame.
                    byte[] clientHello = await ReadWsFrameAsync(stream);
                    Assert.That(clientHello.Length, Is.GreaterThan(0));

                    // Send ServerHello(OK), then CompressedBaseline split into 2 fragments, then Close(4004).
                    await WriteWsBinaryFrameAsync(stream, WireFrameHelper.ServerHello(HelloStatus.Ok, tickRate: 25, sessionId: "ws-loop"));

                    byte[] baseBody = WireFrameHelper.BaselineBody(
                        tick: 9, reset: false,
                        maps: new[] { (ScoresMap.TypeId, WireFrameHelper.EncodeMapRows((7UL, 777))) });
                    byte[] compFrame = WireFrameHelper.CompressedBaselineFrame(baseBody);
                    int split = compFrame.Length / 2;
                    await WriteWsRawFrameAsync(stream, opcode: 0x02, fin: false, compFrame.AsSpan(0, split).ToArray());
                    await WriteWsRawFrameAsync(stream, opcode: 0x00, fin: true, compFrame.AsSpan(split).ToArray());

                    await WriteWsCloseFrameAsync(stream, WebSocketCloseCodes.UpdateRequired, "upgrade client");
                });

                using var session = new ShardSession(TestSchema);
                StreamEnd? ended = null;
                session.Ended += e => ended = e;

                await session.ConnectAsync($"ws://127.0.0.1:{port}/ws");

                var deadline = DateTime.UtcNow.AddSeconds(5);
                while (!ended.HasValue && DateTime.UtcNow < deadline)
                {
                    session.Poll();
                    await Task.Delay(5);
                }

                await serverTask;

                Assert.That(session.SessionId, Is.EqualTo("ws-loop"));
                Assert.That(session.TickRate, Is.EqualTo(25u));
                Assert.That(session.Map(ScoresMap)[7UL], Is.EqualTo(777));
                Assert.That(ended.HasValue, Is.True);
                Assert.That(ended!.Value.Kind, Is.EqualTo(StreamEndKind.UpdateRequired));
                Assert.That(ended.Value.CloseCode, Is.EqualTo(4004));
                Assert.That(ended.Value.IsTerminal, Is.True);
            }
            finally
            {
                listener.Stop();
            }
        }

        [Test]
        public async Task CancelingAnInProgressWebSocketFlushEndsSessionOnPoll()
        {
            var listener = new TcpListener(IPAddress.Loopback, 0);
            listener.Start();
            int port = ((IPEndPoint)listener.LocalEndpoint).Port;
            var sending = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            var stop = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            using var deadline = new CancellationTokenSource(TimeSpan.FromSeconds(10));
            Task server = Task.Run(async () =>
            {
                using TcpClient client = await listener.AcceptTcpClientAsync(deadline.Token);
                client.ReceiveBufferSize = 1024;
                using NetworkStream stream = client.GetStream();
                string request = await ReadHttpHeadersAsync(stream);
                string key = ExtractWebSocketKey(request);
                string accept = Convert.ToBase64String(SHA1.HashData(Encoding.ASCII.GetBytes(
                    key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")));
                await stream.WriteAsync(Encoding.ASCII.GetBytes(
                    "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
                    "Sec-WebSocket-Accept: " + accept + "\r\n\r\n"), deadline.Token);
                await ReadWsFrameAsync(stream); // ClientHello
                await WriteWsBinaryFrameAsync(stream, WireFrameHelper.ServerHello(HelloStatus.Ok));
                await WriteWsBinaryFrameAsync(stream, WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(0, false)));
                // Observe the start of the command frame, then stop reading to force backpressure.
                Assert.That(await stream.ReadAsync(new byte[1], deadline.Token), Is.EqualTo(1));
                sending.SetResult(true);
                await stop.Task.WaitAsync(deadline.Token);
            });
            try
            {
                var command = new CommandType<byte[]>(301u, "test.Large",
                    (ref MsgPackReader r) => r.ReadBytesSpan().ToArray(),
                    (MsgPackWriter w, in byte[] value) => w.WriteBytes(value));
                var schema = new WorldSchema(4u, "hash-v1", 1UL, Array.Empty<string>(), new ITypeDescriptor[] { command });
                using var session = new ShardSession(schema);
                await session.ConnectAsync($"ws://127.0.0.1:{port}/ws", ct: deadline.Token);
                while (session.Status != SessionStatus.Live)
                {
                    deadline.Token.ThrowIfCancellationRequested();
                    session.Poll();
                    await Task.Delay(1, deadline.Token);
                }
                Task<Result> pending = session.Send(command, new byte[32 * 1024 * 1024]);
                using var cancel = new CancellationTokenSource();
                Task flush = session.FlushCommandsAsync(cancel.Token);
                await sending.Task.WaitAsync(deadline.Token);
                Assert.That(flush.IsCompleted, Is.False);
                cancel.Cancel();
                var error = Assert.CatchAsync<OperationCanceledException>(async () => await flush.WaitAsync(deadline.Token));
                Assert.That(error!.CancellationToken, Is.EqualTo(cancel.Token));
                Assert.That(deadline.IsCancellationRequested, Is.False);
                while (!pending.IsCompleted)
                {
                    deadline.Token.ThrowIfCancellationRequested();
                    session.Poll();
                    await Task.Delay(1, deadline.Token);
                }
                Assert.That((await pending).Ok, Is.False);
                Assert.That(session.PendingCommands, Is.Zero);
                Assert.That(session.Status, Is.EqualTo(SessionStatus.Disconnected));
                Assert.That(session.CommandBytes, Is.Zero);
                Assert.That(deadline.IsCancellationRequested, Is.False);
            }
            finally
            {
                stop.TrySetResult(true);
                listener.Stop();
                using var shutdown = new CancellationTokenSource(TimeSpan.FromSeconds(5));
                await server.WaitAsync(shutdown.Token);
            }
        }

        private static async Task<string> ReadHttpHeadersAsync(NetworkStream stream)
        {
            var sb = new StringBuilder();
            var buf = new byte[1];
            while (!sb.ToString().EndsWith("\r\n\r\n", StringComparison.Ordinal))
            {
                int n = await stream.ReadAsync(buf);
                if (n == 0) throw new EndOfStreamException();
                sb.Append((char)buf[0]);
            }

            return sb.ToString();
        }

        private static string ExtractWebSocketKey(string headers)
        {
            foreach (string line in headers.Split("\r\n"))
            {
                if (line.StartsWith("Sec-WebSocket-Key:", StringComparison.OrdinalIgnoreCase))
                {
                    return line.Substring("Sec-WebSocket-Key:".Length).Trim();
                }
            }

            throw new InvalidDataException("Missing Sec-WebSocket-Key");
        }

        private static async Task<byte[]> ReadWsFrameAsync(NetworkStream stream)
        {
            var header = new byte[2];
            await ReadExactAsync(stream, header);
            bool masked = (header[1] & 0x80) != 0;
            long len = header[1] & 0x7f;
            if (len == 126)
            {
                var ext = new byte[2];
                await ReadExactAsync(stream, ext);
                len = (ext[0] << 8) | ext[1];
            }
            else if (len == 127)
            {
                var ext = new byte[8];
                await ReadExactAsync(stream, ext);
                len = 0;
                for (int i = 0; i < 8; i++) len = (len << 8) | ext[i];
            }

            byte[] mask = new byte[4];
            if (masked) await ReadExactAsync(stream, mask);

            byte[] payload = new byte[len];
            await ReadExactAsync(stream, payload);
            if (masked)
            {
                for (int i = 0; i < payload.Length; i++) payload[i] ^= mask[i & 3];
            }

            return payload;
        }

        private static Task WriteWsBinaryFrameAsync(NetworkStream stream, byte[] payload)
            => WriteWsRawFrameAsync(stream, opcode: 0x02, fin: true, payload);

        private static async Task WriteWsRawFrameAsync(NetworkStream stream, byte opcode, bool fin, byte[] payload)
        {
            using var ms = new MemoryStream();
            ms.WriteByte((byte)((fin ? 0x80 : 0x00) | opcode));
            if (payload.Length < 126)
            {
                ms.WriteByte((byte)payload.Length);
            }
            else if (payload.Length <= ushort.MaxValue)
            {
                ms.WriteByte(126);
                ms.WriteByte((byte)(payload.Length >> 8));
                ms.WriteByte((byte)(payload.Length & 0xff));
            }
            else
            {
                ms.WriteByte(127);
                for (int i = 7; i >= 0; i--) ms.WriteByte((byte)((ulong)payload.Length >> (i * 8)));
            }

            ms.Write(payload, 0, payload.Length);
            byte[] frame = ms.ToArray();
            await stream.WriteAsync(frame);
        }

        private static Task WriteWsCloseFrameAsync(NetworkStream stream, int code, string reason)
        {
            byte[] reasonBytes = Encoding.UTF8.GetBytes(reason);
            byte[] payload = new byte[2 + reasonBytes.Length];
            payload[0] = (byte)(code >> 8);
            payload[1] = (byte)(code & 0xff);
            Buffer.BlockCopy(reasonBytes, 0, payload, 2, reasonBytes.Length);
            return WriteWsRawFrameAsync(stream, opcode: 0x08, fin: true, payload);
        }

        private static async Task ReadExactAsync(NetworkStream stream, byte[] buffer)
        {
            int offset = 0;
            while (offset < buffer.Length)
            {
                int n = await stream.ReadAsync(buffer.AsMemory(offset, buffer.Length - offset));
                if (n == 0) throw new EndOfStreamException();
                offset += n;
            }
        }
    }
}
