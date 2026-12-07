using System.Collections.Generic;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.Cardinal.V2;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// Durable commands, as the API shows them to a game: the reply that arrives in a reply batch,
    /// outside the tick frames, and what a restart of the shard takes back now that a shard does
    /// not wait for its journal before it sends a frame. The corpus scenarios "shatter-durable",
    /// "shatter-durable-faults" and "shatter-rollback" hold the same rules byte for byte.
    /// </summary>
    /// <remarks>
    /// A session is not told which commands a game declared durable, and these tests need no
    /// shard that knows: the fake one answers a command in a frame or in a batch as each test says.
    /// </remarks>
    public class DurableCommandTests
    {
        private static readonly Entity Ann = new Entity(1, 1);
        private static readonly Entity Bob = new Entity(2, 1);

        [SetUp]
        public void NoSynchronizationContext()
        {
            // A continuation of an awaited command then runs where the reply is applied: inside Poll.
            SynchronizationContext.SetSynchronizationContext(null);
        }

        /// <summary>A session that is live at tick 10, in a sequence space the shard named.</summary>
        private static FakeShard Live()
        {
            var shard = new FakeShard();
            shard.Connect();
            shard.Hello(token: "space-1");
            shard.Baseline(10, false, FakeShard.Health((Ann, 100, 100), (Bob, 50, 50)));
            return shard;
        }

        /// <summary>A tick frame that sets one Health row and answers nothing.</summary>
        private static Frame.TickFrame Hit(ulong tick, Entity entity, int current, int max)
        {
            var frame = new Frame.TickFrame { Tick = tick };
            frame.Upserts.Add(FakeShard.Health((entity, current, max)));
            return frame;
        }

        private static int HealthOf(FakeShard shard, Entity entity)
        {
            Assert.That(shard.Client.State.TryGet(entity, out Health health), Is.True, "no Health row for " + entity);
            return health.Current;
        }

        [Test]
        public void ADurableReplyCompletesItsCommandThroughABatchAndNoFrame()
        {
            FakeShard shard = Live();
            var order = new List<string>();
            shard.Session.FrameApplied += frame => order.Add("frame " + frame.Tick);
            shard.Session.CommandCompleted += (seq, result) => order.Add("done " + seq + " " + result.Code);

            int seen = -1;
            async Task AttackThenLook()
            {
                Result result = await shard.Client.Combat.Attack(Ann, 10);
                Assert.That(result.Ok, Is.True, result.ToString());
                seen = HealthOf(shard, Ann);
                order.Add("awaited at tick " + shard.Client.State.Tick);
            }

            Task running = AttackThenLook();

            // The frame of the tick that ran the command carries what it did, and no reply: that
            // waits until the shard's journal has the tick.
            shard.Tick(Hit(11, Ann, 90, 100));

            Assert.That(running.IsCompleted, Is.False, "no frame carries the reply to a durable command");
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(1));
            Assert.That(HealthOf(shard, Ann), Is.EqualTo(90), "the state shows what the command did before its reply");

            // The frames of later ticks go on arriving.
            shard.Tick(Hit(12, Ann, 85, 100));
            Assert.That(running.IsCompleted, Is.False);

            // The journal has tick 11: the reply, in a batch of its own.
            shard.Replies(FakeShard.Answer(1, tick: 11));

            Assert.That(running.IsCompletedSuccessfully, Is.True);
            Assert.That(seen, Is.EqualTo(85));
            Assert.That(order, Is.EqualTo(new[] { "frame 11", "frame 12", "done 1 Ok", "awaited at tick 12" }), "a batch is no frame");
            Assert.That(shard.Client.State.Tick, Is.EqualTo(12ul), "a batch is of no tick");
            Assert.That(shard.Client.State.Ready, Is.True);
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));

            // The next frame follows the last one, as if no batch had come between.
            shard.Tick(new Frame.TickFrame { Tick = 13 });
            Assert.That(order[order.Count - 1], Is.EqualTo("frame 13"));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public void ABatchAnswersEachCommandByItsNumber()
        {
            FakeShard shard = Live();
            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.CastShatter(Ann);
            Task<Result> third = shard.Client.Combat.Attack(new Entity(99, 1), 3);
            Task<Result> fourth = shard.Client.Combat.Attack(Bob, 4);
            shard.Tick(new Frame.TickFrame { Tick = 11 });
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(4));

            // Replies in the shard's order, one for a command nobody sent, one twice, and one with a
            // code this client does not know.
            shard.Replies(
                FakeShard.Answer(3, 11, Frame.ReplyCode.Rejected, "no such target"),
                FakeShard.Answer(77, 11),
                FakeShard.Answer(1, 11),
                FakeShard.Answer(1, 11, Frame.ReplyCode.Internal, "again"),
                FakeShard.Answer(2, 11, (Frame.ReplyCode)99, "from the future"));

            Assert.That(first.Result.Ok, Is.True);
            Assert.That(first.Result.Error, Is.Empty);
            Assert.That((int)second.Result.Code, Is.EqualTo(99));
            Assert.That(second.Result.Ok, Is.False);
            Assert.That(third.Result.Code, Is.EqualTo(ResultCode.Rejected));
            Assert.That(third.Result.Error, Is.EqualTo("no such target"));
            Assert.That(fourth.IsCompleted, Is.False);
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(1));

            // A batch with nothing in it for this session changes nothing.
            shard.Replies();
            shard.Replies(FakeShard.Answer(1, 11, Frame.ReplyCode.Rejected, "nobody waits for this"));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(1));
            Assert.That(first.Result.Ok, Is.True);

            // A reply the shard gives without running the command still comes in a frame, whatever
            // the command's type.
            var frame = new Frame.TickFrame { Tick = 12 };
            frame.Replies.Add(FakeShard.Reply(4, Frame.ReplyCode.Throttled, "slow down"));
            shard.Tick(frame);
            Assert.That(fourth.Result.Code, Is.EqualTo(ResultCode.Throttled));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));
        }

        // Where a tick frame breaks the protocol, a reply batch does: the session ends the same
        // way, and the command that waited fails instead of being answered.
        [TestCase("before the hello")]
        [TestCase("before the baseline")]
        [TestCase("between the parts of the first baseline")]
        [TestCase("between the parts of a later baseline")]
        public void AReplyBatchBeforeACompleteBaselineFaultsLikeATickFrameThere(string where)
        {
            (FakeShard Shard, Task<Result> Waiting) Arrive()
            {
                var shard = new FakeShard();
                Task<Result> waiting;

                if (where == "before the hello")
                {
                    // A command of the stream before, which waits for the next one.
                    shard = Live();
                    waiting = shard.Client.Combat.Attack(Ann, 1);
                    shard.End();
                    shard.Connect();
                    Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Connecting));
                }
                else
                {
                    // A command may be sent as soon as the shard said hello.
                    shard.Connect();
                    shard.Hello(token: "space-1");
                    waiting = shard.Client.Combat.Attack(Ann, 1);
                }

                if (where == "between the parts of the first baseline")
                {
                    shard.Baseline(10, true, FakeShard.Health((Ann, 100, 100)));
                }
                else if (where == "between the parts of a later baseline")
                {
                    shard.Baseline(10, false, FakeShard.Health((Ann, 100, 100)));
                    Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
                    shard.Baseline(20, true, FakeShard.Health((Ann, 100, 100)));
                }

                Assert.That(shard.Session.Status, Is.Not.EqualTo(SessionStatus.Live));
                Assert.That(waiting.IsCompleted, Is.False);
                return (shard, waiting);
            }

            (FakeShard Shard, Task<Result> Waiting) batch = Arrive();
            batch.Shard.Replies(FakeShard.Answer(1, tick: 11));

            // A batch with no reply in it is a batch all the same.
            (FakeShard Shard, Task<Result> Waiting) empty = Arrive();
            empty.Shard.Replies();

            (FakeShard Shard, Task<Result> Waiting) frame = Arrive();
            var tick = new Frame.TickFrame { Tick = 21 };
            tick.Replies.Add(FakeShard.Reply(1));
            frame.Shard.Tick(tick);

            var cases = new[] { (batch, "a reply batch"), (empty, "a reply batch"), (frame, "a tick frame") };
            foreach (((FakeShard shard, Task<Result> waiting), string what) in cases)
            {
                Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Faulted), what);
                Assert.That(shard.Session.FaultReason, Is.EqualTo("the shard sent " + what + " before a complete baseline"));
                Assert.That(shard.Transport.IsClosed, Is.True, what);
                Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Disconnected), what + " there answers nothing");
                Assert.That(shard.Session.PendingCommands, Is.EqualTo(0), what);
            }
        }

        // A shard does not wait for its journal before it sends a frame. One that is killed starts
        // again at the last tick the journal has, which can be below the last frame it sent.
        [Test]
        public void ARestartedShardMayComeBackAtALowerTickAndTheWaitingCommandsGoAgain()
        {
            FakeShard shard = Live();

            // A command that is not durable is answered in the frame of the tick that ran it.
            Task<Result> acknowledged = shard.Client.Combat.Attack(Bob, 10);
            Frame.TickFrame eleven = Hit(11, Bob, 40, 50);
            eleven.Replies.Add(FakeShard.Reply(1));
            shard.Tick(eleven);
            Assert.That(acknowledged.Result.Ok, Is.True);

            // A durable one: tick 12 ran it, and its frame shows what it did, without the reply.
            Task<Result> durable = shard.Client.Combat.Attack(Ann, 30);
            byte[] sent = shard.Transport.Sent[shard.Transport.Sent.Count - 1];
            shard.Tick(Hit(12, Ann, 70, 100));
            shard.Tick(new Frame.TickFrame { Tick = 13 });

            Assert.That(durable.IsCompleted, Is.False);
            Assert.That(shard.Client.State.Tick, Is.EqualTo(13ul));
            Assert.That((HealthOf(shard, Ann), HealthOf(shard, Bob)), Is.EqualTo((70, 40)));

            var order = new List<string>();
            shard.Session.StreamEpochChanged += () => order.Add("epoch");
            shard.Session.CommandResent += seq => order.Add("resend " + seq);
            shard.Session.CommandCompleted += (seq, result) => order.Add("done " + seq + " " + result.Code);
            shard.Session.BaselineApplied += () => order.Add("baseline " + shard.Client.State.Tick);
            shard.Session.FrameApplied += frame => order.Add("frame " + frame.Tick + " after " + frame.PreviousTick);

            // The shard is killed before its journal has tick 11, and starts again from it: a new
            // stream epoch, and the token the session held. The session's hello named that token,
            // so the command with no reply goes again, the very bytes. The one that was answered
            // does not.
            shard.Restart(remembers: true);

            Frame.ClientHello hello = shard.ClientHello();
            Assert.That(hello.ReconnectToken.ToStringUtf8(), Is.EqualTo("space-1"));
            Assert.That(shard.Session.StreamEpoch, Is.EqualTo(2ul));
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 2 }));
            Assert.That(shard.Transport.Sent[1], Is.EqualTo(sent));
            Assert.That(shard.Client.State.Ready, Is.False);
            Assert.That(shard.Client.State.Table<Health>().Count, Is.EqualTo(0));

            // The baseline is the state the journal kept, at tick 10: below tick 13, which the
            // session's state was of. The session takes it.
            shard.Baseline(10, false, FakeShard.Health((Ann, 100, 100), (Bob, 50, 50)));

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live), shard.Session.FaultReason);
            Assert.That(shard.Client.State.Ready, Is.True);
            Assert.That(shard.Client.State.Tick, Is.EqualTo(10ul));

            // The attack the session was told OK for is in no tick the shard still has: a lost
            // acknowledgement. Its outcome stays what the session was given.
            Assert.That(HealthOf(shard, Bob), Is.EqualTo(50));
            Assert.That(acknowledged.Result.Ok, Is.True);

            // Ticks 11 and 12 once more, of the new stream epoch: after the baseline, and not after
            // the state the session dropped. Tick 11 runs the durable command, for the first time
            // in the ticks the shard keeps.
            shard.Tick(Hit(11, Ann, 70, 100));
            shard.Tick(new Frame.TickFrame { Tick = 12 });

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live), shard.Session.FaultReason);
            Assert.That(durable.IsCompleted, Is.False);

            // The journal has tick 11, and the reply comes.
            shard.Replies(FakeShard.Answer(2, tick: 11));

            Assert.That(durable.Result.Ok, Is.True);
            Assert.That(
                order,
                Is.EqualTo(new[] { "epoch", "resend 2", "baseline 10", "frame 11 after 10", "frame 12 after 11", "done 2 Ok" }));
            Assert.That(shard.Client.State.Tick, Is.EqualTo(12ul));
            Assert.That((HealthOf(shard, Ann), HealthOf(shard, Bob)), Is.EqualTo((70, 50)));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));

            // The numbers go on.
            shard.Client.Combat.Attack(Ann, 1);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 2, 3 }));
        }

        // A handler may open a new stream, or close the session, where it hears of a command's
        // outcome. What is left of the batch is of a stream that is gone, and is dropped as the
        // rest of a tick frame is.
        [Test]
        public void AHandlerMayEndTheStreamInTheMiddleOfABatch()
        {
            FakeShard shard = Live();
            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            shard.Tick(new Frame.TickFrame { Tick = 11 });

            var next = new InMemoryTransport();
            InMemoryTransport old = shard.Transport;
            shard.Session.CommandCompleted += (seq, result) =>
            {
                if (seq == 1)
                {
                    shard.Session.Connect(next);
                }
            };
            shard.Replies(FakeShard.Answer(1, tick: 11), FakeShard.Answer(2, tick: 11));

            Assert.That(first.Result.Ok, Is.True);
            Assert.That(second.IsCompleted, Is.False, "the command waits for the stream the handler opened");
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Connecting));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(1));
            Assert.That(old.IsClosed, Is.True);
            Assert.That(next.Sent, Has.Count.EqualTo(1), "the hello of the new stream");

            var closing = Live();
            Task<Result> third = closing.Client.Combat.Attack(Ann, 1);
            Task<Result> fourth = closing.Client.Combat.Attack(Ann, 2);
            closing.Tick(new Frame.TickFrame { Tick = 11 });
            closing.Session.CommandCompleted += (seq, result) =>
            {
                if (seq == 1)
                {
                    closing.Session.Close();
                }
            };
            closing.Replies(FakeShard.Answer(1, tick: 11), FakeShard.Answer(2, tick: 11));

            Assert.That(third.Result.Ok, Is.True);
            Assert.That(fourth.Result.Code, Is.EqualTo(ResultCode.Closed));
            Assert.That(closing.Session.Status, Is.EqualTo(SessionStatus.Closed));
        }
    }
}
