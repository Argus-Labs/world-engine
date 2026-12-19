using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;
using Shard.Combat;

namespace WorldEngine.World.Tests.Live
{
    /// <summary>
    /// The client against a real shard: the generated ShatterMark client, a
    /// <see cref="ShardSession"/> and a <see cref="Grpc.GrpcTransport"/> on one side, and on the
    /// other the host of world/server serving the same module, with its snapshot, its tick
    /// loop and its session service. Every test runs once per <see cref="Carrier"/>.
    /// </summary>
    /// <remarks>
    /// The tests need the Go toolchain, to build the host, and nothing else: no service, no fixed
    /// port. Run them alone with <c>dotnet test --filter TestCategory=Live</c>.
    /// </remarks>
    [TestFixture(Carrier.Http2Open)]
    [TestFixture(Carrier.Http2SubscribeAndSend)]
    [TestFixture(Carrier.GrpcWebSubscribeAndSend)]
    [Category("Live")]
    [NonParallelizable]
    public class LiveSessionTests
    {
        private readonly Carrier _carrier;
        private readonly List<LiveClient> _clients = new List<LiveClient>();
        private LiveHost _host = null!;

        public LiveSessionTests(Carrier carrier)
        {
            _carrier = carrier;
        }

        [SetUp]
        public void StartAShard()
        {
            // A continuation of an awaited command then runs where the reply is applied: inside Poll.
            SynchronizationContext.SetSynchronizationContext(null);
            _host = LiveHost.Start();
        }

        [TearDown]
        public void StopTheShard()
        {
            foreach (LiveClient client in _clients)
            {
                client.Dispose();
            }

            _clients.Clear();
            _host.Dispose();
        }

        private LiveClient Client(string identity)
        {
            var client = new LiveClient(_carrier, identity);
            _clients.Add(client);
            return client;
        }

        private static int HealthOf(LiveClient client, Entity entity)
        {
            Assert.That(client.Shard.State.TryGet(entity, out Health health), Is.True, "no Health row for " + entity);
            return health.Current;
        }

        /// <summary>Waits until the shard's state, as a Go mirror of another player sees it, holds the text.</summary>
        private void WaitForTheShardToHold(string text)
        {
            var clock = Stopwatch.StartNew();
            string state;
            do
            {
                state = _host.Mirror("referee").State;
                if (state.Contains(text, StringComparison.Ordinal))
                {
                    return;
                }

                Thread.Sleep(10);
            }
            while (clock.Elapsed < LiveClient.Patience);

            Assert.Fail("the shard never held " + text + ": " + state);
        }

