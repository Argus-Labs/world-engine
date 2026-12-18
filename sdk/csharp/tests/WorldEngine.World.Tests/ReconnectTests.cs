using System;
using System.Collections.Generic;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.World.V3;

namespace WorldEngine.World.Tests
{
    /// <summary>
    /// What becomes of a command across streams, as the API shows it to a game: the reconnect token,
    /// the commands that go again, the ones that fail, a shard that started again, and the window
    /// that keeps a session's numbers within the shard's memory. The corpus scenarios
    /// "shatter-reconnect", "shatter-restart" and "shatter-window" hold the same rules byte for
    /// byte.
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

        [TestCase(true)]
        [TestCase(false)]
        public void ReconnectingDropsTransientInputsButPreservesOrdinaryActions(bool pollDisconnect)
        {
            FakeShard shard = Live("same");
            var input = shard.Session.Send(CombatSchema.Attack, new Attack(Ann, 3), retryOnReconnect: false);
            var ordinary = shard.Client.Combat.CastShatter(Ann);
            byte[] original = shard.Transport.Sent[2];
            if (pollDisconnect)
            {
                shard.End(StreamEnd.Unavailable);
                Assert.That(input.IsCompleted, Is.True);
            }
            shard.Connect();
            shard.Hello(token: "same");
            Assert.That(input.IsCompleted, Is.True);
            Assert.That(input.Result.Code, Is.EqualTo(ResultCode.Disconnected));
            Assert.That(shard.Transport.Sent, Has.Count.EqualTo(2));
            Assert.That(shard.Transport.Sent[1], Is.EqualTo(original));
            Assert.That(ordinary.IsCompleted, Is.False);
            shard.Baseline(11, false);
            shard.Tick(new Frame.TickFrame { Tick = 12, Replies = { FakeShard.Reply(2) } });
            Assert.That(ordinary.Result.Ok, Is.True);
            Assert.That(shard.Session.PendingCommands, Is.Zero);
        }

        [Test]
        public void RetryNumbersCountUnansweredHellosAndResetOnlyOnANewToken()
        {
            FakeShard shard = Live("space-1");
            Assert.That(shard.ClientHello().ReconnectAttempt, Is.Zero);
            shard.End();
            shard.Connect();
            Assert.That(shard.ClientHello().ReconnectAttempt, Is.EqualTo(1ul));
            shard.End();
            shard.Connect();
            Assert.That(shard.ClientHello().ReconnectAttempt, Is.EqualTo(2ul));
            shard.Hello(streamEpoch: 9, token: "space-1");
            shard.End();
            shard.Connect();
            Assert.That(shard.ClientHello().ReconnectAttempt, Is.EqualTo(3ul));
            shard.Hello(streamEpoch: 9, token: "space-2");
            shard.End();
            shard.Connect();
            Assert.That(shard.ClientHello().ReconnectAttempt, Is.EqualTo(1ul));
        }

        [Test]
        public void TheHelloCarriesTheTokenTheSessionHolds()
        {
            var shard = new FakeShard();
            shard.Connect();

            // A session that has just started has none, and names none.
            Frame.ClientHello first = shard.ClientHello();
            Assert.That(first.ReconnectToken.IsEmpty, Is.True);
            Assert.That(shard.Session.ReconnectToken.IsEmpty, Is.True);

            shard.Hello(streamEpoch: 7, token: "space-1");
            Assert.That(shard.Session.ReconnectToken.ToArray(), Is.EqualTo("space-1"u8.ToArray()));

            shard.End();
            shard.Connect();
            Frame.ClientHello second = shard.ClientHello();
            Assert.That(second.StreamEpoch, Is.EqualTo(7ul));
            Assert.That(second.ReconnectToken.ToStringUtf8(), Is.EqualTo("space-1"));

            // The token is opaque: the session holds and sends back whatever the shard named,
            // of any length.
            byte[] odd = { 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 255, 254, 253, 252, 251 };
            shard.Send(new Frame.ServerMessage
            {
                Hello = new Frame.ServerHello
                {
                    ProtocolEpoch = CombatSchema.ProtocolEpoch,
                    StreamEpoch = 7,
                    Status = Frame.HelloStatus.Ok,
                    ReconnectToken = Google.Protobuf.ByteString.CopyFrom(odd),
                },
            });
            Assert.That(shard.Session.ReconnectToken.ToArray(), Is.EqualTo(odd));

            shard.End();
            shard.Connect();
            Assert.That(shard.ClientHello().ReconnectToken.ToByteArray(), Is.EqualTo(odd));
        }

