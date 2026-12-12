using System;
using System.Collections.Generic;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.Cardinal.V2;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// What becomes of a command across streams, as the API shows it to a game: the reconnect token,
    /// the commands that go again, the ones that fail, and the window that keeps a session's
    /// numbers within the shard's memory. The corpus scenarios "shatter-reconnect" and
    /// "shatter-window" hold the same rules byte for byte.
    /// </summary>
    public class ReconnectTests
    {
        private static readonly Entity Ann = new Entity(1, 1);

        [SetUp]
        public void NoSynchronizationContext()
        {
            SynchronizationContext.SetSynchronizationContext(null);
        }

        private static FakeShard Live(string token)
        {
            var shard = new FakeShard();
            shard.Connect();
            shard.Hello(token: token);
            shard.Baseline(10, false, FakeShard.Health((Ann, 100, 100)));
            return shard;
        }

        [Test]
        public void TheHelloCarriesTheTokenTheSessionHolds()
        {
            var shard = new FakeShard();
            shard.Connect();

            // A session that has just started has none, and says so with the field, empty: a hello
            // without the field is that of a client from before the token.
            Frame.ClientHello first = shard.ClientHello();
            Assert.That(first.HasReconnectToken, Is.True);
            Assert.That(first.ReconnectToken.IsEmpty, Is.True);
            Assert.That(shard.Session.ReconnectToken.IsEmpty, Is.True);

            shard.Hello(streamEpoch: 7, token: "space-1");
            Assert.That(shard.Session.ReconnectToken.ToArray(), Is.EqualTo("space-1"u8.ToArray()));

            shard.End();
            shard.Connect();
            Frame.ClientHello second = shard.ClientHello();
            Assert.That(second.StreamEpoch, Is.EqualTo(7ul));
            Assert.That(second.ReconnectToken.ToStringUtf8(), Is.EqualTo("space-1"));
        }

        [Test]
        public void ACommandWaitsAcrossStreamsAndGoesAgainUnderItsNumber()
        {
            FakeShard shard = Live("space-1");
            var resent = new List<ulong>();
            int spaces = 0;
            shard.Session.CommandResent += seq => resent.Add(seq);
            shard.Session.SequenceSpaceChanged += () => spaces++;

            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.CastShatter(Ann);
            Task<Result> third = shard.Client.Combat.Attack(Ann, 3);
            byte[][] sent = { shard.Transport.Sent[1], shard.Transport.Sent[2], shard.Transport.Sent[3] };

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Replies.Add(FakeShard.Reply(2));
            shard.Tick(frame);
            Assert.That(second.Result.Ok, Is.True);

            shard.End();
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Disconnected));
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(StreamEnd.Closed));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(2));
            Assert.That(first.IsCompleted || third.IsCompleted, Is.False);

            // The same token: the shard still knows the numbers, and the two commands go again, the
            // very bytes, oldest first.
            shard.Connect();
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(StreamEnd.None));
            Assert.That(shard.Transport.Sent, Has.Count.EqualTo(1), "nothing goes again before the shard's hello");
            shard.Hello(token: "space-1");

            Assert.That(resent, Is.EqualTo(new ulong[] { 1, 3 }));
            Assert.That(shard.Transport.Sent, Has.Count.EqualTo(3));
            Assert.That(shard.Transport.Sent[1], Is.EqualTo(sent[0]));
            Assert.That(shard.Transport.Sent[2], Is.EqualTo(sent[2]));
            Assert.That(spaces, Is.EqualTo(0));

            shard.Baseline(20, false, FakeShard.Health((Ann, 90, 100)));

            // Each gets its own outcome, by its number; a reply that comes again answers nothing.
            var answers = new Frame.TickFrame { Tick = 21 };
            answers.Replies.Add(FakeShard.Reply(2, Frame.ReplyCode.Internal, "again"));
            answers.Replies.Add(FakeShard.Reply(3, Frame.ReplyCode.Rejected, "no such target"));
            answers.Replies.Add(FakeShard.Reply(1));
            shard.Tick(answers);

            Assert.That(first.Result.Ok, Is.True);
            Assert.That(second.Result.Ok, Is.True);
            Assert.That(third.Result.Code, Is.EqualTo(ResultCode.Rejected));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));

            // The numbers go on.
            shard.Client.Combat.Attack(Ann, 4);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 3, 4 }));
        }

        [Test]
        public void AnotherTokenFailsTheWaitingCommandsAndKeepsTheState()
        {
            FakeShard shard = Live("space-1");
            var order = new List<string>();
            shard.Session.SequenceSpaceChanged += () => order.Add("space");
            shard.Session.CommandCompleted += (seq, result) => order.Add("done " + seq + " " + result.Code);
            shard.Session.StatusChanged += status => order.Add(status.ToString());
            shard.Session.StreamEpochChanged += () => order.Add("epoch");

            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            shard.End();
            shard.Connect();
            order.Clear();

            // The shard forgot the client, or another instance of its identity took its place.
            shard.Hello(token: "space-2");

            Assert.That(first.Result.Code, Is.EqualTo(ResultCode.SequenceLost));
            Assert.That(second.Result.Code, Is.EqualTo(ResultCode.SequenceLost));
            Assert.That(first.Result.Ok, Is.False);
            Assert.That(order, Is.EqualTo(new[] { "done 1 SequenceLost", "done 2 SequenceLost", "space", "Syncing" }));
            Assert.That(shard.CommandSeqs(), Is.Empty, "a command whose number is lost is not sent again");

            // The state is of the same history: it stays until the baseline replaces it.
            Assert.That(shard.Client.State.TryGet(Ann, out Health health) && health.Current == 100, Is.True);

            shard.Baseline(20, false, FakeShard.Health((Ann, 90, 100)));
            shard.Client.Combat.Attack(Ann, 3);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }), "the numbers start again");

            // A shard from before the token sends none, on this stream and on the next: no token
            // twice is one sequence space.
            var old = new FakeShard();
            old.GoLive(10, (Ann, 1, 1));
            Task<Result> waiting = old.Client.Combat.Attack(Ann, 1);
            old.End();
            old.Connect();
            old.Hello();
            Assert.That(waiting.IsCompleted, Is.False);
            Assert.That(old.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }));
        }

        [Test]
        public void ASupersededSessionFailsItsCommandsAndDoesNotComeBackByItself()
        {
            FakeShard shard = Live("space-1");
            Task<Result> waiting = shard.Client.Combat.Attack(Ann, 1);

            // The shard ends the stream for a newer session of the same identity.
            shard.End(StreamEnd.Superseded);

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Superseded));
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(StreamEnd.Superseded));
            Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Superseded));
            Assert.That(waiting.Result.Error, Is.Not.Empty);
            Assert.That(shard.Client.Combat.Attack(Ann, 1).Result.Code, Is.EqualTo(ResultCode.NotConnected));
            Assert.That(shard.Client.State.TryGet<Health>(Ann, out _), Is.True, "the state is kept");

            // The application may connect it again, when its user asks.
            shard.Connect();
            Assert.That(shard.ClientHello().ReconnectToken.ToStringUtf8(), Is.EqualTo("space-1"));
            shard.Hello(token: "space-3");
            shard.Baseline(30, false, FakeShard.Health((Ann, 5, 5)));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            shard.Client.Combat.Attack(Ann, 1);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }));

            // Every other end leaves the commands waiting and says why, as far as the transport knows.
            foreach (StreamEnd reason in new[] { StreamEnd.Closed, StreamEnd.Unavailable, StreamEnd.Failed })
            {
                FakeShard other = Live("space-1");
                Task<Result> kept = other.Client.Combat.Attack(Ann, 1);
                other.End(reason);

                Assert.That(other.Session.Status, Is.EqualTo(SessionStatus.Disconnected), reason.ToString());
                Assert.That(other.Session.LastStreamEnd, Is.EqualTo(reason));
                Assert.That(kept.IsCompleted, Is.False, reason.ToString());
            }
        }

        [Test]
        public void TheSessionHoldsACommandBackOutsideTheWindow()
        {
            FakeShard shard = Live("space-1");
            var tasks = new List<Task<Result>>();
            for (int i = 0; i < ShardSession.Window; i++)
            {
                tasks.Add(shard.Client.Combat.Attack(Ann, i));
            }

            Assert.That(shard.CommandSeqs(), Has.Count.EqualTo(ShardSession.Window));
            Assert.That(tasks.TrueForAll(task => !task.IsCompleted), Is.True);

            // Number 129 would be 128 above the oldest one without a reply: the shard might no longer
            // know number 1 by the time it must be sent again.
            Task<Result> held = shard.Client.Combat.Attack(Ann, 1000);
            Assert.That(held.IsCompleted, Is.True);
            Assert.That(held.Result.Code, Is.EqualTo(ResultCode.Backlog));
            Assert.That(held.Result.Ok, Is.False);
            Assert.That(held.Result.Error, Is.Not.Empty);
            Assert.That(shard.CommandSeqs(), Has.Count.EqualTo(ShardSession.Window), "nothing was sent");
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(ShardSession.Window));

            // Answers to later commands do not help: the oldest still waits.
            var later = new Frame.TickFrame { Tick = 11 };
            later.Replies.Add(FakeShard.Reply(2));
            later.Replies.Add(FakeShard.Reply(128));
            shard.Tick(later);
            Assert.That(shard.Client.Combat.Attack(Ann, 1000).Result.Code, Is.EqualTo(ResultCode.Backlog));

            // The answer to the oldest does, as far as the next one that waits: number 3.
            var oldest = new Frame.TickFrame { Tick = 12 };
            oldest.Replies.Add(FakeShard.Reply(1));
            shard.Tick(oldest);

            Task<Result> next = shard.Client.Combat.Attack(Ann, 1000);
            Task<Result> after = shard.Client.Combat.Attack(Ann, 1001);
            Assert.That(next.IsCompleted || after.IsCompleted, Is.False);
            List<ulong> seqs = shard.CommandSeqs();
            Assert.That(seqs[seqs.Count - 2], Is.EqualTo(129ul), "the number the held command would have had was not spent");
            Assert.That(seqs[seqs.Count - 1], Is.EqualTo(130ul));
            Assert.That(shard.Client.Combat.Attack(Ann, 1002).Result.Code, Is.EqualTo(ResultCode.Backlog), "131 is 128 above 3");
        }

        [Test]
        public void TheApplicationMayGiveUpWhatWaits()
        {
            FakeShard shard = Live("space-1");
            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            shard.End();

            shard.Session.AbandonPending();

            Assert.That(first.Result.Code, Is.EqualTo(ResultCode.Disconnected));
            Assert.That(second.Result.Code, Is.EqualTo(ResultCode.Disconnected));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));

            // Nothing goes again, and the numbers go on: the shard may have run the two.
            shard.Connect();
            shard.Hello(token: "space-1");
            Assert.That(shard.CommandSeqs(), Is.Empty);
            shard.Client.Combat.Attack(Ann, 3);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 3 }));
        }

        // A handler that sends as soon as the session can send does not get ahead of the commands
        // that go again: they are out before the session says it can.
        [Test]
        public void TheWaitingCommandsGoBeforeAnyNewOne()
        {
            FakeShard shard = Live("space-1");
            shard.Client.Combat.Attack(Ann, 1);
            shard.Client.Combat.Attack(Ann, 2);
            shard.End();

            Task<Result>? eager = null;
            shard.Session.CommandResent += seq =>
                Assert.That(shard.Client.Combat.Attack(Ann, 9).Result.Code, Is.EqualTo(ResultCode.NotConnected));
            shard.Session.StatusChanged += status =>
            {
                if (status == SessionStatus.Syncing)
                {
                    eager = shard.Client.Combat.Attack(Ann, 3);
                }
            };

            shard.Connect();
            shard.Hello(token: "space-1");

            Assert.That(eager, Is.Not.Null);
            Assert.That(eager!.IsCompleted, Is.False);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 2, 3 }));
        }

        // A handler may end the session while its commands are going again: the rest stay unsent.
        [Test]
        public void AHandlerMayCloseTheSessionWhileCommandsGoAgain()
        {
            FakeShard shard = Live("space-1");
            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            shard.End();

            shard.Session.CommandResent += seq => shard.Session.Close();
            shard.Connect();
            InMemoryTransport stream = shard.Transport;
            shard.Hello(token: "space-1");

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That(stream.Sent, Has.Count.EqualTo(2), "the hello and the first command");
            Assert.That(first.Result.Code, Is.EqualTo(ResultCode.Closed));
            Assert.That(second.Result.Code, Is.EqualTo(ResultCode.Closed));
        }

        [Test]
        public void TheShardsNewReplyCodesAreFailures()
        {
            FakeShard shard = Live("space-1");
            Task<Result> throttled = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> expired = shard.Client.Combat.Attack(Ann, 2);

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Replies.Add(FakeShard.Reply(1, Frame.ReplyCode.Throttled, "slow down"));
            frame.Replies.Add(FakeShard.Reply(2, Frame.ReplyCode.Expired));
            shard.Tick(frame);

            Assert.That(throttled.Result.Code, Is.EqualTo(ResultCode.Throttled));
            Assert.That((int)throttled.Result.Code, Is.EqualTo(8));
            Assert.That(throttled.Result.Error, Is.EqualTo("slow down"));
            Assert.That(expired.Result.Code, Is.EqualTo(ResultCode.Expired));
            Assert.That((int)expired.Result.Code, Is.EqualTo(9));
            Assert.That(expired.Result.Error, Is.EqualTo("expired"));
            Assert.That(expired.Result.Ok, Is.False);
        }

        [Test]
        public void ABaselineIsOfOneTickAndARowKeyHasAGeneration()
        {
            var parts = new FakeShard();
            parts.Connect();
            parts.Hello();
            parts.Baseline(10, true, FakeShard.Health((Ann, 1, 1)));
            parts.Baseline(11, false, FakeShard.Health((new Entity(2, 1), 2, 2)));

            Assert.That(parts.Session.Status, Is.EqualTo(SessionStatus.Faulted));
            Assert.That(parts.Session.FaultReason, Does.Contain("one tick"));

            var zero = new FakeShard();
            zero.GoLive(10, (Ann, 1, 1));
            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Upserts.Add(FakeShard.Health((new Entity(3, 0), 1, 1)));
            zero.Tick(frame);

            Assert.That(zero.Session.Status, Is.EqualTo(SessionStatus.Faulted));
            Assert.That(zero.Session.FaultReason, Does.Contain("generation 0"));

            // A delete with generation 0 names no row the client can hold, and is ignored.
            var gone = new FakeShard();
            gone.GoLive(10, (Ann, 1, 1));
            var delete = new Frame.TickFrame { Tick = 11 };
            delete.Deletes.Add(FakeShard.DeleteHealth(new Entity(Ann.Index, 0)));
            gone.Tick(delete);

            Assert.That(gone.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(gone.Client.State.TryGet<Health>(Ann, out _), Is.True);
        }
    }
}
