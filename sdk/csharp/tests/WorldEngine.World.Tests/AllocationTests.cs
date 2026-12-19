using System;
using System.Runtime.CompilerServices;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    public sealed class AllocationTests
    {
        private readonly struct PosRow
        {
            public PosRow(float x, float y) { X = x; Y = y; }
            public float X { get; }
            public float Y { get; }
        }

        private readonly struct HitEvent
        {
            public HitEvent(ulong victim, int damage) { Victim = victim; Damage = damage; }
            public ulong Victim { get; }
            public int Damage { get; }
        }

        private static PosRow ReadPos(ref MsgPackReader r)
        {
            int len = r.ReadArrayHeader();
            float x = len > 0 ? r.ReadSingle() : 0;
            float y = len > 1 ? r.ReadSingle() : 0;
            for (int i = 2; i < len; i++) r.Skip();
            return new PosRow(x, y);
        }

        private static HitEvent ReadHit(ref MsgPackReader r)
        {
            int len = r.ReadArrayHeader();
            ulong victim = len > 0 ? r.ReadUInt64() : 0;
            int damage = len > 1 ? r.ReadInt32() : 0;
            for (int i = 2; i < len; i++) r.Skip();
            return new HitEvent(victim, damage);
        }

        private static readonly SyncMapType<ulong, PosRow> PosMap = new SyncMapType<ulong, PosRow>(
            201u, "game.Pos", (ref MsgPackReader r) => r.ReadUInt64(), ReadPos);

        private static readonly EventType<HitEvent> HitStream = new EventType<HitEvent>(
            202u, "game.Hit", ReadHit);

        private static readonly WorldSchema BenchSchema = new WorldSchema(
            4u, "alloc-hash", 1UL, Array.Empty<string>(), new ITypeDescriptor[] { PosMap, HitStream });

        [MethodImpl(MethodImplOptions.NoInlining)]
        private static void PumpTicks(FakeTransport tr, ShardSession session, byte[] tickFrame, int count)
        {
            for (int i = 0; i < count; i++)
            {
                tr.Deliver(tickFrame);
                session.Poll();
            }
        }

        [Test]
        public async Task SteadyStateTickWithUpdatesAndMergedBroadcastPlusToEventsAllocatesZeroBytes()
        {
            var tr = new FakeTransport();
            using var session = new ShardSession(BenchSchema);

            long totalDamage = 0;
            int eventCount = 0;
            session.Events(HitStream).Received += (ev, tick) =>
            {
                totalDamage += ev.Damage;
                eventCount++;
            };

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));

            // Baseline with 20 entities.
            var w = new MsgPackWriter();
            w.WriteArrayHeader(20);
            for (ulong i = 1; i <= 20; i++)
            {
                w.WriteArrayHeader(2);
                w.WriteUInt64(i);
                w.WriteArrayHeader(2);
                w.WriteSingle(i);
                w.WriteSingle(-(float)i);
            }

            tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(
                tick: 1, reset: false, maps: new[] { (PosMap.TypeId, w.ToArray()) })));
            session.Poll();

            // Pre-build a steady-state tick frame with 20 map updates + 4 broadcast events + 4 to events.
            var hitW = new MsgPackWriter();
            hitW.WriteArrayHeader(2);
            hitW.WriteUInt64(7UL);
            hitW.WriteInt64(15);
            byte[] hitPayload = hitW.ToArray();

            byte[] tickFrame = WireFrameHelper.TickFrame(
                tick: 2,
                reset: false,
                sharedBlock: WireFrameHelper.SharedBlock(
                    mapUpserts: new[] { (PosMap.TypeId, w.ToArray()) },
                    bcastEvents: new[]
                    {
                        (0u, HitStream.TypeId, hitPayload),
                        (2u, HitStream.TypeId, hitPayload),
                        (4u, HitStream.TypeId, hitPayload),
                        (6u, HitStream.TypeId, hitPayload),
                    }),
                ownBlock: WireFrameHelper.OwnBlock(
                    toEvents: new[]
                    {
                        (1u, HitStream.TypeId, hitPayload),
                        (3u, HitStream.TypeId, hitPayload),
                        (5u, HitStream.TypeId, hitPayload),
                        (7u, HitStream.TypeId, hitPayload),
                    }));

            // Warm up queues, Tier-1 JIT, and thread allocation counter.
            PumpTicks(tr, session, tickFrame, 50);
            PumpTicks(tr, session, tickFrame, 200);

            eventCount = 0;
            totalDamage = 0;

            long b0 = GC.GetAllocatedBytesForCurrentThread();
            long b1 = GC.GetAllocatedBytesForCurrentThread();
            PumpTicks(tr, session, tickFrame, 1);
            long b2 = GC.GetAllocatedBytesForCurrentThread();
            PumpTicks(tr, session, tickFrame, 1);
            long b3 = GC.GetAllocatedBytesForCurrentThread();
            PumpTicks(tr, session, tickFrame, 200);
            long b4 = GC.GetAllocatedBytesForCurrentThread();

            Assert.That(eventCount, Is.EqualTo(202 * 8));
            Assert.That(totalDamage, Is.EqualTo(202 * 8 * 15));
            Assert.That(b4 - b3, Is.Zero, $"noop={b1 - b0} one1={b2 - b1} one2={b3 - b2} run200={b4 - b3}");
        }
    }
}
