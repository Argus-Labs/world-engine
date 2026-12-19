// Exercises verbatim C# binding output matching world/gen/csharp.go (GenerateCSharp).

#nullable enable

using System;
using System.Collections.Generic;
using System.Threading.Tasks;
using NUnit.Framework;
using WorldEngine.World;

namespace WorldGameDemo
{
    public readonly struct Vec2
    {
        public Vec2(float x, float y)
        {
            X = x;
            Y = y;
        }

        public float X { get; }
        public float Y { get; }
    }

    public readonly struct GamePlayer
    {
        public GamePlayer(string name, Vec2 pos, long score, WorldList<byte> flags, WorldList<string> tags, WorldMap<string, int> bag, byte[] raw, bool active)
        {
            Name = name;
            Pos = pos;
            Score = score;
            Flags = flags;
            Tags = tags;
            Bag = bag;
            Raw = raw;
            Active = active;
        }

        public string Name { get; }
        public Vec2 Pos { get; }
        public long Score { get; }
        public WorldList<byte> Flags { get; }
        public WorldList<string> Tags { get; }
        public WorldMap<string, int> Bag { get; }
        public byte[] Raw { get; }
        public bool Active { get; }
    }

    public readonly struct SessionInputCursor
    {
        public SessionInputCursor(uint processed)
        {
            Processed = processed;
        }

        public uint Processed { get; }
    }

    public readonly struct GameMove
    {
        public GameMove(ulong target, Vec2 dir)
        {
            Target = target;
            Dir = dir;
        }

        public ulong Target { get; }
        public Vec2 Dir { get; }
    }

    public readonly struct GameHit
    {
        public GameHit(ulong victim, int damage)
        {
            Victim = victim;
            Damage = damage;
        }

        public ulong Victim { get; }
        public int Damage { get; }
    }

    public static class DemoWire
    {
        public static Vec2 ReadVec2(ref MsgPackReader r)
        {
            int _len = r.ReadArrayHeader();
            float _f0 = default;
            if (_len > 0)
            {
                _f0 = r.ReadSingle();
            }
            float _f1 = default;
            if (_len > 1)
            {
                _f1 = r.ReadSingle();
            }
            for (int _i = 2; _i < _len; _i++) r.Skip();
            return new Vec2(_f0, _f1);
        }

        public static void WriteVec2(MsgPackWriter w, in Vec2 v)
        {
            w.WriteArrayHeader(2);
            w.WriteSingle(v.X);
            w.WriteSingle(v.Y);
        }

        public static GamePlayer ReadGamePlayer(ref MsgPackReader r)
        {
            int _len = r.ReadArrayHeader();
            string _f0 = string.Empty;
            if (_len > 0)
            {
                _f0 = r.ReadString();
            }
            Vec2 _f1 = default;
            if (_len > 1)
            {
                _f1 = ReadVec2(ref r);
            }
            long _f2 = default;
            if (_len > 2)
            {
                _f2 = r.ReadInt64();
            }
            WorldList<byte> _f3 = WorldList.Repeat<byte>(default, 2);
            if (_len > 3)
            {
                int _n0 = r.ReadArrayHeader();
                byte[] _a0 = new byte[2];
                for (int _i0 = 0; _i0 < 2; _i0++)
                {
                    if (_i0 < _n0)
                    {
                        _a0[_i0] = r.ReadByte();
                    }
                    else { _a0[_i0] = default; }
                }
                for (int _i0 = 2; _i0 < _n0; _i0++) r.Skip();
                _f3 = new WorldList<byte>(_a0);
            }
            WorldList<string> _f4 = WorldList<string>.Empty;
            if (_len > 4)
            {
                int _n0 = r.ReadArrayHeader();
                string[] _a0 = _n0 == 0 ? Array.Empty<string>() : new string[_n0];
                for (int _i0 = 0; _i0 < _n0; _i0++)
                {
                    _a0[_i0] = r.ReadString();
                }
                _f4 = new WorldList<string>(_a0);
            }
            WorldMap<string, int> _f5 = WorldMap<string, int>.Empty;
            if (_len > 5)
            {
                int _n0 = r.ReadMapHeader();
                string[] _ks0 = _n0 == 0 ? Array.Empty<string>() : new string[_n0];
                int[] _vs0 = _n0 == 0 ? Array.Empty<int>() : new int[_n0];
                for (int _i0 = 0; _i0 < _n0; _i0++)
                {
                    _ks0[_i0] = r.ReadString();
                    _vs0[_i0] = r.ReadInt32();
                }
                _f5 = WorldMap<string, int>.FromWire(_ks0, _vs0);
            }
            byte[] _f6 = Array.Empty<byte>();
            if (_len > 6)
            {
                _f6 = r.ReadBytes();
            }
            bool _f7 = default;
            if (_len > 7)
            {
                _f7 = r.ReadBool();
            }
            for (int _i = 8; _i < _len; _i++) r.Skip();
            return new GamePlayer(_f0, _f1, _f2, _f3, _f4, _f5, _f6, _f7);
        }

