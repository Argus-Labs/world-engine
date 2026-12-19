using System;
using System.Collections.Generic;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    [TestFixture]
    public sealed class HardeningTests
    {
        [Test]
        public async Task ThrowingEventHandlerIsIsolatedAndDoesNotDropSubsequentEventsOrReplies()
        {
            var pingCmd = new CommandType<int>(
                201u,
                "test.Ping",
                (ref MsgPackReader r) => r.ReadInt32(),
                (MsgPackWriter w, in int v) => w.WriteInt64(v));
            var evA = new EventType<int>(
                202u,
                "test.EvA",
                (ref MsgPackReader r) => r.ReadInt32());
            var evB = new EventType<int>(
                203u,
                "test.EvB",
                (ref MsgPackReader r) => r.ReadInt32());

            var schema = new WorldSchema(
                4u,
                "hash1",
                1UL,
                Array.Empty<string>(),
                new ITypeDescriptor[] { pingCmd, evA, evB });

            var transport = new FakeTransport();
            using var session = new ShardSession(schema);
            var errors = new List<Exception>();
            var receivedB = new List<int>();
            var statuses = new List<SessionStatus>();
            session.HandlerError += ex => errors.Add(ex);
            session.StatusChanged += s => statuses.Add(s);
            session.Events(evA).Received += (_, __) => throw new InvalidOperationException("boom");
            session.Events(evB).Received += (v, _) => receivedB.Add(v);

            await session.ConnectAsync("ws://localhost/ws", new ConnectOptions { Transport = transport });

            // Push ServerHello with an extra trailing envelope element to test forward-compat.
            var w = new MsgPackWriter();
            w.WriteArrayHeader(3);
            w.WriteUInt64(1); // ServerFrameHello
            w.WriteArrayHeader(6);
            w.WriteUInt64((ulong)HelloStatus.Ok);
            w.WriteString("hash1");
            w.WriteUInt64(1);
            w.WriteUInt64(20);
            w.WriteString("sess-1");
            w.WriteString("");
            w.WriteString("future-envelope-extension");
            transport.Deliver(w.ToArray());

            // Push an unknown future server frame kind 99 -> must be skipped without killing session.
            w.Reset();
            w.WriteArrayHeader(2);
            w.WriteUInt64(99);
            w.WriteArrayHeader(1);
            w.WriteString("ignored");
            transport.Deliver(w.ToArray());

            // Push Baseline.
            transport.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(0, false)));

            // Before Poll(), StatusChanged for Live must not have fired off-thread.
            Assert.That(statuses, Does.Not.Contain(SessionStatus.Live));

            session.Poll();
            Assert.That(session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(statuses, Contains.Item(SessionStatus.Live));

            var cmdTask = session.Send(pingCmd, 7);
            await session.FlushCommandsAsync();

            // Build Tick containing evA (throws), evB (must still run), and reply seq=1 (must still resolve).
            byte[] shared = WireFrameHelper.SharedBlock(
                bcastEvents: new[]
                {
                    (0u, evA.TypeId, WireFrameHelper.EncodeInt32(11)),
                    (1u, evB.TypeId, WireFrameHelper.EncodeInt32(22)),
                });
            byte[] own = WireFrameHelper.OwnBlock(
                replies: new[]
                {
                    (1UL, ReplyCode.Ok, string.Empty),
                });
            transport.Deliver(WireFrameHelper.TickFrame(1, false, shared, own));

            session.Poll();

            Assert.That(session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(errors.Count, Is.EqualTo(1));
            Assert.That(receivedB, Is.EqualTo(new[] { 22 }));
            Assert.That(cmdTask.IsCompleted, Is.True);
            Assert.That((await cmdTask).Ok, Is.True);
        }
    }
}
