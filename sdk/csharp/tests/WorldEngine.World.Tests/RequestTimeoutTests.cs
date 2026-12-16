using System;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.World.V2;

namespace WorldEngine.World.Tests
{
    public sealed class RequestTimeoutTests
    {
        [Test]
        public void AnOpenStreamMustDeliverACompleteBaseline()
        {
            int ms = 0;
            var s = new FakeShard(() => TimeSpan.FromMilliseconds(ms));
            s.Connect();
            ms = 14000;
            s.Hello();
            s.Baseline(5, true);
            Assert.That(s.Session.Status, Is.EqualTo(SessionStatus.Syncing));
            ms = 16000;
            s.Session.Poll();
            Assert.That(s.Session.MayReconnect, Is.True);
            Assert.That(s.Session.LastStreamEnd, Is.EqualTo(StreamEnd.TimedOut));
            Assert.That(s.Transport.IsClosed, Is.True);
        }

        [Test]
        public void LaterRepliesCannotHideAStalledCommand()
        {
            int ms = 0;
            var s = new FakeShard(() => TimeSpan.FromMilliseconds(ms));
            s.GoLive(1);
            ms = 90000;
            s.Session.Poll();
            Assert.That(s.Session.Status, Is.EqualTo(SessionStatus.Live), "idle sessions don't time out");
            var action = s.Client.Combat.Attack(new Entity(1, 1), 3);
            ms += 14000;
            var other = s.Client.Combat.Attack(new Entity(1, 1), 1);
            s.Tick(new Frame.TickFrame { Tick = 2, Replies = { FakeShard.Reply(2) } });
            Assert.That(other.IsCompleted, Is.True);
            ms += 2000;
            s.Session.Poll();
            Assert.That(s.Session.MayReconnect, Is.True);
            Assert.That(action.IsCompleted, Is.False);
            s.Connect();
            s.Hello();
            s.Baseline(3, false);
            Assert.That(s.CommandSeqs(), Is.EqualTo(new[] { 1UL }));
            ms += 2000;
            s.Tick(new Frame.TickFrame { Tick = 4, Replies = { FakeShard.Reply(1) } });
            Assert.That(action.IsCompletedSuccessfully && action.Result.Ok, Is.True);
            Assert.That(s.Session.PendingCommands, Is.Zero);
        }

        [Test]
        public void AReplyWaitingBehindThePollBudgetWinsOverTheTimer()
        {
            int ms = 0;
            var s = new FakeShard(() => TimeSpan.FromMilliseconds(ms));
            s.Session.RequestTimeout = TimeSpan.FromMilliseconds(100);
            s.Session.InboundBudget = new InboundBudget(1024, TimeSpan.FromSeconds(5), 1);
            s.GoLive(1);
            var command = s.Client.Combat.Attack(new Entity(1, 1), 1);
            ms = 60;
            s.TickUnpolled(new Frame.TickFrame { Tick = 2 });
            s.TickUnpolled(new Frame.TickFrame { Tick = 3, Replies = { FakeShard.Reply(1) } });
            ms = 200;
            Assert.That(s.Session.Poll(), Is.EqualTo(1));
            Assert.That(command.IsCompleted, Is.False);
            Assert.That(s.Session.Poll(), Is.EqualTo(1));
            Assert.That(command.IsCompletedSuccessfully && command.Result.Ok, Is.True);
            Assert.That(s.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public void ExpiredInputIsNotRetriedAndTimeoutCanBeDisabled()
        {
            int ms = 0;
            var s = new FakeShard(() => TimeSpan.FromMilliseconds(ms));
            Assert.Throws<ArgumentOutOfRangeException>(() => s.Session.RequestTimeout = TimeSpan.FromSeconds(-1));
            s.Session.RequestTimeout = TimeSpan.Zero;
            s.GoLive(1);
            var input = s.Session.Send(CombatSchema.Attack, new Attack(new Entity(1, 1), 1), retryOnReconnect: false);
            ms = 90000;
            s.Session.Poll();
            Assert.That(s.Session.Status, Is.EqualTo(SessionStatus.Live));
            s.Session.RequestTimeout = TimeSpan.FromSeconds(1);
            s.Session.Poll();
            Assert.That(input.IsCompletedSuccessfully && input.Result.Code == ResultCode.Disconnected, Is.True);
            s.GoLive(2);
            Assert.That(s.CommandSeqs(), Is.Empty);
        }
    }
}