        public static void WriteGamePlayer(MsgPackWriter w, in GamePlayer v)
        {
            w.WriteArrayHeader(8);
            w.WriteString(v.Name ?? string.Empty);
            WriteVec2(w, v.Pos);
            w.WriteInt64(v.Score);
            w.WriteArrayHeader(2);
            for (int _i0 = 0; _i0 < 2; _i0++)
            {
                var _e0 = _i0 < v.Flags.Count ? v.Flags[_i0] : default;
                w.WriteUInt64(_e0);
            }
            w.WriteArrayHeader(v.Tags.Count);
            for (int _i0 = 0; _i0 < v.Tags.Count; _i0++)
            {
                var _e0 = v.Tags[_i0];
                w.WriteString(_e0 ?? string.Empty);
            }
            w.WriteMapHeader(v.Bag.Count);
            foreach (var _kv0 in v.Bag)
            {
                w.WriteString(_kv0.Key ?? string.Empty);
                w.WriteInt64(_kv0.Value);
            }
            w.WriteBytes(v.Raw);
            w.WriteBool(v.Active);
        }

        public static SessionInputCursor ReadSessionInputCursor(ref MsgPackReader r)
        {
            int _len = r.ReadArrayHeader();
            uint _f0 = default;
            if (_len > 0)
            {
                _f0 = r.ReadUInt32();
            }
            for (int _i = 1; _i < _len; _i++) r.Skip();
            return new SessionInputCursor(_f0);
        }

        public static void WriteSessionInputCursor(MsgPackWriter w, in SessionInputCursor v)
        {
            w.WriteArrayHeader(1);
            w.WriteUInt64(v.Processed);
        }

        public static GameMove ReadGameMove(ref MsgPackReader r)
        {
            int _len = r.ReadArrayHeader();
            ulong _f0 = default;
            if (_len > 0)
            {
                _f0 = r.ReadUInt64();
            }
            Vec2 _f1 = default;
            if (_len > 1)
            {
                _f1 = ReadVec2(ref r);
            }
            for (int _i = 2; _i < _len; _i++) r.Skip();
            return new GameMove(_f0, _f1);
        }

        public static void WriteGameMove(MsgPackWriter w, in GameMove v)
        {
            w.WriteArrayHeader(2);
            w.WriteUInt64(v.Target);
            WriteVec2(w, v.Dir);
        }

        public static GameHit ReadGameHit(ref MsgPackReader r)
        {
            int _len = r.ReadArrayHeader();
            ulong _f0 = default;
            if (_len > 0)
            {
                _f0 = r.ReadUInt64();
            }
            int _f1 = default;
            if (_len > 1)
            {
                _f1 = r.ReadInt32();
            }
            for (int _i = 2; _i < _len; _i++) r.Skip();
            return new GameHit(_f0, _f1);
        }

        public static void WriteGameHit(MsgPackWriter w, in GameHit v)
        {
            w.WriteArrayHeader(2);
            w.WriteUInt64(v.Victim);
            w.WriteInt64(v.Damage);
        }

        public static ulong ReadKey_GamePlayer(ref MsgPackReader r)
        {
            ulong _v;
            _v = r.ReadUInt64();
            return _v;
        }

        public static void WriteKey_GamePlayer(MsgPackWriter w, in ulong v)
        {
            w.WriteUInt64(v);
        }

        public static uint ReadVal_GameRound(ref MsgPackReader r)
        {
            uint _v;
            _v = r.ReadUInt32();
            return _v;
        }

        public static void WriteVal_GameRound(MsgPackWriter w, in uint v)
        {
            w.WriteUInt64(v);
        }
    }

    public static class DemoSchema
    {
        public const uint ProtocolVersion = 4u;
        public const string SchemaHash = "demo-schema-hash";
        public const ulong SchemaRevision = 1UL;
        public static readonly string[] AcceptedHashes = new string[] { };

        public static readonly SyncMapType<ulong, GamePlayer> GamePlayer =
            new SyncMapType<ulong, GamePlayer>(1001u, "game.Player", DemoWire.ReadKey_GamePlayer, DemoWire.ReadGamePlayer);
        public static readonly SyncVarType<uint> GameRound =
            new SyncVarType<uint>(1002u, "game.Round", DemoWire.ReadVal_GameRound);
        public static readonly SyncPlayerType<SessionInputCursor> SessionInputCursor =
            new SyncPlayerType<SessionInputCursor>(1003u, "session.InputCursor", DemoWire.ReadSessionInputCursor);
        public static readonly CommandType<GameMove> GameMove =
            new CommandType<GameMove>(1004u, "game.Move", DemoWire.ReadGameMove, DemoWire.WriteGameMove);
        public static readonly EventType<GameHit> GameHit =
            new EventType<GameHit>(1005u, "game.Hit", DemoWire.ReadGameHit);

