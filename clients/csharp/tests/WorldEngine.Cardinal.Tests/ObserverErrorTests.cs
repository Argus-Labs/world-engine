using System;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.Cardinal.V2;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// An observer of the session that throws: <see cref="ShardSession.CommandCompleted"/> or
    /// <see cref="ShardSession.StatusChanged"/>. Whatever path gives a command its outcome, every
    /// one of them gets it, the session finishes what it was doing, and the observer's exception
    /// comes out of the call afterwards.
    /// </summary>
    public class ObserverErrorTests
    {
        private static readonly Entity Ann = new Entity(1, 1);

        public enum Ending
        {
            /// <summary>The stream ends and Poll notices.</summary>
            StreamEnd,

            /// <summary>The application closes the session.</summary>
            Close,

            /// <summary>The shard sends a malformed frame.</summary>
            Fault,

            /// <summary>The next stream's hello refuses the session.</summary>
            Refusal,

            /// <summary>The next stream's hello has another stream epoch.</summary>
            NewStreamEpoch,
        }

        public enum Thrower
        {
            CommandCompleted,
            StatusChanged,
        }

        [SetUp]
        public void NoSynchronizationContext() => SynchronizationContext.SetSynchronizationContext(null);

        [TestCase(Ending.StreamEnd, Thrower.CommandCompleted, SessionStatus.Disconnected, new[] { ResultCode.Disconnected, ResultCode.Disconnected, ResultCode.Disconnected })]
        [TestCase(Ending.StreamEnd, Thrower.StatusChanged, SessionStatus.Disconnected, new[] { ResultCode.Disconnected, ResultCode.Disconnected, ResultCode.Disconnected })]
        [TestCase(Ending.Close, Thrower.CommandCompleted, SessionStatus.Closed, new[] { ResultCode.Closed, ResultCode.Closed, ResultCode.Closed })]
        [TestCase(Ending.Close, Thrower.StatusChanged, SessionStatus.Closed, new[] { ResultCode.Closed, ResultCode.Closed, ResultCode.Closed })]
        [TestCase(Ending.Fault, Thrower.CommandCompleted, SessionStatus.Faulted, new[] { ResultCode.Disconnected, ResultCode.Disconnected, ResultCode.Disconnected })]
        [TestCase(Ending.Fault, Thrower.StatusChanged, SessionStatus.Faulted, new[] { ResultCode.Disconnected, ResultCode.Disconnected, ResultCode.Disconnected })]
        [TestCase(Ending.Refusal, Thrower.CommandCompleted, SessionStatus.Refused, new[] { ResultCode.Refused, ResultCode.Refused, ResultCode.Refused })]
        [TestCase(Ending.Refusal, Thrower.StatusChanged, SessionStatus.Refused, new[] { ResultCode.Refused, ResultCode.Refused, ResultCode.Refused })]
        [TestCase(Ending.NewStreamEpoch, Thrower.CommandCompleted, SessionStatus.Syncing, new[] { ResultCode.StreamEpochChanged, ResultCode.StreamEpochChanged, ResultCode.StreamEpochChanged })]
        public void AThrowingObserverLeavesNoCommandWaiting(Ending ending, Thrower thrower, SessionStatus status, ResultCode[] codes)
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            Task<Result>[] tasks =
            {
                shard.Client.Combat.Attack(Ann, 1),
                shard.Client.Combat.Attack(Ann, 2),
                shard.Client.Combat.Attack(Ann, 3),
            };

            if (ending == Ending.Refusal || ending == Ending.NewStreamEpoch)
            {
                // A new stream: the commands wait for its hello to say what became of them.
                shard.Connect();
            }

            var failure = new InvalidOperationException("the game's observer failed");
            int heard = 0;
            if (thrower == Thrower.CommandCompleted)
            {
                shard.Session.CommandCompleted += (seq, result) =>
                {
                    heard++;
                    if (seq == 1)
                    {
                        throw failure;
                    }
                };
            }
            else
            {
                shard.Session.StatusChanged += changed =>
                {
                    if (changed == status)
                    {
                        throw failure;
                    }
                };
            }

            Exception? thrown = Catch(() => End(shard, ending));

            for (int i = 0; i < tasks.Length; i++)
            {
                Assert.That(tasks[i].IsCompleted, Is.True, "command " + (i + 1) + " still waits");
            }

            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));
            Assert.That(Array.ConvertAll(tasks, task => task.Result.Code), Is.EqualTo(codes));
            Assert.That(shard.Session.Status, Is.EqualTo(status));
            Assert.That(thrown, Is.SameAs(failure), "the observer's own exception, after the session is done");
            if (thrower == Thrower.CommandCompleted)
            {
                Assert.That(heard, Is.EqualTo(3), "the observer heard every command");
            }

            // Nothing is left for a second Close to do.
            shard.Session.Close();
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));
        }

        // An observer that throws for one reply neither stops the frame nor ends the stream: the other
        // replies are their commands' only answer.
        [Test]
        public void AThrowingObserverOfAReplyLeavesTheFrameWhole()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            Task<Result>[] tasks =
            {
                shard.Client.Combat.Attack(Ann, 1),
                shard.Client.Combat.Attack(Ann, 2),
                shard.Client.Combat.Attack(Ann, 3),
            };
            var failure = new InvalidOperationException("the game's observer failed");
            var heard = new System.Collections.Generic.List<ulong>();
            shard.Session.CommandCompleted += (seq, result) =>
            {
                heard.Add(seq);
                if (seq == 1)
                {
                    throw failure;
                }
            };
            int frames = 0;
            shard.Session.FrameApplied += info => frames++;

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Upserts.Add(FakeShard.Health((Ann, 94, 100)));
            frame.Replies.Add(FakeShard.Reply(1));
            frame.Replies.Add(FakeShard.Reply(2, Frame.ReplyCode.Rejected, "no"));
            frame.Replies.Add(FakeShard.Reply(3));

            Assert.That(Catch(() => shard.Tick(frame)), Is.SameAs(failure));
            Assert.That(tasks.All(task => task.IsCompleted), Is.True);
            Assert.That(tasks.Select(task => task.Result.Code), Is.EqualTo(new[] { ResultCode.Ok, ResultCode.Rejected, ResultCode.Ok }));
            Assert.That(heard, Is.EqualTo(new ulong[] { 1, 2, 3 }));
            Assert.That(frames, Is.EqualTo(1), "the frame was applied in full");
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));

            shard.Tick(new Frame.TickFrame { Tick = 12 });
            Assert.That(shard.Client.State.Tick, Is.EqualTo(12ul), "the stream goes on");
        }

        // A handler that throws later in the same frame still faults the stream; the observer's error
        // follows the handler's, and the replies already applied keep the shard's answer.
        [Test]
        public void AHandlerErrorAfterAThrowingReplyObserverFaultsTheStream()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            shard.Session.CommandCompleted += (seq, result) =>
            {
                if (seq == 1)
                {
                    throw new InvalidOperationException("the observer's bug");
                }
            };
            shard.Session.FrameApplied += info => throw new InvalidOperationException("the game's own bug");

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Replies.Add(FakeShard.Reply(1));
            var thrown = Assert.Throws<AggregateException>(() => shard.Tick(frame));

            Assert.That(thrown!.InnerExceptions.Select(e => e.Message), Is.EqualTo(new[] { "the game's own bug", "the observer's bug" }));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Faulted));
            Assert.That(first.IsCompleted && first.Result.Code == ResultCode.Ok, Is.True);
            Assert.That(second.IsCompleted && second.Result.Code == ResultCode.Disconnected, Is.True);
        }

        // The repro of the review: an observer that throws for one command of a closed session.
        [Test]
        public void ACommandIsCompleteBeforeItsObserverMayThrow()
        {
            var shard = new FakeShard();
            shard.GoLive(10);
            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            bool done = false;
            shard.Session.CommandCompleted += (seq, result) =>
            {
                if (seq == 1)
                {
                    throw new InvalidOperationException("UI failed");
                }
            };

            async Task AwaitTheFirst()
            {
                await first;
                done = true;
            }

            Task awaiting = AwaitTheFirst();

            Assert.Throws<InvalidOperationException>(() => shard.Session.Close());
            Assert.That(first.IsCompleted && second.IsCompleted, Is.True);
            Assert.That(awaiting.IsCompletedSuccessfully && done, Is.True, "the continuation ran");
            Assert.DoesNotThrow(() => shard.Session.Close());
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));
        }

        [Test]
        public void EveryObserverErrorIsReported()
        {
            var shard = new FakeShard();
            shard.GoLive(10);
            Task<Result>[] tasks = { shard.Client.Combat.Attack(Ann, 1), shard.Client.Combat.Attack(Ann, 2) };
            shard.Session.StatusChanged += changed => throw new InvalidOperationException("status " + changed);
            shard.Session.CommandCompleted += (seq, result) => throw new InvalidOperationException("command " + seq);

            var thrown = Assert.Throws<AggregateException>(() => shard.Session.Close());
            Assert.That(
                thrown!.InnerExceptions.Select(e => e.Message),
                Is.EqualTo(new[] { "status Closed", "command 1", "command 2" }));
            Assert.That(Array.TrueForAll(tasks, task => task.IsCompleted && task.Result.Code == ResultCode.Closed), Is.True);
        }

        // A handler that throws while a frame is applied still faults the stream, and the game sees
        // its exception first, with what observers threw while the commands that waited were failed.
        [Test]
        public void AHandlerErrorComesFirstAndObserverErrorsFollow()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            Task<Result> waiting = shard.Client.Combat.Attack(Ann, 1);
            shard.Client.State.Table<Health>().Updated += (Entity entity, in Health before, in Health now) =>
                throw new InvalidOperationException("the game's own bug");
            shard.Session.CommandCompleted += (seq, result) => throw new InvalidOperationException("the observer's bug");

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Upserts.Add(FakeShard.Health((Ann, 1, 100)));

            var thrown = Assert.Throws<AggregateException>(() => shard.Tick(frame));
            Assert.That(
                thrown!.InnerExceptions.Select(e => e.Message),
                Is.EqualTo(new[] { "the game's own bug", "the observer's bug" }));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Faulted));
            Assert.That(waiting.IsCompleted && waiting.Result.Code == ResultCode.Disconnected, Is.True);
        }

        private static void End(FakeShard shard, Ending ending)
        {
            switch (ending)
            {
                case Ending.StreamEnd:
                    shard.Transport.Close();
                    shard.Session.Poll();
                    break;
                case Ending.Close:
                    shard.Session.Close();
                    break;
                case Ending.Fault:
                    // Upserts with one index, no generation and no row: malformed.
                    var bad = new Frame.TickFrame { Tick = 11 };
                    var upserts = new Frame.TableUpserts { TypeId = CombatSchema.Health.Id };
                    upserts.Indexes.Add(1);
                    bad.Upserts.Add(upserts);
                    shard.Tick(bad);
                    break;
                case Ending.Refusal:
                    shard.Hello(status: Frame.HelloStatus.UpdateRequired, message: "update the client");
                    break;
                case Ending.NewStreamEpoch:
                    shard.Hello(streamEpoch: 2);
                    break;
            }
        }

        private static Exception? Catch(Action action)
        {
            try
            {
                action();
                return null;
            }
            catch (Exception e)
            {
                return e;
            }
        }
    }
}