        [Test]
        public void ARestartedShardThatKeptTheSequenceSpaceGetsTheWaitingCommandsAgain()
        {
            FakeShard shard = Live("space-1");
            var order = new List<string>();
            var seen = new List<int>();
            shard.Session.SequenceSpaceChanged += () => order.Add("space");
            shard.Session.StreamEpochChanged += () => order.Add("epoch " + shard.Client.State.Table<Health>().Count + " rows");
            shard.Session.CommandResent += seq => order.Add("resend " + seq);
            shard.Session.CommandCompleted += (seq, result) => order.Add("done " + seq + " " + result.Code);
            shard.Session.StatusChanged += status => order.Add(status.ToString());
            shard.Client.State.Watch<Health>(Ann, hp => seen.Add(hp.Current));

            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.CastShatter(Ann);
            Task<Result> third = shard.Client.Combat.Attack(Ann, 3);
            byte[][] sent = { shard.Transport.Sent[1], shard.Transport.Sent[2], shard.Transport.Sent[3] };

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Replies.Add(FakeShard.Reply(2));
            shard.Tick(frame);
            Assert.That(second.Result.Ok, Is.True);

            // The shard stops. The two commands without a reply wait, and the state stays.
            shard.End(StreamEnd.Unavailable);
            Assert.That(shard.Session.MayReconnect, Is.True);
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(2));

            shard.Connect();
            Frame.ClientHello hello = shard.ClientHello();
            Assert.That(hello.StreamEpoch, Is.EqualTo(1ul));
            Assert.That(hello.ReconnectToken.ToStringUtf8(), Is.EqualTo("space-1"));
            Assert.That(shard.Transport.Sent, Has.Count.EqualTo(1), "nothing goes again before the shard's hello");
            order.Clear();

            // It started again, and its snapshot kept the session's sequence space: a new stream
            // epoch and the token the session held. The state is dropped, as on every new stream
            // epoch, and the commands go again, the very bytes, oldest first. None fails.
            shard.HelloAfterRestart(remembers: true);

