using System;
using System.Collections.Generic;
using System.Threading;
using System.Threading.Tasks;
using Google.Protobuf;
using NUnit.Framework;
using Shard.Combat;
using Frame = WorldEngine.Proto.World.V3;

namespace WorldEngine.World.Tests
{
    /// <summary>
    /// The rules of FRAME.md as the API shows them to a game: commands and their replies, what is
    /// skipped, the two epochs, and what handlers may do. The golden corpus holds the same rules
    /// byte for byte; these tests hold the session to them through its public surface.
    /// </summary>
    public class SessionTests
    {
        private static readonly Entity Ann = new Entity(1, 1);
        private static readonly Entity Bob = new Entity(2, 1);

        [SetUp]
        public void NoSynchronizationContext()
        {
            // A continuation of an awaited command then runs where the reply is applied: inside Poll.
            SynchronizationContext.SetSynchronizationContext(null);
        }

        [Test]
        public void EventsOfEveryTypeArriveInTheOrderTheShardEmittedThem()
        {
            EventType<DamageDealt> damage = CombatSchema.DamageDealt;
            var healed = new EventType<DamageDealt>(9, "combat.Healed", damage.Read, damage.Json);
            using var session = new ShardSession(new Schema(CombatSchema.ProtocolEpoch, CombatSchema.SchemaHash, damage, healed));
            var transport = new InMemoryTransport();
            session.Connect(transport);
            void Deliver(Frame.ServerMessage message)
            {
                transport.Deliver(message.ToByteArray());
                session.Poll();
            }

            Frame.Event Healed(int amount)
            {
                Frame.Event e = FakeShard.Damage(Ann, amount);
                e.TypeId = healed.Id;
                return e;
            }

            var seen = new List<string>();
            var observed = new List<uint>();
            session.EventReceived += (type, _) => observed.Add(type.Id);
            session.Events(damage).Subscribe(d => seen.Add("damage " + d.Amount));
            session.Events(healed).Subscribe(d => seen.Add("healed " + d.Amount));
            Deliver(new Frame.ServerMessage
            {
                Hello = new Frame.ServerHello
                {
                    ProtocolEpoch = CombatSchema.ProtocolEpoch,
                    SchemaHash = ByteString.CopyFrom(CombatSchema.SchemaHash),
                    StreamEpoch = 1,
                    Status = Frame.HelloStatus.Ok,
                    TickRate = 20,
                },
            });
            Deliver(new Frame.ServerMessage { Baseline = new Frame.Baseline { Tick = 10 } });

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Events.Add(FakeShard.Damage(Ann, 1));
            frame.Events.Add(Healed(2));
            frame.Events.Add(new Frame.Event { TypeId = 4243, Payload = ByteString.CopyFrom(0xff) });
            frame.Events.Add(Healed(3));
            frame.Events.Add(FakeShard.Damage(Ann, 4));
            Deliver(new Frame.ServerMessage { Tick = frame });

            Assert.That(session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(seen, Is.EqualTo(new[] { "damage 1", "healed 2", "healed 3", "damage 4" }));
            Assert.That(observed, Is.EqualTo(new uint[] { 3, 9, 9, 3 }));
        }

        [Test]
        public void LeavingInsideAnEventStopsTheRestOfTheFrame()
        {
            var shard = new FakeShard();
            shard.GoLive(1);
            var seen = new List<int>();
            shard.Client.Combat.DamageDealt += e =>
            {
                seen.Add(e.Amount);
                shard.Session.Forget();
            };
            shard.Tick(new Frame.TickFrame { Tick = 2, Events = { FakeShard.Damage(Ann, 9), FakeShard.Damage(Ann, 2) } });
            Assert.That(seen, Is.EqualTo(new[] { 9 }));
        }

        [Test]
        public void EveryCommandGetsItsOwnReply()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));