        [Test]
        public void ItConnectsAndReceivesTheBaselineAndAFrameForEveryTick()
        {
            LiveClient alice = Client("alice");
            var statuses = new List<SessionStatus>();
            alice.Session.StatusChanged += statuses.Add;

            alice.GoLive(_host.Address);

            Assert.That(statuses, Is.EqualTo(new[] { SessionStatus.Connecting, SessionStatus.Syncing, SessionStatus.Live }));
            Assert.That(alice.Session.StreamEpoch, Is.EqualTo(_host.StreamEpoch));
            Assert.That(alice.Session.TickRate, Is.EqualTo(50u));
            Assert.That(alice.Session.ServerProtocolEpoch, Is.EqualTo(CombatSchema.ProtocolEpoch));
            Assert.That(alice.Session.SchemaMatches, Is.True);
            Assert.That(alice.Session.ReconnectToken.IsEmpty, Is.False, "the shard named a sequence space");
            Assert.That(alice.Shard.State.Ready, Is.True);

            Assert.That(alice.Health.Count, Is.EqualTo(3));
            foreach (Health row in alice.Health.Rows)
            {
                Assert.That((row.Current, row.Max), Is.EqualTo((100, 100)));
            }

            // The session service sends a frame for every tick, changes or none.
            ulong first = alice.Shard.State.Tick;
            int frames = 0;
            ulong skipped = 0;
            alice.Session.FrameApplied += frame =>
            {
                frames++;
                skipped += frame.TicksSkipped;
            };
            alice.PollUntil(() => frames >= 25, "25 tick frames");

            Assert.That(skipped, Is.EqualTo(0ul));
            Assert.That(alice.Shard.State.Tick, Is.EqualTo(first + (ulong)frames));
            Assert.That(alice.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public void AnAwaitedCommandCompletesAfterItsEffects()
        {
            LiveClient alice = Client("alice");
            alice.GoLive(_host.Address);
            Entity target = alice.Health.Entities[0];

            int seen = -1, events = 0, eventsAtReply = -1;
            DamageDealt last = default;
            alice.Shard.Combat.DamageDealt += dealt =>
            {
                events++;
                last = dealt;
            };

            async Task AttackThenLook()
            {
                Result result = await alice.Shard.Combat.Attack(target, 10);
                Assert.That(result.Ok, Is.True, result.ToString());
                seen = HealthOf(alice, target);
                eventsAtReply = events;
            }

            Task running = AttackThenLook();
            alice.PollUntil(() => running.IsCompleted, "the awaited attack");
            running.GetAwaiter().GetResult();

            Assert.That(seen, Is.EqualTo(90), "the row had changed when the await returned");
            Assert.That(eventsAtReply, Is.EqualTo(1), "the event had arrived when the await returned");
            Assert.That((last.Target, last.Amount, last.Shattered), Is.EqualTo((target, 10, false)));

            // A command the game rejects carries the game's message.
            Result rejected = alice.Await(alice.Shard.Combat.Attack(new Entity(999, 1), 1));
            Assert.That(rejected.Code, Is.EqualTo(ResultCode.Rejected));
            Assert.That(rejected.Error, Is.EqualTo("no such target"));

            // Two commands sent together are answered each under its own number.
            Task<Result> cast = alice.Shard.Combat.CastShatter(target);
            Task<Result> hit = alice.Shard.Combat.Attack(target, 5);
            Assert.That(alice.Await(cast).Ok, Is.True);
            Assert.That(alice.Await(hit).Ok, Is.True);
            Assert.That(HealthOf(alice, target), Is.EqualTo(80), "the mark doubled the hit");
            Assert.That(last.Shattered, Is.True);
            Assert.That(alice.Session.PendingCommands, Is.EqualTo(0));
        }

        [Test]
        public void AWatchedRowChangesWhenAnotherPlayerActs()
        {
            LiveClient alice = Client("alice");
            alice.GoLive(_host.Address);
            Entity target = alice.Health.Entities[1];

            var watched = new List<int>();
            var updates = new List<(int Before, int After)>();
            using IDisposable watch = alice.Shard.State.Watch<Health>(target, health => watched.Add(health.Current));
            alice.Health.Updated += (Entity entity, in Health before, in Health now) => updates.Add((before.Current, now.Current));
            Assert.That(watched, Is.EqualTo(new[] { 100 }), "a watch starts with the row as it is");

            // Another player hits the target, from a Go client.
            Assert.That(_host.Attack("bob", target, 7), Is.EqualTo(1));
            alice.PollUntil(() => watched.Count == 2, "the watched row to change");

            Assert.That(watched, Is.EqualTo(new[] { 100, 93 }));
            Assert.That(updates, Is.EqualTo(new[] { (100, 93) }));

            // A hit that destroys the entity removes the row.
            bool removed = false;
            using IDisposable other = alice.Shard.State.Watch<Health>(target, health => { }, () => removed = true);
            Assert.That(_host.Attack("bob", target, 93), Is.EqualTo(1));
            alice.PollUntil(() => removed, "the watched row to be removed");
            Assert.That(alice.Health.Count, Is.EqualTo(2));
        }

        [Test]
        public void TheSessionSurvivesARestartOfTheShard()
        {
            LiveClient alice = Client("alice");
            alice.GoLive(_host.Address);
            Entity target = alice.Health.Entities[0];
            Assert.That(alice.Await(alice.Shard.Combat.Attack(target, 30)).Ok, Is.True);

            ulong epoch = alice.Session.StreamEpoch;
            byte[] token = alice.Session.ReconnectToken.ToArray();
            int epochs = 0, baselines = 0;
            var resent = new List<ulong>();
            var outcomes = new List<ulong>();
            alice.Session.StreamEpochChanged += () => epochs++;
            alice.Session.BaselineApplied += () => baselines++;
            alice.Session.CommandResent += resent.Add;
            alice.Session.CommandCompleted += (seq, result) => outcomes.Add(seq);

            // The shard stops and starts again on its snapshot. Two commands sent into the dead
            // stream stay with the session: no shard has seen them.
            _host.Restart();
            Task<Result> first = alice.Shard.Combat.Attack(target, 1);
            Task<Result> second = alice.Shard.Combat.Attack(target, 2);
            alice.PollUntil(() => alice.Session.Status == SessionStatus.Disconnected, "the end of the stream");

            Assert.That(alice.Session.MayReconnect, Is.True, "ended with " + alice.Session.LastStreamEnd);
            Assert.That(first.IsCompleted || second.IsCompleted, Is.False, "the next stream decides");
            Assert.That(alice.Shard.State.Ready, Is.True, "the state is kept while the client is away");

            // A new stream, to the shard's new port: another stream epoch, so the state the client
            // held goes and a fresh baseline comes. The snapshot kept the session's sequence space:
            // the shard names the token the session held, and the session sends the two commands
            // again under the numbers they had.
            alice.Connect(_host.Address);
            alice.PollUntil(() => alice.Session.Status == SessionStatus.Live, "the session to be live again");

            Assert.That(_host.StreamEpoch, Is.Not.EqualTo(epoch));
            Assert.That(alice.Session.StreamEpoch, Is.EqualTo(_host.StreamEpoch));
            Assert.That((epochs, baselines), Is.EqualTo((1, 1)));
            Assert.That(alice.Session.ReconnectToken.ToArray(), Is.EqualTo(token), "the same sequence space");
            Assert.That(resent, Is.EqualTo(new ulong[] { 2, 3 }));

            // Each is answered, once, and each ran once: the game's state says so.
            Result one = alice.Await(first), two = alice.Await(second);
            Assert.That(one.Ok, Is.True, one.ToString());
            Assert.That(two.Ok, Is.True, two.ToString());
            Assert.That(outcomes, Is.EquivalentTo(new ulong[] { 2, 3 }));
            Assert.That(alice.Health.Count, Is.EqualTo(3));
            Assert.That(HealthOf(alice, target), Is.EqualTo(67), "the snapshot kept the first hit, and each command sent again ran once");

            // The numbers go on, and the shard takes the next one.
            Assert.That(alice.Await(alice.Shard.Combat.Attack(target, 5)).Ok, Is.True);
            Assert.That(outcomes, Is.EquivalentTo(new ulong[] { 2, 3, 4 }));
            Assert.That(HealthOf(alice, target), Is.EqualTo(62));
            Assert.That(alice.Session.PendingCommands, Is.EqualTo(0));

            Dictionary<string, ulong> stats = _host.Stats();
            Assert.That(stats["admitted"], Is.EqualTo(3ul), "commands the restarted shard ran");
            Assert.That(stats["duplicate"], Is.EqualTo(0ul));
            Assert.That(_host.Mirror("referee").State, Does.Contain("{\"Current\":62,\"Max\":100}"), "what another player sees");
        }

        [Test]
        public void ACommandTheShardRanBeforeItStartedAgainIsNotRunASecondTime()
        {
            LiveClient alice = Client("alice");
            alice.GoLive(_host.Address);
            Entity target = alice.Health.Entities[0];

            // The shard runs two commands, in the order the session sent them, and the client never
            // reads the replies: it stops polling. The game rejects the first, and the second lands.
            Task<Result> miss = alice.Shard.Combat.Attack(new Entity(999, 1), 1);
            Task<Result> hit = alice.Shard.Combat.Attack(target, 10);
            WaitForTheShardToHold("{\"Current\":90,\"Max\":100}");
            Assert.That(miss.IsCompleted || hit.IsCompleted, Is.False);

            byte[] token = alice.Session.ReconnectToken.ToArray();
            ulong epoch = alice.Session.StreamEpoch;
            int epochs = 0;
            var resent = new List<ulong>();
            var outcomes = new List<ulong>();
            alice.Session.StreamEpochChanged += () => epochs++;
            alice.Session.CommandResent += resent.Add;
            alice.Session.CommandCompleted += (seq, result) => outcomes.Add(seq);

            // The shard stops and starts again on its snapshot. The session opens its next stream
            // over the dead one, so what that one still held for it, the replies, is gone.
            _host.Restart();
            alice.Connect(_host.Address);

            // A new stream epoch, and the token the session held: the session sends both commands
            // again under their numbers. The shard answers each from what its snapshot kept, with
            // the reply it gave before it stopped, and runs neither.
            Result rejected = alice.Await(miss), landed = alice.Await(hit);
            Assert.That(rejected.Code, Is.EqualTo(ResultCode.Rejected));
            Assert.That(rejected.Error, Is.EqualTo("no such target"));
            Assert.That(landed.Ok, Is.True, landed.ToString());
            Assert.That(resent, Is.EqualTo(new ulong[] { 1, 2 }));
            Assert.That(outcomes, Is.EquivalentTo(new ulong[] { 1, 2 }));
            Assert.That(epochs, Is.EqualTo(1));
            Assert.That(alice.Session.StreamEpoch, Is.Not.EqualTo(epoch));
            Assert.That(alice.Session.ReconnectToken.ToArray(), Is.EqualTo(token), "the same sequence space");

            alice.PollUntil(() => alice.Session.Status == SessionStatus.Live, "the session to be live again");
            Assert.That(HealthOf(alice, target), Is.EqualTo(90), "one hit, not two");

            Dictionary<string, ulong> stats = _host.Stats();
            Assert.That(stats["admitted"], Is.EqualTo(0ul), "commands the restarted shard ran");
            Assert.That(stats["duplicate"], Is.EqualTo(2ul));
            Assert.That(stats["replayed"], Is.EqualTo(2ul));

            // The numbers go on.
            Assert.That(alice.Await(alice.Shard.Combat.Attack(target, 5)).Ok, Is.True);
            Assert.That(outcomes, Is.EquivalentTo(new ulong[] { 1, 2, 3 }));
            Assert.That(HealthOf(alice, target), Is.EqualTo(85));
            Assert.That(_host.Stats()["admitted"], Is.EqualTo(1ul));
            Assert.That(_host.Mirror("referee").State, Does.Contain("{\"Current\":85,\"Max\":100}"), "what another player sees");
        }

        [Test]
        public void ACommandWhoseReplyWasLostIsAnsweredFromTheShardsMemory()
        {
            LiveClient alice = Client("alice");
            alice.GoLive(_host.Address);
            Entity target = alice.Health.Entities[0];

            // The shard runs the command, and the client never reads the reply: it stops polling,
            // and its stream breaks.
            Task<Result> attack = alice.Shard.Combat.Attack(target, 10);
            WaitForTheShardToHold("{\"Current\":90,\"Max\":100}");
            Assert.That(attack.IsCompleted, Is.False);

            // A new stream in the same sequence space: the session sends the command again under
            // its number, and the shard answers from memory instead of running it a second time.
            byte[] token = alice.Session.ReconnectToken.ToArray();
            int resent = 0;
            alice.Session.CommandResent += seq => resent++;
            alice.Connect(_host.Address);

            Result result = alice.Await(attack);
            Assert.That(result.Ok, Is.True, result.ToString());
            Assert.That(resent, Is.EqualTo(1));
            Assert.That(alice.Session.ReconnectToken.ToArray(), Is.EqualTo(token), "the same sequence space");

            alice.PollUntil(() => alice.Session.Status == SessionStatus.Live, "the session to be live again");
            Assert.That(HealthOf(alice, target), Is.EqualTo(90), "one hit, not two");

            Dictionary<string, ulong> stats = _host.Stats();
            Assert.That(stats["admitted"], Is.EqualTo(1ul));
            Assert.That(stats["duplicate"], Is.EqualTo(1ul));
            Assert.That(stats["replayed"], Is.EqualTo(1ul));
        }

        [Test]
        public void AStalledGameDoesNotReplaceItsSuccessor()
        {
            LiveClient first = Client("alice");
            first.GoLive(_host.Address);
            TimeSpan maxAge = TimeSpan.FromMilliseconds(500);
            first.Session.InboundBudget = new InboundBudget(1, maxAge, 64);
            var clock = Stopwatch.StartNew();
            while (first.Transport.Inbound.Held == 0 || first.Session.InboundAge <= maxAge)
            {
                Assert.That(clock.Elapsed, Is.LessThan(LiveClient.Patience), "no stale backlog");
                Thread.Sleep(5);
            }

            LiveClient second = Client("alice");
            second.GoLive(_host.Address);
            Assert.That(first.Transport.Goodbye, Is.Null, "the reader is still blocked on a frame");
            first.PollUntil(() => first.Session.LastStreamEnd != StreamEnd.None, "the end of the replaced stream");
            Assert.That(first.Session.FellBehind, Is.True);
            Assert.That(first.Session.Status, Is.EqualTo(SessionStatus.Superseded));
            Assert.That(first.Session.MayReconnect, Is.False);
        }

        // A game that stops polling, as on a loading screen, holds a bounded backlog: while its queue
        // is full the transport stops reading. Once what waits is older than the budget allows, the
        // session ends the stream and drops it, applying none of it, and the next stream brings a
        // new baseline and the answer to the command that waited.
        [Test]
        public void AStalledGameHoldsABoundedBacklogAndComesBackWithANewBaseline()
        {
            const int Bytes = 32;
            TimeSpan maxAge = TimeSpan.FromSeconds(2);
            LiveClient alice = Client("alice");
            alice.Session.InboundBudget = new InboundBudget(Bytes, maxAge, 64);
            alice.GoLive(_host.Address);
            Entity target = alice.Health.Entities[0];
            ulong tick = alice.Shard.State.Tick;

            // The shard runs the command, and the game stops polling before it reads the reply.
            Task<Result> attack = alice.Shard.Combat.Attack(target, 10);
            WaitForTheShardToHold("{\"Current\":90,\"Max\":100}");

            // A frame a tick goes on arriving. The reader stops once the queue is full, and waits
            // with one message in hand.
            InboundQueue inbound = alice.Transport.Inbound;
            int mostHeld = 0;
            long mostBytes = 0;
            var clock = Stopwatch.StartNew();
            while (clock.Elapsed < TimeSpan.FromMilliseconds(500) || inbound.Held == 0)
            {
                mostHeld = Math.Max(mostHeld, inbound.Held);
                mostBytes = Math.Max(mostBytes, alice.Session.InboundMessages > 1 ? alice.Session.InboundBytes : 0);
                Assert.That(clock.Elapsed, Is.LessThan(LiveClient.Patience), "the queue never filled");
                Thread.Sleep(5);
            }

            Assert.That(mostHeld, Is.EqualTo(1), "a reader that waits holds back one message at most");
            Assert.That(mostBytes, Is.LessThanOrEqualTo(Bytes), "the queue held more than its budget");
            Assert.That(alice.Session.Status, Is.EqualTo(SessionStatus.Live));

            // What waits grows older than the budget allows: the next Poll starts draining the stream.
            while (alice.Session.InboundAge <= maxAge)
            {
                Assert.That(clock.Elapsed, Is.LessThan(LiveClient.Patience), "nothing waited");
                Thread.Sleep(10);
            }

            Assert.That(alice.Session.Poll(), Is.EqualTo(0), "nothing of what waited is applied");
            Assert.That(alice.Session.FellBehind, Is.True);
            alice.PollUntil(() => alice.Session.Status == SessionStatus.Disconnected, "the backlog drain to end");
            Assert.That(alice.Session.LastStreamEnd, Is.EqualTo(StreamEnd.Unavailable));
            Assert.That(alice.Session.MayReconnect, Is.True);
            Assert.That(inbound.Held, Is.EqualTo(0), "the reader was let go");
            Assert.That(alice.Shard.State.Tick, Is.EqualTo(tick), "the state is as of the last frame applied");
            Assert.That(attack.IsCompleted, Is.False, "the command waits for the next stream");

            // A new stream: a new baseline, and the command's answer from the shard's memory.
            int baselines = 0;
            alice.Session.BaselineApplied += () => baselines++;
            alice.Connect(_host.Address);
            Assert.That(alice.Session.FellBehind, Is.False);

            Result result = alice.Await(attack);
            Assert.That(result.Ok, Is.True, result.ToString());
            alice.PollUntil(() => alice.Session.Status == SessionStatus.Live, "the session to be live again");
            Assert.That(baselines, Is.EqualTo(1));
            Assert.That(HealthOf(alice, target), Is.EqualTo(90), "one hit, not two");

            Dictionary<string, ulong> stats = _host.Stats();
            Assert.That(stats["admitted"], Is.EqualTo(1ul));
            Assert.That(stats["duplicate"], Is.EqualTo(1ul));
        }

        [Test]
        public void ACommandThatNeverReachedTheShardRunsOnceOnTheNextStream()
        {
            LiveClient alice = Client("alice");
            alice.GoLive(_host.Address);
            Entity target = alice.Health.Entities[0];

            // The stream breaks under the client, which sends before it has noticed.
            alice.Transport.Close();
            Task<Result> attack = alice.Shard.Combat.Attack(target, 10);
            alice.PollUntil(() => alice.Session.Status == SessionStatus.Disconnected, "the end of the stream");

            Assert.That(attack.IsCompleted, Is.False);
            Assert.That(alice.Session.PendingCommands, Is.EqualTo(1));
            Assert.That(alice.Session.MayReconnect, Is.True);

            alice.Connect(_host.Address);
            Result result = alice.Await(attack);

            Assert.That(result.Ok, Is.True, result.ToString());
            alice.PollUntil(() => alice.Session.Status == SessionStatus.Live, "the session to be live again");
            Assert.That(HealthOf(alice, target), Is.EqualTo(90));

            Dictionary<string, ulong> stats = _host.Stats();
            Assert.That(stats["admitted"], Is.EqualTo(1ul));
            Assert.That(stats["duplicate"], Is.EqualTo(0ul));
        }

        [Test]
        public void ANewerSessionOfTheIdentityReplacesThisOneAndBothHoldTheSameState()
        {
            LiveClient alice = Client("alice");
            alice.GoLive(_host.Address);
            Entity[] targets = alice.Health.Entities.ToArray();

            // Some history: a hit, a mark and the hit that spends it, and an entity destroyed.
            Assert.That(alice.Await(alice.Shard.Combat.Attack(targets[0], 10)).Ok, Is.True);
            Assert.That(alice.Await(alice.Shard.Combat.CastShatter(targets[1])).Ok, Is.True);
            Assert.That(alice.Await(alice.Shard.Combat.Attack(targets[1], 20)).Ok, Is.True);
            Assert.That(alice.Await(alice.Shard.Combat.Attack(targets[2], 100)).Ok, Is.True);
            int sequences = 0;
            alice.Session.SequenceSpaceChanged += () => sequences++;

            // A Go client opens a session as the same identity. The shard ends this one, which has a
            // command on its way.
            (ulong tick, string state) = _host.Mirror("alice");
            Task<Result> waiting = alice.Shard.Combat.Attack(targets[0], 1);
            alice.PollUntil(() => alice.Session.Status != SessionStatus.Live, "the end of the stream");

            Assert.That(alice.Session.Status, Is.EqualTo(SessionStatus.Superseded));
            Assert.That(alice.Session.LastStreamEnd, Is.EqualTo(StreamEnd.Superseded));
            Assert.That(alice.Session.MayReconnect, Is.False, "two instances that both came back would replace each other for ever");
            Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Superseded));

            // Both clients of the identity hold the same state: the Go mirror from its baseline, this
            // one from its own baseline and every frame since.
            Assert.That(alice.StateJson(), Is.EqualTo(LiveClient.WithoutTick(state)));
            Assert.That(alice.StateJson(), Does.Contain("\"Current\":90").And.Contain("\"Current\":60"));
            Assert.That(alice.Health.Count, Is.EqualTo(2));
            Assert.That(alice.Shard.State.Tick, Is.LessThanOrEqualTo(tick));

            // Its user asks for it back. The Go client had started a sequence space of its own, so
            // this one's token is no longer the identity's: its numbers start over.
            alice.Connect(_host.Address);
            alice.PollUntil(() => alice.Session.Status == SessionStatus.Live, "the session to be live again");

            Assert.That(sequences, Is.EqualTo(1));
            Assert.That(alice.Await(alice.Shard.Combat.Attack(targets[0], 1)).Ok, Is.True);
            Assert.That(HealthOf(alice, targets[0]), Is.EqualTo(89), "the command that was on its way never ran");
            Assert.That(_host.Mirror("referee").State, Does.Contain("\"Current\":89"));
        }

