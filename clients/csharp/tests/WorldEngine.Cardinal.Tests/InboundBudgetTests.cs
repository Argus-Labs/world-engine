using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using Google.Protobuf;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.Cardinal.V2;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// A session whose game stops polling for a while: a loading screen, a stalled main thread. What
    /// waits for Poll is bounded in bytes and in age, one Poll applies a bounded part of it, and a
    /// session that fell behind ends the stream and comes back with a new baseline instead of
    /// skipping deltas.
    /// </summary>
    public class InboundBudgetTests
    {
        private static readonly Entity Ann = new Entity(1, 1);

        [SetUp]
        public void NoSynchronizationContext() => SynchronizationContext.SetSynchronizationContext(null);

        [Test]
        public void AStalledSessionCatchesUpAFewFramesAtATime()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            for (ulong tick = 11; tick <= 1010; tick++)
            {
                shard.TickUnpolled(new Frame.TickFrame { Tick = tick });
            }

            var applied = new List<int>();
            while (shard.Session.State.Tick < 1010 && applied.Count < 2000)
            {
                applied.Add(shard.Session.Poll());
            }

            Assert.That(applied.Max(), Is.EqualTo(InboundBudget.Default.MaxMessagesPerPoll), "one Poll applied the whole backlog");
            Assert.That(applied.Sum(), Is.EqualTo(1000));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public void TheEndOfTheStreamIsNoticedOnceNothingWaits()
        {
            var shard = new FakeShard();
            shard.Session.InboundBudget = new InboundBudget(4 << 20, TimeSpan.FromSeconds(5), 2);
            shard.GoLive(10, (Ann, 100, 100));
            for (ulong tick = 11; tick <= 15; tick++)
            {
                shard.TickUnpolled(new Frame.TickFrame { Tick = tick });
            }

            shard.Transport.Close();

            Assert.That(shard.Session.Poll(), Is.EqualTo(2));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Session.InboundMessages, Is.EqualTo(3));
            Assert.That(shard.Session.Poll(), Is.EqualTo(2));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Session.Poll(), Is.EqualTo(1));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Disconnected));
            Assert.That(shard.Session.FellBehind, Is.False);
            Assert.That(shard.Client.State.Tick, Is.EqualTo(15ul));
        }

        // What arrives while the queue is full is held back, as unread bytes on a socket: the queue
        // never holds more than its budget, and nothing is lost or reordered.
        [Test]
        public void AFullQueueHoldsTheRestBackUntilPollMakesRoom()
        {
            var shard = new FakeShard();
            var frames = new List<byte[]>();
            for (ulong tick = 11; tick <= 30; tick++)
            {
                var frame = new Frame.TickFrame { Tick = tick };
                frame.Upserts.Add(FakeShard.Health((Ann, 100 - (int)(tick - 10), 100)));
                frames.Add(new Frame.ServerMessage { Tick = frame }.ToByteArray());
            }

            int size = frames[0].Length;
            Assert.That(frames.TrueForAll(frame => frame.Length == size), Is.True);
            shard.Session.InboundBudget = new InboundBudget(3 * size, TimeSpan.FromSeconds(5), 64);
            shard.GoLive(10, (Ann, 100, 100));

            foreach (byte[] frame in frames)
            {
                shard.Transport.Deliver(frame);
            }

            Assert.That(shard.Session.InboundMessages, Is.EqualTo(3));
            Assert.That(shard.Session.InboundBytes, Is.EqualTo(3 * size));
            Assert.That(shard.Transport.Inbound.Held, Is.EqualTo(17));

            long most = 0;
            var ticks = new List<ulong>();
            shard.Session.FrameApplied += info =>
            {
                most = Math.Max(most, shard.Session.InboundBytes);
                ticks.Add(info.Tick);
            };

            Assert.That(shard.Session.Poll(), Is.EqualTo(20));
            Assert.That(most, Is.LessThanOrEqualTo(3 * size));
            Assert.That(ticks, Is.EqualTo(Enumerable.Range(11, 20).Select(t => (ulong)t)));
            Assert.That(shard.Client.State.TryGet(Ann, out Health health) && health.Current == 80, Is.True);
            Assert.That(shard.Transport.Inbound.Held, Is.EqualTo(0));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public void ASessionThatFellBehindEndsTheStreamAndComesBackWithANewBaseline()
        {
            TimeSpan now = TimeSpan.Zero;
            var shard = new FakeShard(() => now);
            shard.GoLive(10, (Ann, 100, 100));
            Task<Result> first = shard.Client.Combat.Attack(Ann, 10);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 20);
            int frames = 0;
            shard.Session.FrameApplied += info => frames++;
            bool toldWhy = false;
            shard.Session.StatusChanged += status => toldWhy |= status == SessionStatus.Disconnected && shard.Session.FellBehind;

            // The reply to the first command and its effect arrive; the game does not poll.
            var replied = new Frame.TickFrame { Tick = 11 };
            replied.Upserts.Add(FakeShard.Health((Ann, 90, 100)));
            replied.Replies.Add(FakeShard.Reply(1));
            shard.TickUnpolled(replied);
            now = TimeSpan.FromSeconds(1);
            shard.TickUnpolled(new Frame.TickFrame { Tick = 12 });
            now = TimeSpan.FromSeconds(5);

            // The depth is there for a game's telemetry. Five seconds is the bound, not past it.
            Assert.That(shard.Session.InboundMessages, Is.EqualTo(2));
            Assert.That(shard.Session.InboundBytes, Is.GreaterThan(0));
            Assert.That(shard.Session.InboundAge, Is.EqualTo(TimeSpan.FromSeconds(5)));
            Assert.That(shard.Transport.Inbound.Overflowed, Is.False);

            now = TimeSpan.FromSeconds(5.5);
            Assert.That(shard.Session.Poll(), Is.EqualTo(0));

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Disconnected));
            Assert.That(shard.Session.FellBehind && toldWhy, Is.True);
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(StreamEnd.Unavailable));
            Assert.That(shard.Session.MayReconnect, Is.True);
            Assert.That(shard.Transport.IsClosed, Is.True);
            Assert.That(shard.Session.InboundMessages, Is.EqualTo(0));
            Assert.That(frames, Is.EqualTo(0), "nothing of what waited was applied");
            Assert.That(shard.Client.State.Tick, Is.EqualTo(10ul), "the state is as of the last frame applied");
            Assert.That(shard.Client.State.TryGet(Ann, out Health before) && before.Current == 100, Is.True);

            // The rule for a stream that ended: the commands that wait go on waiting for the next
            // stream, the one whose reply was dropped with the rest included.
            Assert.That(first.IsCompleted || second.IsCompleted, Is.False);
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(2));
            Assert.That(shard.Session.Poll(), Is.EqualTo(0));

            // A new stream: its baseline replaces the state.
            shard.Connect();
            Assert.That(shard.Session.FellBehind, Is.False);
            shard.Hello(streamEpoch: 1);
            shard.Baseline(40, false, FakeShard.Health((Ann, 70, 100)));

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Client.State.Tick, Is.EqualTo(40ul));
            Assert.That(shard.Client.State.TryGet(Ann, out Health after) && after.Current == 70, Is.True);
            shard.Client.Combat.Attack(Ann, 1);
            Assert.That(
                shard.CommandSeqs(),
                Is.EqualTo(new ulong[] { 1, 2, 3 }),
                "the same stream epoch and token: the commands that waited go again, and sequence numbers go on");

            // The shard answers the first from memory and runs the second.
            var replies = new Frame.TickFrame { Tick = 41 };
            replies.Replies.Add(FakeShard.Reply(1));
            replies.Replies.Add(FakeShard.Reply(2));
            shard.Tick(replies);
            Assert.That(first.IsCompleted && second.IsCompleted, Is.True);
            Assert.That(first.Result.Code, Is.EqualTo(ResultCode.Ok));
            Assert.That(second.Result.Code, Is.EqualTo(ResultCode.Ok));
        }

        // A session that fell behind ends the stream itself and drops what came after, the shard's
        // reason for an end with it: a new stream cures that. A shard that had already ended the
        // stream for a newer session of the same identity is believed, though: the session stays
        // replaced and fails its commands, and does not come back by itself, or two instances of
        // the identity would replace each other for ever.
        [TestCase(StreamEnd.Closed, SessionStatus.Disconnected, StreamEnd.Unavailable)]
        [TestCase(StreamEnd.Unavailable, SessionStatus.Disconnected, StreamEnd.Unavailable)]
        [TestCase(StreamEnd.Superseded, SessionStatus.Superseded, StreamEnd.Superseded)]
        public void ASessionReplacedWhileItWasBehindStaysReplaced(StreamEnd shardSaid, SessionStatus status, StreamEnd ended)
        {
            TimeSpan now = TimeSpan.Zero;
            var shard = new FakeShard(() => now);
            shard.GoLive(10, (Ann, 100, 100));
            Task<Result> waiting = shard.Client.Combat.Attack(Ann, 10);

            shard.TickUnpolled(new Frame.TickFrame { Tick = 11 });
            shard.Transport.Close(shardSaid);
            now = InboundBudget.Default.MaxAge + TimeSpan.FromSeconds(1);

            Assert.That(shard.Session.Poll(), Is.EqualTo(0));
            Assert.That(shard.Session.FellBehind, Is.True);
            Assert.That(shard.Session.Status, Is.EqualTo(status));
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(ended));
            Assert.That(shard.Session.MayReconnect, Is.EqualTo(ended != StreamEnd.Superseded));
            if (ended == StreamEnd.Superseded)
            {
                Assert.That(waiting.IsCompleted && waiting.Result.Code == ResultCode.Superseded, Is.True);
                Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));
            }
            else
            {
                Assert.That(waiting.IsCompleted, Is.False, "the command waits for the next stream");
                Assert.That(shard.Session.PendingCommands, Is.EqualTo(1));
            }
        }

        // A reader learns that the session fell behind the moment it adds the next message, so it
        // stops reading then, not at the session's next Poll. A reader held back by a full queue is
        // told no when the session gives the stream up.
        [Test]
        public void AReaderStopsOnceTheSessionIsBehind()
        {
            TimeSpan now = TimeSpan.Zero;
            var shard = new FakeShard(() => now);
            byte[] frame11 = new Frame.ServerMessage { Tick = new Frame.TickFrame { Tick = 11 } }.ToByteArray();
            byte[] frame12 = new Frame.ServerMessage { Tick = new Frame.TickFrame { Tick = 12 } }.ToByteArray();
            shard.Session.InboundBudget = new InboundBudget(frame11.Length, TimeSpan.FromSeconds(5), 64);
            shard.GoLive(10, (Ann, 100, 100));

            InboundQueue inbound = shard.Transport.Inbound;
            Assert.That(inbound.Add(frame11).Result, Is.True);
            Task<bool> held = inbound.Add(frame12);
            Assert.That(held.IsCompleted, Is.False, "the queue is full: the reader waits");

            now = TimeSpan.FromSeconds(6);
            Task<bool> late = inbound.Add(frame12);
            Assert.That(late.IsCompleted && !late.Result, Is.True, "the session is behind: the reader stops");
            Assert.That(inbound.Overflowed, Is.True);

            Assert.That(shard.Session.Poll(), Is.EqualTo(0));
            Assert.That(shard.Session.FellBehind, Is.True);
            Assert.That(held.IsCompleted && !held.Result, Is.True, "the held reader is told no");
            Assert.That(inbound.IsEmpty, Is.True);
            Assert.That(inbound.Add(frame12).Result, Is.False, "nothing is taken after");
        }

        public enum GiveUp
        {
            Close,
            Connect,
            Fault,
            Refusal,
        }

        // A reader held back by a full queue is let go, whichever way the session gives the stream
        // up; otherwise it would wait for a Poll that never comes, holding the queue's buffers.
        [TestCase(GiveUp.Close, SessionStatus.Closed)]
        [TestCase(GiveUp.Connect, SessionStatus.Connecting)]
        [TestCase(GiveUp.Fault, SessionStatus.Faulted)]
        [TestCase(GiveUp.Refusal, SessionStatus.Refused)]
        public void ASessionThatGivesAStreamUpLetsItsReaderGo(GiveUp how, SessionStatus status)
        {
            var shard = new FakeShard();

            // One message at a time: the queue is full whenever it holds one.
            shard.Session.InboundBudget = new InboundBudget(1, TimeSpan.FromSeconds(5), 64);
            byte[] first;
            if (how == GiveUp.Refusal)
            {
                shard.Connect();
                first = new Frame.ServerMessage
                {
                    Hello = new Frame.ServerHello { ProtocolEpoch = CombatSchema.ProtocolEpoch, Status = Frame.HelloStatus.UpdateRequired },
                }.ToByteArray();
            }
            else
            {
                shard.GoLive(10, (Ann, 100, 100));
                var tick = new Frame.TickFrame { Tick = 11 };
                if (how == GiveUp.Fault)
                {
                    // Upserts with one index, no generation and no row: malformed.
                    var upserts = new Frame.TableUpserts { TypeId = CombatSchema.Health.Id };
                    upserts.Indexes.Add(1);
                    tick.Upserts.Add(upserts);
                }

                first = new Frame.ServerMessage { Tick = tick }.ToByteArray();
            }

            InboundQueue inbound = shard.Transport.Inbound;
            byte[] later = new Frame.ServerMessage { Tick = new Frame.TickFrame { Tick = 12 } }.ToByteArray();
            Assert.That(inbound.Add(first).Result, Is.True);
            Task<bool> next = inbound.Add(later);
            Task<bool> last = inbound.Add(later);
            Assert.That(next.IsCompleted || last.IsCompleted, Is.False, "the reader waits for room");

            switch (how)
            {
                case GiveUp.Close:
                    shard.Session.Close();
                    break;
                case GiveUp.Connect:
                    shard.Session.Connect(new InMemoryTransport());
                    break;
                default:
                    // Applies the first message: the fault, or the refusal. Taking it made room for
                    // the next, which the session never gets to.
                    shard.Session.Poll();
                    break;
            }

            Assert.That(shard.Session.Status, Is.EqualTo(status));
            Assert.That(last.IsCompleted && !last.Result, Is.True, "the held reader is let go");
            Assert.That(inbound.IsEmpty, Is.True);
            Assert.That(inbound.Add(later).Result, Is.False, "nothing is taken after");
            Assert.That(inbound.Overflowed || shard.Session.FellBehind, Is.False, "giving a stream up is not falling behind");
        }

        // A tool that replays a recording at its own pace lifts the budget.
        [Test]
        public void AToolMayLiftTheBudget()
        {
            TimeSpan now = TimeSpan.Zero;
            var shard = new FakeShard(() => now);
            shard.Session.InboundBudget = InboundBudget.Unbounded;
            shard.GoLive(10, (Ann, 100, 100));
            for (ulong tick = 11; tick <= 1010; tick++)
            {
                shard.TickUnpolled(new Frame.TickFrame { Tick = tick });
            }

            now = TimeSpan.FromHours(1);
            Assert.That(shard.Session.Poll(), Is.EqualTo(1000));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Client.State.Tick, Is.EqualTo(1010ul));
        }

        // A baseline larger than the byte budget still arrives, whole, after a session fell behind:
        // the queue holds it back part by part instead of overflowing, so a new stream is never
        // turned away by its own baseline.
        [Test]
        public void ABaselineLargerThanTheBudgetStillArrives()
        {
            TimeSpan now = TimeSpan.Zero;
            var shard = new FakeShard(() => now);
            shard.Session.InboundBudget = new InboundBudget(256, TimeSpan.FromSeconds(5), 64);
            shard.GoLive(10, (Ann, 100, 100));

            shard.TickUnpolled(new Frame.TickFrame { Tick = 11 });
            now = TimeSpan.FromSeconds(6);
            shard.Session.Poll();
            Assert.That(shard.Session.FellBehind, Is.True);

            shard.Connect();
            var hello = new Frame.ServerMessage
            {
                Hello = new Frame.ServerHello
                {
                    ProtocolEpoch = CombatSchema.ProtocolEpoch,
                    SchemaHash = ByteString.CopyFrom(CombatSchema.SchemaHash),
                    StreamEpoch = 1,
                    Status = Frame.HelloStatus.Ok,
                    TickRate = 20,
                },
            };
            shard.Transport.Deliver(hello.ToByteArray());

            const int Parts = 8, RowsPerPart = 40;
            int largest = 0;
            for (int part = 0; part < Parts; part++)
            {
                var rows = new (Entity, int, int)[RowsPerPart];
                for (int row = 0; row < RowsPerPart; row++)
                {
                    rows[row] = (new Entity((uint)(part * RowsPerPart + row + 1), 1), row, 100);
                }

                var baseline = new Frame.Baseline { Tick = 50, More = part < Parts - 1 };
                baseline.Tables.Add(FakeShard.Health(rows));
                byte[] message = new Frame.ServerMessage { Baseline = baseline }.ToByteArray();
                largest = Math.Max(largest, message.Length);
                shard.Transport.Deliver(message);
            }

            Assert.That(largest, Is.GreaterThan(256), "every part is larger than the budget");
            Assert.That(shard.Transport.Inbound.Held, Is.EqualTo(Parts));

            long most = 0;
            shard.Client.State.Table<Health>().Added += (Entity entity, in Health row) => most = Math.Max(most, shard.Session.InboundBytes);
            shard.Session.Poll();

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Session.FellBehind, Is.False);
            Assert.That(shard.Client.State.Table<Health>().Count, Is.EqualTo(Parts * RowsPerPart));
            Assert.That(most, Is.LessThanOrEqualTo(largest), "one message at a time");
        }

        // A reader on another thread, as a network transport has: it stops while the queue is full,
        // and every message arrives, in order.
        [Test]
        [Timeout(60000)]
        public void AReaderOnAnotherThreadWaitsWhileTheQueueIsFull()
        {
            var client = new CombatShard();
            var transport = new ThreadedTransport();
            var messages = new List<byte[]>
            {
                new Frame.ServerMessage
                {
                    Hello = new Frame.ServerHello
                    {
                        ProtocolEpoch = CombatSchema.ProtocolEpoch, StreamEpoch = 1, Status = Frame.HelloStatus.Ok, TickRate = 20,
                    },
                }.ToByteArray(),
                new Frame.ServerMessage { Baseline = new Frame.Baseline { Tick = 10 } }.ToByteArray(),
            };
            for (ulong tick = 11; tick <= 510; tick++)
            {
                var frame = new Frame.TickFrame { Tick = tick };
                frame.Upserts.Add(FakeShard.Health((Ann, (int)tick, 1000)));
                messages.Add(new Frame.ServerMessage { Tick = frame }.ToByteArray());
            }

            int size = messages.Skip(2).Max(message => message.Length);

            // An age bound no load on the machine reaches: this test is about the bytes.
            client.Session.InboundBudget = new InboundBudget(4 * size, TimeSpan.FromMinutes(10), 3);
            client.Session.Connect(transport);

            var ticks = new List<ulong>();
            client.Session.FrameApplied += info => ticks.Add(info.Tick);
            Task reading = transport.Read(messages);

            long most = 0;
            int held = 0, polls = 0, largestPoll = 0;
            var clock = Stopwatch.StartNew();
            while (client.Session.Status != SessionStatus.Disconnected && clock.Elapsed < TimeSpan.FromSeconds(50))
            {
                most = Math.Max(most, client.Session.InboundBytes);
                held = Math.Max(held, transport.Inbound.Held);
                int applied = client.Session.Poll();
                largestPoll = Math.Max(largestPoll, applied);
                polls++;
                if (applied == 0)
                {
                    Thread.Sleep(1);
                }
            }

            Assert.That(reading.Wait(TimeSpan.FromSeconds(5)), Is.True);
            Assert.That(client.Session.Status, Is.EqualTo(SessionStatus.Disconnected));
            Assert.That(client.Session.FellBehind, Is.False);
            Assert.That(ticks, Is.EqualTo(Enumerable.Range(11, 500).Select(t => (ulong)t)), "every frame, in order");
            Assert.That(most, Is.LessThanOrEqualTo(4 * size));
            Assert.That(held, Is.LessThanOrEqualTo(1), "a reader that waits holds back one message at most");
            Assert.That(largestPoll, Is.LessThanOrEqualTo(3));
            Assert.That(transport.Waits, Is.GreaterThan(0), "the reader found the queue full");
            TestContext.Progress.WriteLine("threaded reader: " + polls + " polls, " + transport.Waits + " waits, most " + most + " B of " + (4 * size));
        }

        [Test]
        public void TheBudgetIsPositive()
        {
            Assert.Throws<ArgumentOutOfRangeException>(() => new InboundBudget(0, TimeSpan.FromSeconds(1), 1));
            Assert.Throws<ArgumentOutOfRangeException>(() => new InboundBudget(1, TimeSpan.Zero, 1));
            Assert.Throws<ArgumentOutOfRangeException>(() => new InboundBudget(1, TimeSpan.FromSeconds(1), 0));
            Assert.Throws<ArgumentNullException>(() => new FakeShard().Session.InboundBudget = null!);
        }

        /// <summary>A transport whose reader runs on the thread pool, as a network transport's does.</summary>
        private sealed class ThreadedTransport : ITransport
        {
            private volatile bool _ended;
            private int _waits;

            public InboundQueue Inbound { get; } = new InboundQueue();

            public bool IsClosed => _ended && Inbound.IsEmpty;

            public StreamEnd End => IsClosed ? StreamEnd.Closed : StreamEnd.None;

            /// <summary>How many times the reader found the queue full and waited.</summary>
            public int Waits => Volatile.Read(ref _waits);

            public void Send(ReadOnlySpan<byte> message)
            {
            }

            public void Close() => _ended = true;

            public Task Read(IReadOnlyList<byte[]> messages) => Task.Run(async () =>
            {
                foreach (byte[] message in messages)
                {
                    Task<bool> added = Inbound.Add(message);
                    if (!added.IsCompleted)
                    {
                        Interlocked.Increment(ref _waits);
                    }

                    if (!await added.ConfigureAwait(false))
                    {
                        break;
                    }
                }

                _ended = true;
            });
        }
    }
}