        public static readonly WorldSchema Schema = new WorldSchema(
            ProtocolVersion,
            SchemaHash,
            SchemaRevision,
            AcceptedHashes,
            new ITypeDescriptor[]
            {
                GamePlayer,
                GameRound,
                SessionInputCursor,
                GameMove,
                GameHit,
            });
    }

    public sealed class DemoClient : IDisposable
    {
        public DemoClient() : this(new ShardSession(DemoSchema.Schema)) { }

        public DemoClient(ShardSession session)
        {
            Session = session ?? throw new ArgumentNullException(nameof(session));
            Maps = new MapsApi(session);
            Vars = new VarsApi(session);
            PlayerVars = new PlayerVarsApi(session);
            Commands = new CommandsApi(session);
            Events = new EventsApi(session);
        }

        public ShardSession Session { get; }
        public MapsApi Maps { get; }
        public VarsApi Vars { get; }
        public PlayerVarsApi PlayerVars { get; }
        public CommandsApi Commands { get; }
        public EventsApi Events { get; }
        public void Dispose() => Session.Dispose();

        public sealed class MapsApi
        {
            internal MapsApi(ShardSession session)
            {
                GamePlayer = session.Map(DemoSchema.GamePlayer);
            }
            public SyncMap<ulong, GamePlayer> GamePlayer { get; }
        }

        public sealed class VarsApi
        {
            internal VarsApi(ShardSession session)
            {
                GameRound = session.Var(DemoSchema.GameRound);
            }
            public SyncVar<uint> GameRound { get; }
        }

        public sealed class PlayerVarsApi
        {
            internal PlayerVarsApi(ShardSession session)
            {
                SessionInputCursor = session.PlayerVar(DemoSchema.SessionInputCursor);
            }
            public SyncPlayer<SessionInputCursor> SessionInputCursor { get; }
        }

        public sealed class CommandsApi
        {
            private readonly ShardSession _session;
            internal CommandsApi(ShardSession session) => _session = session;
            public Task<Result> GameMove(in GameMove body) => _session.Send(DemoSchema.GameMove, in body);
        }

        public sealed class EventsApi
        {
            internal EventsApi(ShardSession session)
            {
                GameHit = session.Events(DemoSchema.GameHit);
            }
            public EventStream<GameHit> GameHit { get; }
        }
    }
}

namespace WorldEngine.World.Tests
{
    using WorldGameDemo;

    public sealed class GeneratedBindingTests
    {
        [Test]
        public async Task GeneratedClientEndToEndWithComplexStructAndTolerantSchemaEvolution()
        {
            var tr = new FakeTransport();
            using var client = new DemoClient();

            var hits = new List<(GameHit Hit, ulong Tick)>();
            client.Events.GameHit.Received += (hit, tick) => hits.Add((hit, tick));

            await client.Session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok, DemoSchema.SchemaHash, DemoSchema.SchemaRevision, 20, "gen-1"));

            // Encode two players:
            // - Entity 1: full struct with 2 extra future fields appended (tolerant decode must skip!)
            // - Entity 2: older 2-field struct missing trailing fields (must default to non-null WorldList/WorldMap/empty!)
            var rowsW = new MsgPackWriter();
            rowsW.WriteArrayHeader(2);

            // Row 1: full + extra trailing fields
            rowsW.WriteArrayHeader(2);
            rowsW.WriteUInt64(1UL);
            rowsW.WriteArrayHeader(10); // 8 known + 2 unknown trailing fields
            rowsW.WriteString("Alice");
            DemoWire.WriteVec2(rowsW, new Vec2(1.5f, -2.5f));
            rowsW.WriteInt64(9007199254740993L);
            rowsW.WriteArrayHeader(2);
            rowsW.WriteUInt64(7);
            rowsW.WriteUInt64(9);
            rowsW.WriteArrayHeader(2);
            rowsW.WriteString("vip");
            rowsW.WriteString("mage");
            rowsW.WriteMapHeader(2);
            rowsW.WriteString("gold");
            rowsW.WriteInt64(500);
            rowsW.WriteString("gems");
            rowsW.WriteInt64(12);
            rowsW.WriteBytes(new byte[] { 0xde, 0xad });
            rowsW.WriteBool(true);
            rowsW.WriteString("future-field-8");
            rowsW.WriteMapHeader(1);
            rowsW.WriteString("nested");
            rowsW.WriteInt64(99);