        [Test]
        public void AClientOfAnotherProtocolEpochIsToldToUpdate()
        {
            var other = new Schema(CombatSchema.ProtocolEpoch + 1, CombatSchema.Schema.SchemaHash);
            LiveClient alice = Client("alice");
            using var session = new ShardSession(other);
            Grpc.GrpcTransport transport = alice.Open(_host.Address);
            session.Connect(transport);

            var clock = Stopwatch.StartNew();
            while (session.Status == SessionStatus.Connecting && clock.Elapsed < LiveClient.Patience)
            {
                session.Poll();
                Thread.Sleep(1);
            }

            Assert.That(session.Status, Is.EqualTo(SessionStatus.Refused), transport.EndStatus.ToString());
            Assert.That(session.UpdateRequired, Is.True);
            Assert.That(session.HelloMessage, Is.Not.Empty);
            Assert.That(session.ServerProtocolEpoch, Is.EqualTo(CombatSchema.ProtocolEpoch));
            Assert.That(session.MayReconnect, Is.False);
            Assert.That(_host.Stats()["opened"], Is.EqualTo(0ul), "a refused client gets no session");
        }

        [Test]
        public void ACallerTheShardCannotNameIsTurnedAway()
        {
            // DEV authentication takes the player from a header, and this caller sends none.
            LiveClient nobody = Client("");
            nobody.Connect(_host.Address);
            nobody.PollUntil(() => nobody.Session.Status != SessionStatus.Connecting, "the shard's answer");

            // The shard's answer is a refusal, the first time and every time: it does not refuse a
            // caller before the caller's request has arrived, so nothing of the request is left to
            // meet a closed stream, and no reset of the stream can get ahead of the answer.
            // RefusedCallerTests makes the same call thousands of times.
            Assert.That(nobody.Session.Status, Is.EqualTo(SessionStatus.Disconnected));
            Assert.That(nobody.Shard.State.Ready, Is.False);
            Assert.That(nobody.Session.LastStreamEnd, Is.EqualTo(StreamEnd.Failed), nobody.Transport.EndStatus.ToString());
            Assert.That(nobody.Session.MayReconnect, Is.False, "the same call would be turned away again");

            // The transport has the shard's reason, for the game to act on: with this status, to
            // come back with other credentials.
            global::Grpc.Core.Status status = nobody.Transport.EndStatus;
            Assert.That(status.StatusCode, Is.EqualTo(global::Grpc.Core.StatusCode.Unauthenticated));
            Assert.That(status.Detail, Does.Contain("X-Player-Id header is required"));

            Assert.That(_host.Stats()["opened"], Is.EqualTo(0ul), "a caller with no name gets no session");
        }