            Assert.That(order, Is.EqualTo(new[] { "epoch 0 rows", "resend 1", "resend 3", "Syncing" }));
            Assert.That(shard.Session.StreamEpoch, Is.EqualTo(2ul));
            Assert.That(shard.Session.ReconnectToken.ToArray(), Is.EqualTo("space-1"u8.ToArray()));
            Assert.That(shard.Transport.Sent, Has.Count.EqualTo(3));
            Assert.That(shard.Transport.Sent[1], Is.EqualTo(sent[0]));
            Assert.That(shard.Transport.Sent[2], Is.EqualTo(sent[2]));
            Assert.That(first.IsCompleted || third.IsCompleted, Is.False);
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(2));
            Assert.That(shard.Client.State.Ready, Is.False);
            Assert.That(shard.Client.State.Tick, Is.EqualTo(0ul));

            // The baseline is what the snapshot kept. The shard answers the command it ran from
            // memory and runs the other: each has one outcome, by its number.
            shard.Baseline(20, false, FakeShard.Health((Ann, 99, 100)));
            var answers = new Frame.TickFrame { Tick = 21 };
            answers.Replies.Add(FakeShard.Reply(3, Frame.ReplyCode.Internal));
            answers.Replies.Add(FakeShard.Reply(1));
            answers.Replies.Add(FakeShard.Reply(2, Frame.ReplyCode.Rejected, "a reply nobody waits for"));
            shard.Tick(answers);

            Assert.That(first.Result.Ok, Is.True);
            Assert.That(second.Result.Ok, Is.True);
            Assert.That(third.Result.Code, Is.EqualTo(ResultCode.Internal));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));
            Assert.That(seen, Is.EqualTo(new[] { 100 }), "the watch ended with the stream epoch");

            // The numbers go on.
            shard.Client.Combat.Attack(Ann, 4);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 3, 4 }));

            // It starts again while nothing waits: nothing is sent again, and the numbers still go on.
            shard.Tick(Answer(22, 4));
            order.Clear();
            shard.Restart(remembers: true);

            Assert.That(order, Is.EqualTo(new[] { "Disconnected", "Connecting", "epoch 0 rows", "Syncing" }));
            Assert.That(shard.Session.StreamEpoch, Is.EqualTo(3ul));
            Assert.That(shard.CommandSeqs(), Is.Empty);
            shard.Client.Combat.Attack(Ann, 5);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 5 }));
        }

        // Without the session's sequence space a restarted shard cannot say what became of a
        // command: another token, and no token at all, fail what waits and start the numbers over.
        [TestCase("space-1", true)]
        [TestCase("", false)]
        public void ARestartedShardThatLostTheSequenceSpaceFailsTheWaitingCommands(string token, bool another)
        {
            FakeShard shard = Live(token);
            var order = new List<string>();
            shard.Session.SequenceSpaceChanged += () => order.Add("space");
            shard.Session.StreamEpochChanged += () => order.Add("epoch");
            shard.Session.CommandResent += seq => order.Add("resend " + seq);
            shard.Session.CommandCompleted += (seq, result) => order.Add("done " + seq + " " + result.Code);
            shard.Session.StatusChanged += status => order.Add(status.ToString());

            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            shard.End(StreamEnd.Unavailable);
            shard.Connect();
            order.Clear();

            // A shard from before the token names none, before its restart or after: the same
            // token, and no sequence space, because a token with no bytes names none.
            shard.HelloAfterRestart(remembers: false);
            Assert.That(shard.Token != token, Is.EqualTo(another));

            Assert.That(order, Is.EqualTo(new[] { "done 1 StreamEpochChanged", "done 2 StreamEpochChanged", "epoch", "Syncing" }));
            Assert.That(first.Result.Code, Is.EqualTo(ResultCode.StreamEpochChanged));
            Assert.That(second.Result.Code, Is.EqualTo(ResultCode.StreamEpochChanged));
            Assert.That(first.Result.Error, Is.Not.Empty);
            Assert.That(shard.CommandSeqs(), Is.Empty, "a command whose number is lost is not sent again");
            Assert.That(shard.Client.State.Table<Health>().Count, Is.EqualTo(0));
            Assert.That(shard.Client.State.Ready, Is.False);
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));

            shard.Baseline(3, false, FakeShard.Health((Ann, 5, 5)));
            shard.Client.Combat.Attack(Ann, 3);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }), "the numbers start again");
        }

        // The window is counted in numbers, and the numbers go on across a restart that kept the
        // sequence space: a command that waited before it still holds the others back.
        [Test]
        public void TheWindowHoldsAcrossARestartThatKeptTheSequenceSpace()
        {
            FakeShard shard = Live("space-1");
            for (int i = 0; i < ShardSession.Window; i++)
            {
                shard.Client.Combat.Attack(Ann, i);
            }

            var replies = new Frame.TickFrame { Tick = 11 };
            for (ulong seq = 2; seq <= ShardSession.Window; seq++)
            {
                replies.Replies.Add(FakeShard.Reply(seq));
            }

            shard.Tick(replies);
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(1));

            shard.Restart(remembers: true);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }), "number 1 goes again");
            Assert.That(shard.Client.Combat.Attack(Ann, 1000).Result.Code, Is.EqualTo(ResultCode.Backlog), "129 is 128 above 1");

            shard.Baseline(20, false, FakeShard.Health((Ann, 100, 100)));
            shard.Tick(Answer(21, 1));
            Task<Result> next = shard.Client.Combat.Attack(Ann, 1000);
            Assert.That(next.IsCompleted, Is.False);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 129 }));
        }

        /// <summary>A tick frame that answers one command with OK.</summary>
        private static Frame.TickFrame Answer(ulong tick, ulong seq)
        {
            var frame = new Frame.TickFrame { Tick = tick };
            frame.Replies.Add(FakeShard.Reply(seq));
            return frame;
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
        // that go again: they are out before the session says it can. It is so on a new stream of
        // the same stream epoch (1) and on the first stream of a shard that started again (2).
        [TestCase(1ul)]
        [TestCase(2ul)]
        public void TheWaitingCommandsGoBeforeAnyNewOne(ulong streamEpoch)
        {
            FakeShard shard = Live("space-1");
            shard.Client.Combat.Attack(Ann, 1);
            shard.Client.Combat.Attack(Ann, 2);
            shard.End();

            Task<Result>? eager = null;
            int early = 0;
            shard.Session.StreamEpochChanged += () =>
            {
                early++;
                Assert.That(shard.Client.Combat.Attack(Ann, 8).Result.Code, Is.EqualTo(ResultCode.NotConnected));
            };
            shard.Session.CommandResent += seq =>
            {
                early++;
                Assert.That(shard.Client.Combat.Attack(Ann, 9).Result.Code, Is.EqualTo(ResultCode.NotConnected));
            };
            shard.Session.StatusChanged += status =>
            {
                if (status == SessionStatus.Syncing)
                {
                    eager = shard.Client.Combat.Attack(Ann, 3);
                }
            };

            shard.Connect();
            shard.Hello(streamEpoch: streamEpoch, token: "space-1");

            Assert.That(early, Is.EqualTo(streamEpoch == 1 ? 2 : 3), "the handlers that tried to send too early");
            Assert.That(eager, Is.Not.Null);
            Assert.That(eager!.IsCompleted, Is.False);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 2, 3 }));
        }

        // A handler may end the session while its commands are going again: the rest stay unsent.
        [TestCase(1ul)]
        [TestCase(2ul)]
        public void AHandlerMayCloseTheSessionWhileCommandsGoAgain(ulong streamEpoch)
        {
            FakeShard shard = Live("space-1");
            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.Attack(Ann, 2);
            shard.End();

            shard.Session.CommandResent += seq => shard.Session.Close();
            shard.Connect();
            InMemoryTransport stream = shard.Transport;
            shard.Hello(streamEpoch: streamEpoch, token: "space-1");

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That(stream.Sent, Has.Count.EqualTo(2), "the hello and the first command");
            Assert.That(first.Result.Code, Is.EqualTo(ResultCode.Closed));
            Assert.That(second.Result.Code, Is.EqualTo(ResultCode.Closed));
        }

        // A handler may end the session when it hears of the shard's restart, before the commands
        // go again: none is sent, and each fails as the application's own doing.
        [Test]
        public void AHandlerMayCloseTheSessionWhenTheShardStartedAgain()
        {
            FakeShard shard = Live("space-1");
            Task<Result> waiting = shard.Client.Combat.Attack(Ann, 1);
            int resent = 0;
            shard.Session.CommandResent += seq => resent++;
            shard.Session.StreamEpochChanged += () => shard.Session.Close();

            shard.Restart(remembers: true);

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Closed));
            Assert.That(resent, Is.EqualTo(0));
            Assert.That(shard.CommandSeqs(), Is.Empty);
            Assert.That(shard.Client.State.Table<Health>().Count, Is.EqualTo(0), "the state of the old stream epoch is gone all the same");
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