            // Row 2: truncated to 1 field (older sender)
            rowsW.WriteArrayHeader(2);
            rowsW.WriteUInt64(2UL);
            rowsW.WriteArrayHeader(1);
            rowsW.WriteString("Bob");

            var roundW = new MsgPackWriter();
            DemoWire.WriteVal_GameRound(roundW, 3u);

            var cursorW = new MsgPackWriter();
            DemoWire.WriteSessionInputCursor(cursorW, new SessionInputCursor(42u));

            tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(
                tick: 100,
                reset: false,
                maps: new[] { (DemoSchema.GamePlayer.TypeId, rowsW.ToArray()) },
                vars: new[] { (DemoSchema.GameRound.TypeId, roundW.ToArray()) },
                players: new[] { (DemoSchema.SessionInputCursor.TypeId, cursorW.ToArray()) })));
            client.Session.Poll();

            Assert.That(client.Maps.GamePlayer.Count, Is.EqualTo(2));

            GamePlayer alice = client.Maps.GamePlayer[1UL];
            Assert.That(alice.Name, Is.EqualTo("Alice"));
            Assert.That(alice.Pos.X, Is.EqualTo(1.5f));
            Assert.That(alice.Pos.Y, Is.EqualTo(-2.5f));
            Assert.That(alice.Score, Is.EqualTo(9007199254740993L));
            Assert.That(alice.Flags.ToArray(), Is.EqualTo(new byte[] { 7, 9 }));
            Assert.That(alice.Tags.ToArray(), Is.EqualTo(new[] { "vip", "mage" }));
            Assert.That(alice.Bag["gold"], Is.EqualTo(500));
            Assert.That(alice.Bag["gems"], Is.EqualTo(12));
            Assert.That(alice.Raw, Is.EqualTo(new byte[] { 0xde, 0xad }));
            Assert.That(alice.Active, Is.True);

            GamePlayer bob = client.Maps.GamePlayer[2UL];
            Assert.That(bob.Name, Is.EqualTo("Bob"));
            Assert.That(bob.Flags.Count, Is.EqualTo(2));
            Assert.That(bob.Tags.Count, Is.Zero);
            Assert.That(bob.Bag.Count, Is.Zero);
            Assert.That(bob.Raw, Is.Not.Null.And.Empty);
            Assert.That(bob.Active, Is.False);

            Assert.That(client.Vars.GameRound.Value, Is.EqualTo(3u));
            Assert.That(client.PlayerVars.SessionInputCursor.Value.Processed, Is.EqualTo(42u));

            // Round-trip command encoding & reply + event decoding.
            Task<Result> moveTask = client.Commands.GameMove(new GameMove(1UL, new Vec2(0.5f, 1.0f)));
            client.Session.FlushCommands();
            Assert.That(tr.Sent.Count, Is.EqualTo(2));

            // Decode sent command batch with DemoWire.ReadGameMove to confirm round-trip.
            var br = new MsgPackReader(tr.Sent[1]);
            Assert.That(br.ReadArrayHeader(), Is.EqualTo(2));
            Assert.That(br.ReadUInt32(), Is.EqualTo(2u));
            Assert.That(br.ReadArrayHeader(), Is.EqualTo(1));
            Assert.That(br.ReadArrayHeader(), Is.EqualTo(3));
            Assert.That(br.ReadUInt64(), Is.EqualTo(1UL));
            Assert.That(br.ReadUInt32(), Is.EqualTo(DemoSchema.GameMove.TypeId));
            var cmdSpan = br.ReadBytesSpan();
            var cr = new MsgPackReader(cmdSpan);
            GameMove decodedMove = DemoWire.ReadGameMove(ref cr);
            Assert.That(decodedMove.Target, Is.EqualTo(1UL));
            Assert.That(decodedMove.Dir.X, Is.EqualTo(0.5f));
            Assert.That(decodedMove.Dir.Y, Is.EqualTo(1.0f));

            var hitW = new MsgPackWriter();
            DemoWire.WriteGameHit(hitW, new GameHit(2UL, 25));

            tr.Deliver(WireFrameHelper.TickFrame(
                101,
                reset: false,
                sharedBlock: WireFrameHelper.SharedBlock(
                    bcastEvents: new[] { (0u, DemoSchema.GameHit.TypeId, hitW.ToArray()) }),
                ownBlock: WireFrameHelper.OwnBlock(
                    replies: new[] { (1UL, ReplyCode.Ok, "") })));
            client.Session.Poll();

            Assert.That(moveTask.Result.Ok, Is.True);
            Assert.That(hits.Count, Is.EqualTo(1));
            Assert.That(hits[0].Hit.Victim, Is.EqualTo(2UL));
            Assert.That(hits[0].Hit.Damage, Is.EqualTo(25));
            Assert.That(hits[0].Tick, Is.EqualTo(101UL));
        }
    }
}