        [Test]
        public void AStreamThatDoesNotBeginWithAHelloIsTurnedAway()
        {
            // A client that is not one: its stream's first message is a command.
            // ClientMessage{command: Command{seq: 1, type_id: 1}}
            byte[] command = { 0x12, 0x04, 0x08, 0x01, 0x10, 0x01 };

            LiveClient alice = Client("alice");
            Grpc.GrpcTransport transport = alice.Open(_host.Address);
            transport.Send(command);

            var clock = Stopwatch.StartNew();
            while (!transport.IsClosed && clock.Elapsed < LiveClient.Patience)
            {
                Thread.Sleep(1);
            }

            // A request the shard cannot read as a session's is refused for good: the same bytes
            // would be refused again.
            Assert.That(transport.End, Is.EqualTo(StreamEnd.Failed), transport.EndStatus.ToString());
            Assert.That(transport.EndStatus.StatusCode, Is.EqualTo(global::Grpc.Core.StatusCode.InvalidArgument));
            Assert.That(transport.EndStatus.Detail, Is.Not.Empty);
            Assert.That(_host.Stats()["opened"], Is.EqualTo(0ul));
        }

        [Test]
        public void ASecondInstanceOfTheIdentityCountsFromOneAndIsServed()
        {
            LiveClient first = Client("alice");
            first.GoLive(_host.Address);
            Entity target = first.Health.Entities[0];

            // The first instance's command 1 is rejected by the game, and its command 2 is taken.
            Assert.That(first.Await(first.Shard.Combat.Attack(new Entity(999, 1), 1)).Code, Is.EqualTo(ResultCode.Rejected));
            Assert.That(first.Await(first.Shard.Combat.Attack(target, 10)).Ok, Is.True);
            byte[] token = first.Session.ReconnectToken.ToArray();

            // The application is started again, on this device or another: a new session that holds
            // nothing, while the first is still connected.
            LiveClient second = Client("alice");
            second.GoLive(_host.Address);
            Assert.That(second.Session.ReconnectToken.ToArray(), Is.Not.EqualTo(token), "a sequence space of its own");

            // Its command 1 is a command of its own: it runs, and gets its own reply, not the one the
            // shard remembered for the first instance's command 1.
            Result result = second.Await(second.Shard.Combat.Attack(target, 5));
            Assert.That(result.Ok, Is.True, result.ToString());
            Assert.That(HealthOf(second, target), Is.EqualTo(85));

            first.PollUntil(() => first.Session.Status != SessionStatus.Live, "the first instance to be replaced");
            Assert.That(first.Session.Status, Is.EqualTo(SessionStatus.Superseded));

            Dictionary<string, ulong> stats = _host.Stats();
            Assert.That(stats["restarted"], Is.EqualTo(1ul));
            Assert.That(stats["admitted"], Is.EqualTo(3ul));
            Assert.That(stats["duplicate"], Is.EqualTo(0ul));
            Assert.That(stats["superseded"], Is.EqualTo(1ul));
        }
    }
}
