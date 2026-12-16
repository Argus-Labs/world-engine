using System;
using NUnit.Framework;
using Frame = WorldEngine.Proto.World.V2;

namespace WorldEngine.World.Tests
{
    public sealed class NetworkClockTests
    {
        [Test]
        public void LatencyUsesQueueAgeSoLongFramesDoNotCompoundDelay()
        {
            int ms = 0;
            var server = new FakeShard(() => TimeSpan.FromMilliseconds(ms));
            server.GoLive(1);
            var session = server.Session;
            session.SimulateLatency(50, 200);
            var first = server.Client.Combat.Attack(new Entity(1, 1), 3);
            ms = 12;
            var second = server.Client.Combat.Attack(new Entity(1, 1), 3);
            Assert.That(server.CommandSeqs(), Is.Empty);
            ms = 51;
            session.Poll();
            Assert.That(server.CommandSeqs(), Is.EqualTo(new[] { 1UL }));
            ms = 65;
            session.Poll();
            Assert.That(server.CommandSeqs(), Is.EqualTo(new[] { 1UL, 2UL }));
            server.TickUnpolled(new Frame.TickFrame { Tick = 2, Replies = { FakeShard.Reply(1) } });
            ms = 90;
            server.TickUnpolled(new Frame.TickFrame { Tick = 3, Replies = { FakeShard.Reply(2) } });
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
        public void QueuedSendsCannotLeakThroughAbandonAndChangingProfilePreservesOrder()
        {
            var server = new FakeShard();
            server.GoLive(1);
            server.Session.SimulateLatency(5000, 0, 3, seed: 23);
            _ = server.Client.Combat.Attack(new Entity(1, 1), 3);
            server.Session.AbandonPending();
            _ = server.Client.Combat.Attack(new Entity(1, 1), 4);
            server.Session.SimulateLatency(0, 0);
            _ = server.Client.Combat.Attack(new Entity(1, 1), 5);
            Assert.That(server.CommandSeqs(), Is.EqualTo(new[] { 2UL, 3UL }));
        }

        [Test]
        public void SparseTicksDoNotInflateJitterAndReconnectRestartsTheClock()
        {
            double ms = 0;
            var server = new FakeShard(() => TimeSpan.FromMilliseconds(ms));
            const ulong start = 1UL << 60;
            server.GoLive(start);
            var clock = server.Session.Clock;
            Assert.That(clock.EstimatedTick, Is.EqualTo(start));
            ms = 200;
            server.Tick(new Frame.TickFrame { Tick = start + 4 });
            Assert.That(clock.JitterMs, Is.Zero);
            var received = server.Session.ReceivedBytes;
            var reply = server.Client.Combat.Attack(new Entity(1, 1), 1);
            Assert.That(server.Session.CommandBytes, Is.Positive);
            ms += 300;
            ulong before = clock.EstimatedTick;
            server.Tick(new Frame.TickFrame { Tick = start + 5, Replies = { FakeShard.Reply(1) } });
            Assert.That(reply.IsCompleted, Is.True);
            Assert.That(server.Session.ReceivedBytes, Is.GreaterThan(received));
            Assert.That(clock.CommandLatencyMs, Is.EqualTo(300).Within(0.01));
            Assert.That(clock.JitterTicks, Is.Positive);
            Assert.That(clock.EstimatedTick, Is.GreaterThanOrEqualTo(before));
            ms += 60000;
            Assert.That(clock.EstimatedTick, Is.EqualTo(start + 10), "bound extrapolation during a stall");
            server.Restart(false);
            server.Baseline(3, false);
            Assert.That(clock.EstimatedTick, Is.EqualTo(3));
            Assert.That(clock.CommandLatencyMs, Is.Zero);
            Assert.That(clock.JitterMs, Is.Zero);
            server.Session.Forget();
            Assert.That(clock.EstimatedTick, Is.Zero);
            Assert.That(server.Session.ReceivedBytes, Is.Zero);
        }
    }
}
