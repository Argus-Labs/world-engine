using System;
using System.Collections.Generic;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    public sealed class NetworkClockTests
    {
        private static readonly CommandType<int> AttackCmd = new CommandType<int>(
            301u, "game.Attack",
            (ref MsgPackReader r) => r.ReadInt32(),
            (MsgPackWriter w, in int v) => w.WriteInt64(v));

        private static readonly WorldSchema ClockSchema = new WorldSchema(
            4u, "clock-hash", 1UL, Array.Empty<string>(), new ITypeDescriptor[] { AttackCmd });

        private static List<ulong> DecodeBatchSeqs(List<byte[]> sentFrames)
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

        [Test]
        public async Task LatencyUsesQueueAgeSoLongFramesDoNotCompoundDelay()
        {
            double ms = 0;
            var tr = new FakeTransport();
            using var session = new ShardSession(ClockSchema, () => ms);

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok, tickRate: 20));
            tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(1, false)));
            session.Poll();

            session.SimulateLatency(50, 200);
            Task<Result> first = session.Send(AttackCmd, 3);
            ms = 12;
            Task<Result> second = session.Send(AttackCmd, 3);
            session.Poll();
            Assert.That(DecodeBatchSeqs(tr.Sent), Is.Empty);

            ms = 51;
            session.Poll();
            Assert.That(DecodeBatchSeqs(tr.Sent), Is.EqualTo(new[] { 1UL }));

            ms = 65;
            session.Poll();
            Assert.That(DecodeBatchSeqs(tr.Sent), Is.EqualTo(new[] { 1UL, 2UL }));

            tr.Deliver(WireFrameHelper.TickFrame(2, false, null, WireFrameHelper.OwnBlock(replies: new[] { (1UL, ReplyCode.Ok, "") })));
            ms = 90;
            tr.Deliver(WireFrameHelper.TickFrame(3, false, null, WireFrameHelper.OwnBlock(replies: new[] { (2UL, ReplyCode.Ok, "") })));

            ms = 264;
            Assert.That(session.Poll(), Is.Zero);
            Assert.That(first.IsCompleted, Is.False);

            ms = 290;
            Assert.That(session.Poll(), Is.EqualTo(2));
            Assert.That(first.IsCompleted && second.IsCompleted, Is.True);

            session.SimulateDisconnect();
            session.Poll();
            Assert.That(session.MayReconnect, Is.True);
        }

        [Test]
        public async Task ChangingLatencyProfileToZeroFlushesQueuedCommandsInOrder()
        {
            double ms = 0;
            var tr = new FakeTransport();
            using var session = new ShardSession(ClockSchema, () => ms);

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok, tickRate: 20));
            tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(1, false)));
            session.Poll();

            session.SimulateLatency(5000, 0, 3, seed: 23);
            _ = session.Send(AttackCmd, 3);
            _ = session.Send(AttackCmd, 4);
            Assert.That(DecodeBatchSeqs(tr.Sent), Is.Empty);

            session.SimulateLatency(0, 0);
            _ = session.Send(AttackCmd, 5);
            session.FlushCommands();

            Assert.That(DecodeBatchSeqs(tr.Sent), Is.EqualTo(new[] { 1UL, 2UL, 3UL }));
        }

        [Test]
        public async Task SparseTicksDoNotInflateJitterAndReconnectRestartsTheClock()
        {
            double ms = 0;
            var tr = new FakeTransport();
            using var session = new ShardSession(ClockSchema, () => ms);
            const ulong start = 1UL << 60;

            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr });
            tr.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok, tickRate: 20));
            tr.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(start, false)));
            session.Poll();

            NetworkClock clock = session.Clock;
            Assert.That(clock.EstimatedTick, Is.EqualTo(start));

            ms = 200;
            tr.Deliver(WireFrameHelper.TickFrame(start + 4, false, null));
            session.Poll();
            Assert.That(clock.JitterMs, Is.Zero);

            long received = session.ReceivedBytes;
            Task<Result> reply = session.Send(AttackCmd, 1);
            session.FlushCommands();
            Assert.That(session.CommandBytes, Is.Positive);

            ms += 300;
            ulong before = clock.EstimatedTick;
            tr.Deliver(WireFrameHelper.TickFrame(start + 5, false, null, WireFrameHelper.OwnBlock(replies: new[] { (1UL, ReplyCode.Ok, "") })));
            session.Poll();

            Assert.That(reply.IsCompleted, Is.True);
            Assert.That(session.ReceivedBytes, Is.GreaterThan(received));
            Assert.That(clock.CommandLatencyMs, Is.EqualTo(300).Within(0.01));
            Assert.That(clock.JitterTicks, Is.Positive);
            Assert.That(clock.EstimatedTick, Is.GreaterThanOrEqualTo(before));

            ms += 60000;
            Assert.That(clock.EstimatedTick, Is.EqualTo(start + 10), "bound extrapolation during a stall");

            // Reconnect resets clock cleanly on new baseline.
            var tr2 = new FakeTransport();
            await session.ConnectAsync("ws://localhost:8080/ws", new ConnectOptions { Transport = tr2 });
            tr2.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok, tickRate: 20));
            tr2.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(3, false)));
            session.Poll();

            Assert.That(clock.EstimatedTick, Is.EqualTo(3UL));
            Assert.That(clock.CommandLatencyMs, Is.Zero);
            Assert.That(clock.JitterMs, Is.Zero);
        }
    }
}