            Task<Result> first = shard.Client.Combat.Attack(Ann, 1);
            Task<Result> second = shard.Client.Combat.CastShatter(Ann);
            Task<Result> third = shard.Client.Combat.Attack(Bob, 3);

            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 2, 3 }));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(3));

            // Replies in another order than the commands, one for a command nobody sent, one twice.
            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Replies.Add(FakeShard.Reply(3, Frame.ReplyCode.Rejected, "no such target"));
            frame.Replies.Add(FakeShard.Reply(77));
            frame.Replies.Add(FakeShard.Reply(1));
            frame.Replies.Add(FakeShard.Reply(1, Frame.ReplyCode.Internal, "again"));
            shard.Tick(frame);

            Assert.That(first.IsCompleted && third.IsCompleted, Is.True);
            Assert.That(second.IsCompleted, Is.False);
            Assert.That(first.Result.Ok, Is.True);
            Assert.That(first.Result.Error, Is.Empty);
            Assert.That(third.Result.Ok, Is.False);
            Assert.That(third.Result.Code, Is.EqualTo(ResultCode.Rejected));
            Assert.That(third.Result.Error, Is.EqualTo("no such target"));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(1));

            var later = new Frame.TickFrame { Tick = 15 };
            later.Replies.Add(FakeShard.Reply(2, (Frame.ReplyCode)99, "from the future"));
            shard.Tick(later);

            // A reply code this client does not know is a failure.
            Assert.That(second.Result.Ok, Is.False);
            Assert.That((int)second.Result.Code, Is.EqualTo(99));
            Assert.That(second.Result.Error, Is.EqualTo("from the future"));
            Assert.That(shard.Session.PendingCommands, Is.EqualTo(0));
        }

        [Test]
        public void AReplyCompletesAfterTheEffectsOfItsFrame()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));

            int seen = -1;
            bool eventFirst = false, gotEvent = false;
            shard.Client.Combat.DamageDealt += d => gotEvent = true;

            async Task AttackThenLook()
            {
                Result result = await shard.Client.Combat.Attack(Ann, 10);
                Assert.That(result.Ok, Is.True);
                shard.Client.State.TryGet(Ann, out Health health);
                seen = health.Current;
                eventFirst = gotEvent;
            }

            Task running = AttackThenLook();

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Replies.Add(FakeShard.Reply(1));
            frame.Events.Add(FakeShard.Damage(Ann, 10));
            frame.Upserts.Add(FakeShard.Health((Ann, 90, 100)));
            shard.Tick(frame);

            Assert.That(running.IsCompletedSuccessfully, Is.True);
            Assert.That(seen, Is.EqualTo(90));
            Assert.That(eventFirst, Is.True);
        }

        // The continuation of an awaited command runs while the session applies the frame, and may
        // send the next command from there.
        [Test]
        public void ACommandCanBeSentFromTheContinuationOfAnother()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            var results = new List<Result>();

            async Task Combo()
            {
                results.Add(await shard.Client.Combat.CastShatter(Ann));
                results.Add(await shard.Client.Combat.Attack(Ann, 10));
                results.Add(await shard.Client.Combat.Attack(Ann, 20));
            }

            Task combo = Combo();
            for (ulong seq = 1; seq <= 3; seq++)
            {
                Assert.That(shard.CommandSeqs(), Has.Count.EqualTo((int)seq), "one command at a time");

                var frame = new Frame.TickFrame { Tick = 10 + seq };
                frame.Replies.Add(FakeShard.Reply(seq, seq == 2 ? Frame.ReplyCode.Rejected : Frame.ReplyCode.Ok));
                shard.Tick(frame);
            }

            Assert.That(combo.IsCompletedSuccessfully, Is.True);
            Assert.That(results.ConvertAll(r => r.Code), Is.EqualTo(new[] { ResultCode.Ok, ResultCode.Rejected, ResultCode.Ok }));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public void HandlersMaySendWatchAndUnsubscribeWhileAFrameIsApplied()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100), (Bob, 50, 50));
            var seen = new List<string>();
            IDisposable? watch = null;

            void OnDamage(DamageDealt d)
            {
                seen.Add("event " + d.Amount);
                shard.Client.Combat.DamageDealt -= OnDamage;
                shard.Client.Combat.Attack(d.Target, 1);
                watch = shard.Client.State.Watch<Health>(Bob, hp => seen.Add("bob " + hp.Current));
            }

            shard.Client.Combat.DamageDealt += OnDamage;
            shard.Client.State.Table<Health>().Updated += (Entity entity, in Health before, in Health now) =>
            {
                seen.Add("updated " + before.Current + " -> " + now.Current);
                watch?.Dispose();
            };

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Events.Add(FakeShard.Damage(Ann, 7));
            frame.Events.Add(FakeShard.Damage(Ann, 8));
            shard.Tick(frame);

            var next = new Frame.TickFrame { Tick = 12 };
            next.Upserts.Add(FakeShard.Health((Bob, 40, 50), (Bob, 30, 50)));
            shard.Tick(next);

            Assert.That(seen, Is.EqualTo(new[] { "event 7", "bob 50", "updated 50 -> 40", "updated 40 -> 30" }));
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public void WatchFollowsOneRow()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            var seen = new List<string>();

            // The sketch's usage: the row now, if there is one, and every change after.
            IDisposable ann = shard.Client.State.Watch<Health>(Ann, hp => seen.Add("ann " + hp.Current + "/" + hp.Max), () => seen.Add("ann gone"));
            IDisposable bob = shard.Client.State.Watch<Health>(Bob, hp => seen.Add("bob " + hp.Current));

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Upserts.Add(FakeShard.Health((Ann, 90, 100), (Bob, 5, 5)));
            frame.Deletes.Add(FakeShard.DeleteHealth(Ann, new Entity(9, 9)));
            shard.Tick(frame);

            ann.Dispose();
            ann.Dispose();

            var next = new Frame.TickFrame { Tick = 12 };
            next.Upserts.Add(FakeShard.Health((Ann, 1, 1), (Bob, 4, 5)));
            shard.Tick(next);

            Assert.That(seen, Is.EqualTo(new[] { "ann 100/100", "ann 90/100", "bob 5", "ann gone", "bob 4" }));

            // A reset of the run ends every watch: the entity ID names another entity from now on.
            var reset = new Frame.TickFrame { Tick = 13, Reset = true };
            reset.Deletes.Add(FakeShard.DeleteHealth(Ann, Bob));
            bool told = false;
            shard.Session.RunReset += () => told = true;
            shard.Tick(reset);

            var after = new Frame.TickFrame { Tick = 14 };
            after.Upserts.Add(FakeShard.Health((Bob, 77, 77)));
            shard.Tick(after);

            Assert.That(told, Is.True);
            Assert.That(seen, Has.Count.EqualTo(5), "nothing for the entity that took Bob's ID");
            bob.Dispose();
        }

        [Test]
        public void WhatTheClientDoesNotKnowIsSkipped()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            int events = 0;
            shard.Client.Combat.DamageDealt += d => events++;

            var frame = new Frame.TickFrame { Tick = 11 };
            var strange = new Frame.TableUpserts { TypeId = 4242 };
            strange.Indexes.Add(1);
            strange.Generations.Add(1);
            strange.Rows.Add(ByteString.CopyFrom(0xff, 0xff));
            frame.Upserts.Add(strange);
            frame.Upserts.Add(FakeShard.Health((Ann, 99, 100)));

            frame.Events.Add(new Frame.Event { TypeId = 4243, Payload = ByteString.CopyFrom(0xff) });
            frame.Events.Add(FakeShard.Damage(Ann, 1));

            var strangeDeletes = new Frame.TableDeletes { TypeId = 4244 };
            strangeDeletes.Indexes.Add(1);
            strangeDeletes.Generations.Add(1);
            frame.Deletes.Add(strangeDeletes);

            var strangeSingleton = new Frame.SingletonUpsert { TypeId = 4245, Value = ByteString.CopyFrom(0xff) };
            frame.Singletons.Add(strangeSingleton);
            shard.Tick(frame);

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Client.State.TryGet(Ann, out Health health) && health.Current == 99, Is.True);
            Assert.That(events, Is.EqualTo(1));
        }

        [Test]
        public void TicksNeedNotBeConsecutive()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            var frames = new List<FrameInfo>();
            shard.Session.FrameApplied += frames.Add;

            shard.Tick(new Frame.TickFrame { Tick = 11 });
            shard.Tick(new Frame.TickFrame { Tick = 20 });

            Assert.That(frames, Has.Count.EqualTo(2));
            Assert.That(frames[0].TicksSkipped, Is.EqualTo(0ul));
            Assert.That(frames[1].TicksSkipped, Is.EqualTo(8ul));
            Assert.That(frames[1].PreviousTick, Is.EqualTo(11ul));
            Assert.That(shard.Client.State.Tick, Is.EqualTo(20ul));
        }

        [Test]
        public void TheStateIsNotReadyUntilTheLastPartOfABaseline()
        {
            var shard = new FakeShard();
            int baselines = 0;
            shard.Session.BaselineApplied += () => baselines++;

            shard.Connect();
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Connecting));
            shard.Hello();
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Syncing));
            Assert.That(shard.Session.TickRate, Is.EqualTo(20u));

            shard.Baseline(10, true, FakeShard.Health((Ann, 1, 1)));
            Assert.That(shard.Client.State.Ready, Is.False);
            Assert.That(baselines, Is.EqualTo(0));

            shard.Baseline(10, false, FakeShard.Health((Bob, 2, 2)));
            Assert.That(shard.Client.State.Ready, Is.True);
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Client.State.Table<Health>().Count, Is.EqualTo(2));
            Assert.That(baselines, Is.EqualTo(1));
        }

        [Test]
        public void ARefusalSaysWhetherTheClientMustUpdate()
        {
            var shard = new FakeShard();
            shard.Connect();
            shard.Hello(status: Frame.HelloStatus.UpdateRequired, message: "update the client");

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Refused));
            Assert.That(shard.Session.UpdateRequired, Is.True);
            Assert.That(shard.Session.HelloMessage, Is.EqualTo("update the client"));
            Assert.That(shard.Client.Combat.Attack(Ann, 1).Result.Code, Is.EqualTo(ResultCode.NotConnected));

            // A status this client does not know is a refusal too, and says nothing about updating.
            var other = new FakeShard();
            other.Connect();
            other.Hello(status: (Frame.HelloStatus)9);

            Assert.That(other.Session.Status, Is.EqualTo(SessionStatus.Refused));
            Assert.That(other.Session.UpdateRequired, Is.False);
            Assert.That(other.Session.HelloStatus, Is.EqualTo(9));
        }

        [Test]
        public void TheProtocolEpochMustBeEqualAndTheSchemaHashNeedNotBe()
        {
            var shard = new FakeShard();
            shard.Connect();
            shard.Send(new Frame.ServerMessage
            {
                Hello = new Frame.ServerHello
                {
                    ProtocolEpoch = CombatSchema.ProtocolEpoch,
                    SchemaHash = ByteString.CopyFromUtf8("a schema with one more type"),
                    StreamEpoch = 1,
                    Status = Frame.HelloStatus.Ok,
                },
            });

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Syncing));
            Assert.That(shard.Session.SchemaMatches, Is.False);

            // What the client says of itself: the constants of the generated code.
            Frame.ClientHello hello = Frame.ClientMessage.Parser.ParseFrom(shard.Transport.Sent[0]).Hello;
            Assert.That(hello.ProtocolEpoch, Is.EqualTo(CombatSchema.ProtocolEpoch));
            Assert.That(hello.SchemaHash.ToByteArray(), Is.EqualTo(CombatSchema.SchemaHash.ToArray()));
            Assert.That(Convert.ToHexStringLower(CombatSchema.SchemaHash), Is.EqualTo(CombatSchema.SchemaHashHex));
            Assert.That(hello.StreamEpoch, Is.EqualTo(0ul));

            // A shard that accepts the client at another protocol epoch broke the protocol.
            var wrong = new FakeShard();
            wrong.Connect();
            wrong.Send(new Frame.ServerMessage
            {
                Hello = new Frame.ServerHello { ProtocolEpoch = CombatSchema.ProtocolEpoch + 1, Status = Frame.HelloStatus.Ok },
            });

            Assert.That(wrong.Session.Status, Is.EqualTo(SessionStatus.Faulted));
            Assert.That(wrong.Session.FaultReason, Does.Contain("protocol epoch"));
        }

        [Test]
        public void TheSameStreamEpochKeepsWhatTheClientHoldsAndAnotherDropsIt()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            var seen = new List<int>();
            int epochs = 0;
            shard.Client.State.Watch<Health>(Ann, hp => seen.Add(hp.Current));
            shard.Session.StreamEpochChanged += () => epochs++;
            Task<Result> waiting = shard.Client.Combat.Attack(Ann, 1);

            // The stream ends: the command waits for the next stream, the state stays.
            shard.Transport.Close();
            shard.Session.Poll();
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Disconnected));
            Assert.That(waiting.IsCompleted, Is.False, "the next stream decides");
            Assert.That(shard.Client.State.Table<Health>().Count, Is.EqualTo(1));

            // The same stream epoch: the client says which one it holds, and keeps its watches.
            shard.Connect();
            Frame.ClientHello hello = Frame.ClientMessage.Parser.ParseFrom(shard.Transport.Sent[0]).Hello;
            Assert.That(hello.StreamEpoch, Is.EqualTo(1ul));

            shard.Hello(streamEpoch: 1);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }), "the waiting command goes again");
            shard.Baseline(30, false, FakeShard.Health((Ann, 80, 100)));
            Task<Result> second = shard.Client.Combat.Attack(Ann, 1);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1, 2 }), "sequence numbers go on inside one stream epoch");
            Assert.That(seen, Is.EqualTo(new[] { 100, 80 }));
            Assert.That(epochs, Is.EqualTo(0));

            // Another stream epoch: the shard started again. It names no token, so it did not keep
            // the session's sequence space. State, watches and waiting commands go.
            shard.Connect();
            Assert.That(waiting.IsCompleted || second.IsCompleted, Is.False, "the hello decides");
            shard.Hello(streamEpoch: 2);

            Assert.That(epochs, Is.EqualTo(1));
            Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.StreamEpochChanged));
            Assert.That(second.Result.Code, Is.EqualTo(ResultCode.StreamEpochChanged));
            Assert.That(shard.CommandSeqs(), Is.Empty, "a command of the old stream epoch is not sent again");
            Assert.That(shard.Client.State.Table<Health>().Count, Is.EqualTo(0));
            Assert.That(shard.Client.State.Ready, Is.False);
            Assert.That(shard.Session.StreamEpoch, Is.EqualTo(2ul));

            shard.Baseline(3, false, FakeShard.Health((Ann, 5, 5)));
            shard.Client.Combat.Attack(Ann, 1);
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new ulong[] { 1 }), "sequence numbers start again");
            Assert.That(seen, Is.EqualTo(new[] { 100, 80 }), "the watch ended with the stream epoch");
        }

        [Test]
        public void ACommandThatCannotBeSentSaysSo()
        {
            var shard = new FakeShard();

            Task<Result> early = shard.Client.Combat.Attack(Ann, 1);
            Assert.That(early.IsCompleted, Is.True);
            Assert.That(early.Result.Code, Is.EqualTo(ResultCode.NotConnected));
            Assert.That(early.Result.Ok, Is.False);

            shard.Connect();
            Assert.That(shard.Client.Combat.Attack(Ann, 1).Result.Code, Is.EqualTo(ResultCode.NotConnected), "before the shard's hello");

            shard.Hello();
            Task<Result> sent = shard.Client.Combat.Attack(Ann, 1);
            Assert.That(sent.IsCompleted, Is.False, "a command may be sent as soon as the shard said hello");

            shard.Session.Close();
            Assert.That(sent.Result.Code, Is.EqualTo(ResultCode.Closed));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That(shard.Transport.IsClosed, Is.True);
            Assert.That(shard.Client.Combat.Attack(Ann, 1).Result.Code, Is.EqualTo(ResultCode.NotConnected));
            Assert.Throws<ObjectDisposedException>(() => shard.Session.Connect(new InMemoryTransport()));
        }

        [Test]
        public void AHandlerThatThrowsEndsTheSession()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 100, 100));
            Task<Result> waiting = shard.Client.Combat.Attack(Ann, 1);
            shard.Client.State.Table<Health>().Updated += (Entity entity, in Health before, in Health now) =>
                throw new InvalidOperationException("the game's own bug");

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Upserts.Add(FakeShard.Health((Ann, 1, 100), (Bob, 2, 2)));

            // The frame is half applied, so the state can no longer be trusted: the session says so
            // instead of going on, and the game sees its own exception.
            Assert.Throws<InvalidOperationException>(() => shard.Tick(frame));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Faulted));
            Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Disconnected));
            Assert.That(shard.Transport.IsClosed, Is.True);
        }

        // A handler may close the session. What is left of the message it was called for is dropped,
        // and the session stays closed whatever that message would have made of it.
        [Test]
        public void AHandlerMayCloseTheSession()
        {
            // From a row handler, in the middle of a baseline.
            var shard = new FakeShard();
            int rows = 0, baselines = 0;
            shard.Client.State.Table<Health>().Added += (Entity entity, in Health row) =>
            {
                rows++;
                shard.Session.Close();
            };
            shard.Session.BaselineApplied += () => baselines++;
            shard.GoLive(10, (Ann, 1, 1), (Bob, 2, 2));

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That((rows, baselines), Is.EqualTo((1, 0)));
            Assert.That(shard.Client.State.Ready, Is.False);

            // From an event handler, in the middle of a tick frame.
            var second = new FakeShard();
            second.GoLive(10, (Ann, 1, 1));
            int events = 0, frames = 0;
            second.Client.Combat.DamageDealt += d =>
            {
                events++;
                second.Session.Close();
            };
            second.Session.FrameApplied += f => frames++;
            Task<Result> waiting = second.Client.Combat.Attack(Ann, 1);

            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Events.Add(FakeShard.Damage(Ann, 1));
            frame.Events.Add(FakeShard.Damage(Ann, 2));
            frame.Deletes.Add(FakeShard.DeleteHealth(Ann));
            frame.Replies.Add(FakeShard.Reply(1));
            second.Tick(frame);

            Assert.That(second.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That((events, frames), Is.EqualTo((1, 0)));
            Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Closed));
            Assert.That(second.Client.State.TryGet<Health>(Ann, out _), Is.True, "the delete came after the handler closed the session");

            // From the handler of a new stream epoch.
            var third = new FakeShard();
            third.GoLive(10, (Ann, 1, 1));
            third.Session.StreamEpochChanged += () => third.Session.Close();
            third.Connect();
            third.Hello(streamEpoch: 2);

            Assert.That(third.Session.Status, Is.EqualTo(SessionStatus.Closed));
            Assert.That(third.Client.State.Table<Health>().Count, Is.EqualTo(0));
        }

        // A handler may open a new stream: a game that reconnects where it learns the stream ended,
        // or gives up on a stream because of what a frame says.
        [Test]
        public void AHandlerMayConnectAgain()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 1, 1));
            var next = new InMemoryTransport();
            int updates = 0;
            shard.Client.State.Table<Health>().Updated += (Entity entity, in Health before, in Health now) =>
            {
                updates++;
                if (now.Current == 0)
                {
                    shard.Session.Connect(next);
                }
            };

            InMemoryTransport old = shard.Transport;
            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Upserts.Add(FakeShard.Health((Ann, 0, 1), (Ann, 5, 5)));
            shard.Tick(frame);

            // The rest of the frame is of the old stream: dropped. The new stream starts at its hello.
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Connecting));
            Assert.That(updates, Is.EqualTo(1));
            Assert.That(old.IsClosed, Is.True);
            Assert.That(next.Sent, Has.Count.EqualTo(1));

            var hello = new Frame.ServerMessage
            {
                Hello = new Frame.ServerHello
                {
                    ProtocolEpoch = CombatSchema.ProtocolEpoch, StreamEpoch = 1, Status = Frame.HelloStatus.Ok, TickRate = 20,
                },
            };
            var baseline = new Frame.Baseline { Tick = 20 };
            baseline.Tables.Add(FakeShard.Health((Ann, 9, 9)));
            next.Deliver(hello.ToByteArray());
            next.Deliver(new Frame.ServerMessage { Baseline = baseline }.ToByteArray());
            shard.Session.Poll();

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(shard.Client.State.TryGet(Ann, out Health health) && health.Current == 9, Is.True);

            // And from the handler that hears the stream ended.
            var again = new InMemoryTransport();
            shard.Session.StatusChanged += status =>
            {
                if (status == SessionStatus.Disconnected)
                {
                    shard.Session.Connect(again);
                }
            };
            next.Close();
            shard.Session.Poll();

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Connecting));
            Assert.That(again.Sent, Has.Count.EqualTo(1));
        }

        // An event is decoded for whoever listens to it. With nobody listening its payload is not
        // read at all, so a payload that is not valid goes unnoticed: the one way a session with
        // listeners and one without may part.
        [Test]
        public void AnEventNobodyListensToIsNotDecoded()
        {
            Frame.TickFrame Bad(ulong tick)
            {
                var frame = new Frame.TickFrame { Tick = tick };
                frame.Events.Add(new Frame.Event { TypeId = CombatSchema.DamageDealt.Id, Payload = ByteString.CopyFrom(0x09, 0x01) });
                return frame;
            }

            var deaf = new FakeShard();
            deaf.GoLive(10, (Ann, 1, 1));
            deaf.Tick(Bad(11));
            Assert.That(deaf.Session.Status, Is.EqualTo(SessionStatus.Live));
            Assert.That(deaf.Client.State.Tick, Is.EqualTo(11ul));

            var listening = new FakeShard();
            listening.GoLive(10, (Ann, 1, 1));
            listening.Client.Combat.DamageDealt += d => { };
            listening.Tick(Bad(11));
            Assert.That(listening.Session.Status, Is.EqualTo(SessionStatus.Faulted));
        }

        // The methods of the generated API write what the shard's own encoder writes: the first
        // command of the corpus scenario "shatter" is Attack{Target: 2v1, Amount: 10} with seq 1.
        [Test]
        public void TheGeneratedApiSendsTheBytesGoWrote()
        {
            CorpusFile file = CorpusFile.Load(System.IO.Path.Combine(CorpusFile.Directory, "shatter.golden"));
            CorpusStep first = file.Steps.Find(step => step.Verb == "command")!;

            var shard = new FakeShard();
            shard.GoLive(10);
            shard.Client.Combat.Attack(new Entity(2, 1), 10);

            Assert.That(
                Convert.ToHexStringLower(shard.Transport.Sent[shard.Transport.Sent.Count - 1]),
                Is.EqualTo(Convert.ToHexStringLower(first.Message)));
        }

        [Test]
        public void AnEventArrivesWhileTheRowsOfItsEntityAreStillThere()
        {
            var shard = new FakeShard();
            shard.GoLive(10, (Ann, 3, 100));
            bool hadRow = false;
            shard.Client.Combat.DamageDealt += d => hadRow = shard.Client.State.TryGet<Health>(d.Target, out _);

            // The frame lists the delete before the event; sections apply in field-number order.
            var frame = new Frame.TickFrame { Tick = 11 };
            frame.Deletes.Add(FakeShard.DeleteHealth(Ann));
            frame.Events.Add(FakeShard.Damage(Ann, 3));
            shard.Tick(frame);

            Assert.That(hadRow, Is.True);
            Assert.That(shard.Client.State.TryGet<Health>(Ann, out _), Is.False);
        }
    }
}
