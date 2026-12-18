using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Threading;
using System.Threading.Tasks;
using Google.Protobuf;
using Grpc.Core;
using NUnit.Framework;
using Shard.Combat;
using WorldEngine.World.Grpc;
using Frame = WorldEngine.Proto.World.V3;

namespace WorldEngine.World.Tests
{
    /// <summary>
    /// The shard's goodbye: the last message of a session it ends, which says why. The session
    /// takes it for how the stream ended, whatever the transport reports afterwards, and the
    /// transport stops sending and closes its half of the stream when it sees it go by. The table
    /// under "How a stream ends" in FRAME.md, and the corpus scenario "shatter-goodbye", hold the
    /// same rules.
    /// </summary>
    public class GoodbyeTests
    {
        private static readonly TimeSpan Patience = TimeSpan.FromSeconds(20);
        private static readonly Entity Ann = new Entity(1, 1);

        // ClientMessage{command: Command{seq: 1, type_id: 1}}
        private static readonly byte[] Command = { 0x12, 0x04, 0x08, 0x01, 0x10, 0x01 };

        // Every reason, what it means, and whether the commands that wait fail.
        private static readonly (Frame.GoodbyeReason Reason, StreamEnd End, SessionStatus Status)[] Reasons =
        {
            (Frame.GoodbyeReason.Replaced, StreamEnd.Superseded, SessionStatus.Superseded),
            (Frame.GoodbyeReason.Flooded, StreamEnd.Failed, SessionStatus.Disconnected),
            (Frame.GoodbyeReason.Lagged, StreamEnd.Unavailable, SessionStatus.Disconnected),
            (Frame.GoodbyeReason.Stopping, StreamEnd.Unavailable, SessionStatus.Disconnected),
            (Frame.GoodbyeReason.Unspecified, StreamEnd.Failed, SessionStatus.Disconnected),
            ((Frame.GoodbyeReason)99, StreamEnd.Failed, SessionStatus.Disconnected),
        };

        [SetUp]
        public void NoSynchronizationContext() => SynchronizationContext.SetSynchronizationContext(null);

        private static FakeShard Live()
        {
            var shard = new FakeShard();
            shard.Connect();
            shard.Hello(token: "space-A");
            shard.Baseline(10, false, FakeShard.Health((Ann, 100, 100)));
            return shard;
        }

        [Test]
        public void EveryReasonHasARowAndTheGoodbyeIsTheVerdict()
        {
            Assert.That(Reasons, Has.Length.EqualTo(Enum.GetValues<Frame.GoodbyeReason>().Length + 1), "a row for every reason, and one this client does not know");

            foreach ((Frame.GoodbyeReason reason, StreamEnd end, SessionStatus status) in Reasons)
            {
                string what = reason.ToString();
                FakeShard shard = Live();
                var said = new List<Goodbye>();
                var statuses = new List<SessionStatus>();
                shard.Session.GoodbyeReceived += goodbye =>
                {
                    // The handlers see the goodbye before the status changes.
                    Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Live), what);
                    said.Add(goodbye);
                };
                shard.Session.StatusChanged += statuses.Add;
                Task<Result> waiting = shard.Client.Combat.Attack(Ann, 1);
                int sent = shard.Transport.Sent.Count;

                shard.Goodbye(reason, "the shard's words");

                Assert.That(said, Has.Count.EqualTo(1), what);
                Assert.That((int)said[0].Reason, Is.EqualTo((int)reason), what);
                Assert.That(said[0].Message, Is.EqualTo("the shard's words"), what);
                Assert.That(said[0].End, Is.EqualTo(end), what);
                Assert.That(statuses, Is.EqualTo(new[] { status }), what);
                Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(end), what);
                Assert.That(shard.Session.LastGoodbye, Is.EqualTo(said[0]), what);
                Assert.That(shard.Session.MayReconnect, Is.EqualTo(end == StreamEnd.Unavailable), what);

                // A replaced session fails what waits: it will not come back by itself. After any
                // other end the command waits for the next stream.
                Assert.That(waiting.IsCompleted, Is.EqualTo(end == StreamEnd.Superseded), what);
                if (end == StreamEnd.Superseded)
                {
                    Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Superseded), what);
                }

                // Nothing more is sent on the stream, nor applied from it.
                Assert.That(shard.Client.Combat.Attack(Ann, 1).Result.Code, Is.EqualTo(ResultCode.NotConnected), what);
                Assert.That(shard.Transport.Sent, Has.Count.EqualTo(sent), what);
                var late = new Frame.TickFrame { Tick = 11 };
                late.Upserts.Add(FakeShard.Health((Ann, 1, 100)));
                shard.Tick(late);
                Assert.That(shard.Client.State.TryGet(Ann, out Health health) && health.Current == 100, Is.True, what);

                // The stream's end, whatever it says, changes nothing: the goodbye said why.
                shard.End(end == StreamEnd.Superseded ? StreamEnd.Closed : StreamEnd.Superseded);
                Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(end), what);
                Assert.That(shard.Session.Status, Is.EqualTo(status), what);
                Assert.That(statuses, Has.Count.EqualTo(1), what);
            }
        }

        [Test]
        public void TheNextStreamHasNoGoodbyeAndSendsAgainWhatWaits()
        {
            FakeShard shard = Live();
            Task<Result> waiting = shard.Client.Combat.Attack(Ann, 1);
            shard.Goodbye(Frame.GoodbyeReason.Lagged);
            Assert.That(shard.Session.MayReconnect, Is.True);

            shard.Connect();
            Assert.That(shard.Session.LastGoodbye, Is.Null);
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(StreamEnd.None));

            shard.Hello(token: "space-A");
            Assert.That(shard.CommandSeqs(), Is.EqualTo(new[] { 1ul }), "the command goes again on the new stream");
            Assert.That(waiting.IsCompleted, Is.False);
        }

        [Test]
        public void AHandlerThatConnectsAgainAtTheGoodbyeTakesTheEndOver()
        {
            FakeShard shard = Live();
            InMemoryTransport next = new InMemoryTransport();
            shard.Session.GoodbyeReceived += goodbye => shard.Session.Connect(next);

            shard.Goodbye(Frame.GoodbyeReason.Stopping);

            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Connecting));
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(StreamEnd.None));
            Assert.That(next.Sent, Has.Count.EqualTo(1));
        }

        [Test]
        public void TryReadFindsAGoodbyeOnlyWhereTheOneofHasOne()
        {
            byte[] goodbye = new Frame.ServerMessage { Goodbye = new Frame.Goodbye { Reason = Frame.GoodbyeReason.Flooded, Message = "too many" } }.ToByteArray();
            byte[] tick = new Frame.ServerMessage { Tick = new Frame.TickFrame { Tick = 7 } }.ToByteArray();

            Assert.That(Goodbye.TryRead(goodbye, out Goodbye read), Is.True);
            Assert.That(read.Reason, Is.EqualTo(GoodbyeReason.Flooded));
            Assert.That(read.Message, Is.EqualTo("too many"));
            Assert.That(read.End, Is.EqualTo(StreamEnd.Failed));

            Assert.That(Goodbye.TryRead(tick, out _), Is.False);
            Assert.That(Goodbye.TryRead(Array.Empty<byte>(), out _), Is.False);
            Assert.That(Goodbye.TryRead(Concat(goodbye, tick), out _), Is.False, "the last member is the one that is set");
            Assert.That(Goodbye.TryRead(Concat(tick, goodbye), out _), Is.True);
            Assert.That(Goodbye.TryRead(new byte[] { 0x22, 0x7f, 0x01 }, out _), Is.False, "bytes that are no message");
            Assert.That(Goodbye.TryRead(new byte[] { 0x20, 0x01 }, out _), Is.False, "field 4 as a number");
            Assert.That(Goodbye.TryRead(new byte[] { 0x2a, 0x02, 0x08, 0x02 }, out _), Is.False, "field 5 is no member of the oneof");
        }

        private static byte[] Concat(byte[] a, byte[] b)
        {
            var both = new byte[a.Length + b.Length];
            a.CopyTo(both, 0);
            b.CopyTo(both, a.Length);
            return both;
        }

        /// <summary>
        /// On <c>Open</c> the transport answers the goodbye as it arrives: it closes its half of the
        /// stream, after which it writes nothing, and the end it reports is the goodbye's, whatever
        /// the call then ends with.
        /// </summary>
        [TestCase(Frame.GoodbyeReason.Replaced, "unavailable", StreamEnd.Superseded)]
        [TestCase(Frame.GoodbyeReason.Flooded, "reset", StreamEnd.Failed)]
        [TestCase(Frame.GoodbyeReason.Stopping, "ok", StreamEnd.Unavailable)]
        [TestCase((Frame.GoodbyeReason)99, "unavailable", StreamEnd.Failed)]
        public void OnOpenTheTransportClosesItsHalfAndKeepsTheVerdict(Frame.GoodbyeReason reason, string then, StreamEnd end)
        {
            var calls = new GoodbyeCalls(reason) { EndsWith = EndOf(then) };
            var shard = new CombatShard();
            using var transport = new GrpcTransport(calls, GrpcSessionMode.Bidirectional);
            shard.Session.Connect(transport);
            Await(() => calls.HelloSent, "the hello");

            // The goodbye arrives while the client sends: the transport closes its half on its own,
            // before the session has polled.
            calls.SayGoodbye();
            Await(() => calls.HalfClosed, "the request half to be closed");
            int written = calls.Written;
            transport.Send(Command);
            Await(
                () =>
                {
                    shard.Session.Poll();
                    return transport.IsClosed;
                },
                "the end of the stream");

            Assert.That(calls.Written, Is.EqualTo(written), "a message written after the goodbye");
            Assert.That(calls.WrittenAfterHalfClose, Is.False);
            Assert.That(transport.End, Is.EqualTo(end));
            Assert.That(transport.Goodbye?.Reason, Is.EqualTo((GoodbyeReason)reason));

            shard.Session.Poll();
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(end));
            Assert.That(shard.Session.LastGoodbye?.Reason, Is.EqualTo((GoodbyeReason)reason));
        }

        /// <summary>A goodbye that nothing follows: the transport ends the stream itself, after its grace.</summary>
        [Test]
        public void AGoodbyeThatNothingFollowsEndsTheStreamAfterTheGrace()
        {
            var calls = new GoodbyeCalls(Frame.GoodbyeReason.Lagged) { EndsWith = null };
            var shard = new CombatShard();
            using var transport = new GrpcTransport(calls, GrpcSessionMode.Bidirectional) { GoodbyeGrace = TimeSpan.FromMilliseconds(200) };
            shard.Session.Connect(transport);
            Await(() => calls.HelloSent, "the hello");

            calls.SayGoodbye();
            Await(
                () =>
                {
                    shard.Session.Poll();
                    return shard.Session.Status == SessionStatus.Disconnected;
                },
                "the session to end at the goodbye");
            Assert.That(shard.Session.MayReconnect, Is.True);

            Await(() => transport.IsClosed, "the transport to give the stream up");
            Assert.That(transport.End, Is.EqualTo(StreamEnd.Unavailable));
            Assert.That(calls.HalfClosed, Is.True);
        }

        /// <summary>
        /// On <c>Subscribe</c> a Send can fail before the goodbye on the stream has arrived: the
        /// transport waits for the stream, so that the session reads the goodbye.
        /// </summary>
        [TestCase(Frame.GoodbyeReason.Flooded, StatusCode.ResourceExhausted, StreamEnd.Failed)]
        [TestCase(Frame.GoodbyeReason.Replaced, StatusCode.Aborted, StreamEnd.Superseded)]
        public void OnSubscribeASendThatFailsFirstLeavesTheVerdictToTheGoodbye(Frame.GoodbyeReason reason, StatusCode code, StreamEnd end)
        {
            var calls = new GoodbyeCalls(reason) { EndsWith = new Status(code, "said the shard"), SendEndsWith = new Status(code, "said the shard") };
            calls.Sent += () => Task.Delay(100).ContinueWith(_ => calls.SayGoodbye());

            var shard = new CombatShard();
            using var transport = new GrpcTransport(calls, GrpcSessionMode.ServerStreamAndUnary);
            shard.Session.Connect(transport);
            Await(() => calls.HelloSent, "the hello");
            Await(
                () =>
                {
                    shard.Session.Poll();
                    return shard.Session.Status == SessionStatus.Live;
                },
                "the session to be live");

            _ = shard.Combat.Attack(Ann, 1);
            Await(
                () =>
                {
                    shard.Session.Poll();
                    return shard.Session.LastStreamEnd != StreamEnd.None;
                },
                "the end of the session");

            Assert.That(shard.Session.LastGoodbye?.Reason, Is.EqualTo((GoodbyeReason)reason), "the session did not read the goodbye");
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(end));

            // The session can read the goodbye before the call has ended for the transport, whose
            // End says nothing until then.
            Await(() => transport.IsClosed, "the transport's end of the stream");
            Assert.That(transport.End, Is.EqualTo(end));
        }

        /// <summary>
        /// A goodbye that arrives while the session's queue is full waits with the reader, like any
        /// message: the transport answers it once Poll has made room for it, and the session then
        /// applies it.
        /// </summary>
        [Test]
        public void AGoodbyeBehindAFullQueueIsAnsweredOncePollMakesRoom()
        {
            var calls = new GoodbyeCalls(Frame.GoodbyeReason.Lagged);
            var shard = new CombatShard();

            // One message at a time: the next one waits with the reader.
            shard.Session.InboundBudget = new InboundBudget(1, TimeSpan.FromSeconds(30), 64);
            using var transport = new GrpcTransport(calls, GrpcSessionMode.Bidirectional);
            shard.Session.Connect(transport);
            GoLive(shard);
            Task<Result> waiting = shard.Combat.Attack(Ann, 1);
            Await(() => calls.Written == 2, "the command to be written");

            calls.SayTick(11);
            calls.SayGoodbye();
            Await(() => transport.Inbound.Held == 1, "the goodbye to wait with the reader");
            Assert.That(transport.Goodbye?.Reason, Is.EqualTo(GoodbyeReason.Lagged), "the transport keeps a goodbye as soon as it reads it");
            Thread.Sleep(100);
            Assert.That(calls.HalfClosed, Is.False, "the transport answered a goodbye the session's queue had not taken");

            // Taking the frame makes room for the goodbye, which the same Poll applies.
            Assert.That(shard.Session.Poll(), Is.EqualTo(2), "the frame and the goodbye");
            Await(() => calls.HalfClosed, "the request half to be closed");
            Assert.That(shard.Session.LastGoodbye?.Reason, Is.EqualTo(GoodbyeReason.Lagged));
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(StreamEnd.Unavailable));
            Assert.That(shard.Session.Status, Is.EqualTo(SessionStatus.Disconnected));
            Assert.That(shard.Session.FellBehind, Is.False);
            Assert.That(waiting.IsCompleted, Is.False, "the command waits for the next stream");
        }

        /// <summary>
        /// A session that falls behind drops what waits, a goodbye the reader holds among it: the
        /// goodbye never reaches the session, and the stream ends as for any session that fell
        /// behind. The transport kept the goodbye, though, and a session the shard replaced ends as
        /// <see cref="SessionStatus.Superseded"/> all the same: it must not come back by itself and
        /// replace its successor.
        /// </summary>
        [TestCase(Frame.GoodbyeReason.Replaced, StreamEnd.Superseded, SessionStatus.Superseded)]
        [TestCase(Frame.GoodbyeReason.Lagged, StreamEnd.Unavailable, SessionStatus.Disconnected)]
        [TestCase(Frame.GoodbyeReason.Flooded, StreamEnd.Unavailable, SessionStatus.Disconnected)]
        public void AGoodbyeDroppedWithTheBacklogOfASessionThatFellBehindStillEndsAReplacedOne(
            Frame.GoodbyeReason reason, StreamEnd end, SessionStatus status)
        {
            TimeSpan maxAge = TimeSpan.FromMilliseconds(200);
            var calls = new GoodbyeCalls(reason);
            var shard = new CombatShard();
            shard.Session.InboundBudget = new InboundBudget(1, maxAge, 64);
            using var transport = new GrpcTransport(calls, GrpcSessionMode.Bidirectional);
            shard.Session.Connect(transport);
            GoLive(shard);
            Task<Result> waiting = shard.Combat.Attack(Ann, 1);

            // The game stops polling: a frame waits, and the goodbye after it waits with the reader.
            calls.SayTick(11);
            calls.SayGoodbye();
            Await(() => transport.Inbound.Held == 1, "the goodbye to wait with the reader");
            Await(() => shard.Session.InboundAge > maxAge, "the frame to wait longer than the budget allows");

            Assert.That(shard.Session.Poll(), Is.EqualTo(0), "nothing of what waited is applied");
            Assert.That(shard.Session.FellBehind, Is.True);
            Assert.That(shard.Session.LastGoodbye, Is.Null, "the session read a goodbye it dropped");
            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(end));
            Assert.That(shard.Session.Status, Is.EqualTo(status));
            Assert.That(shard.Session.MayReconnect, Is.EqualTo(end == StreamEnd.Unavailable));
            Assert.That(transport.Goodbye?.Reason, Is.EqualTo((GoodbyeReason)reason), "the transport keeps the goodbye it read");
            Assert.That(transport.Inbound.Held, Is.EqualTo(0), "the reader was let go");
            Assert.That(calls.HalfClosed, Is.False, "the transport answered a goodbye the session dropped");
            Assert.That(waiting.IsCompleted, Is.EqualTo(status == SessionStatus.Superseded));
            if (status == SessionStatus.Superseded)
            {
                Assert.That(waiting.Result.Code, Is.EqualTo(ResultCode.Superseded));
            }
        }

        [TestCase(GrpcSessionMode.Bidirectional, true)]
        [TestCase(GrpcSessionMode.ServerStreamAndUnary, true)]
        [TestCase(GrpcSessionMode.Bidirectional, false)]
        public void FallingBehindChecksForReplacementBeyondTheHeldFrame(GrpcSessionMode mode, bool replaced)
        {
            TimeSpan maxAge = TimeSpan.FromMilliseconds(200);
            var calls = new GoodbyeCalls(Frame.GoodbyeReason.Replaced);
            var shard = new CombatShard();
            shard.Session.InboundBudget = new InboundBudget(1, maxAge, 64);
            using var transport = new GrpcTransport(calls, mode);
            shard.Session.Connect(transport);
            GoLive(shard);
            Task<Result> waiting = shard.Combat.Attack(Ann, 1);

            calls.SayTick(11);
            calls.SayTick(12);
            calls.SayTick(13);
            if (replaced)
            {
                calls.SayGoodbye();
            }

            Await(() => transport.Inbound.Held == 1 && shard.Session.InboundAge > maxAge, "a stale backlog");
            Assert.That(transport.Goodbye, Is.Null);
            Await(() =>
            {
                Assert.That(shard.Session.Poll(), Is.Zero);
                return transport.IsClosed && shard.Session.LastStreamEnd != StreamEnd.None;
            }, "a bounded end even if the server stays silent");

            Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(replaced ? StreamEnd.Superseded : StreamEnd.Unavailable));
            Assert.That(shard.Session.MayReconnect, Is.EqualTo(!replaced));
            Assert.That(waiting.IsCompleted, Is.EqualTo(replaced));
            Assert.That(shard.Session.LastGoodbye, Is.Null);
        }

        private static void GoLive(CombatShard shard) => Await(
            () =>
            {
                shard.Session.Poll();
                return shard.Session.Status == SessionStatus.Live;
            },
            "the session to be live");

        private static Status? EndOf(string then)
        {
            switch (then)
            {
                case "unavailable":
                    return new Status(StatusCode.Unavailable, "a status that says the opposite");
                case "reset":
                    return new Status(StatusCode.Internal, "Error reading next message. HttpProtocolException: The HTTP/2 server reset the stream. HTTP/2 error code 'STREAM_CLOSED' (0x5).");
                default:
                    return Status.DefaultSuccess;
            }
        }

        private static void Await(Func<bool> condition, string what)
        {
            var clock = Stopwatch.StartNew();
            while (!condition())
            {
                if (clock.Elapsed > Patience)
                {
                    Assert.Fail("waited " + Patience.TotalSeconds + " s for: " + what);
                }

                Thread.Sleep(1);
            }
        }

        /// <summary>
        /// The calls of one session with a shard that accepts it, says goodbye when the test says so,
        /// and ends the stream once the client's half is closed (on <c>Open</c>) or at once (on
        /// <c>Subscribe</c>), with <see cref="EndsWith"/>, or never when that is null.
        /// </summary>
        private sealed class GoodbyeCalls : CallInvoker
        {
            private readonly object _gate = new object();
            private readonly Queue<byte[]> _messages = new Queue<byte[]>();
            private readonly SemaphoreSlim _arrived = new SemaphoreSlim(0);
            private readonly TaskCompletionSource<bool> _halfClosed =
                new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);

            private readonly byte[] _goodbye;
            private bool _open;

            public GoodbyeCalls(Frame.GoodbyeReason reason)
            {
                _goodbye = new Frame.ServerMessage { Goodbye = new Frame.Goodbye { Reason = reason, Message = "said by hand" } }.ToByteArray();
                Enqueue(new Frame.ServerMessage
                {
                    Hello = new Frame.ServerHello
                    {
                        ProtocolEpoch = CombatSchema.ProtocolEpoch,
                        SchemaHash = ByteString.CopyFrom(CombatSchema.SchemaHash),
                        StreamEpoch = 1,
                        Status = Frame.HelloStatus.Ok,
                        TickRate = 20,
                        ReconnectToken = ByteString.CopyFromUtf8("space-A"),
                    },
                }.ToByteArray());
                var baseline = new Frame.Baseline { Tick = 10 };
                baseline.Tables.Add(FakeShard.Health((Ann, 100, 100)));
                Enqueue(new Frame.ServerMessage { Baseline = baseline }.ToByteArray());
            }

            /// <summary>What the stream ends with after the goodbye; null: it never ends.</summary>
            public Status? EndsWith { get; set; } = Status.DefaultSuccess;

            /// <summary>What every Send ends with.</summary>
            public Status SendEndsWith { get; set; } = Status.DefaultSuccess;

            public event Action? Sent;

            public bool HelloSent { get; private set; }

            public bool HalfClosed => _halfClosed.Task.IsCompleted;

            public bool WrittenAfterHalfClose { get; private set; }

            public int Written { get; private set; }

            public void SayGoodbye() => Enqueue(_goodbye);

            public void SayTick(ulong tick) => Enqueue(new Frame.ServerMessage { Tick = new Frame.TickFrame { Tick = tick } }.ToByteArray());

            private void Enqueue(byte[] message)
            {
                lock (_gate)
                {
                    _messages.Enqueue(message);
                }

                _arrived.Release();
            }

            private byte[] Next()
            {
                lock (_gate)
                {
                    return _messages.Dequeue();
                }
            }

            public override AsyncDuplexStreamingCall<TRequest, TResponse> AsyncDuplexStreamingCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options)
            {
                _open = true;
                return new AsyncDuplexStreamingCall<TRequest, TResponse>(
                    new Requests<TRequest>(this),
                    new Responses<TResponse>(this, method.ResponseMarshaller),
                    Task.FromResult(new Metadata()),
                    () => Status.DefaultSuccess,
                    () => new Metadata(),
                    () => { });
            }

            public override AsyncServerStreamingCall<TResponse> AsyncServerStreamingCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options, TRequest request)
            {
                HelloSent = true;
                return new AsyncServerStreamingCall<TResponse>(
                    new Responses<TResponse>(this, method.ResponseMarshaller),
                    Task.FromResult(new Metadata()),
                    () => Status.DefaultSuccess,
                    () => new Metadata(),
                    () => { });
            }

            public override AsyncUnaryCall<TResponse> AsyncUnaryCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options, TRequest request)
            {
                Status status = SendEndsWith;
                Sent?.Invoke();

                Task<TResponse> response = status.StatusCode == StatusCode.OK
                    ? Task.FromResult(method.ResponseMarshaller.ContextualDeserializer(new Payload(Array.Empty<byte>())))
                    : Task.FromException<TResponse>(new RpcException(status));

                return new AsyncUnaryCall<TResponse>(
                    response, Task.FromResult(new Metadata()), () => status, () => new Metadata(), () => { });
            }

            public override TResponse BlockingUnaryCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options, TRequest request)
            {
                throw new NotSupportedException();
            }

            public override AsyncClientStreamingCall<TRequest, TResponse> AsyncClientStreamingCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options)
            {
                throw new NotSupportedException();
            }

            /// <summary>The bytes of one message, as gRPC hands them to a marshaller.</summary>
            private sealed class Payload : DeserializationContext
            {
                private readonly byte[] _bytes;

                public Payload(byte[] bytes)
                {
                    _bytes = bytes;
                }

                public override int PayloadLength => _bytes.Length;

                public override byte[] PayloadAsNewBuffer() => (byte[])_bytes.Clone();

                public override System.Buffers.ReadOnlySequence<byte> PayloadAsReadOnlySequence() =>
                    new System.Buffers.ReadOnlySequence<byte>(_bytes);
            }

            /// <summary>The client's half of an <c>Open</c> stream: counts what is written, and when it is closed.</summary>
            private sealed class Requests<T> : IClientStreamWriter<T>
            {
                private readonly GoodbyeCalls _calls;

                public Requests(GoodbyeCalls calls)
                {
                    _calls = calls;
                }

                public WriteOptions? WriteOptions { get; set; }

                public Task WriteAsync(T message)
                {
                    if (_calls.HalfClosed)
                    {
                        _calls.WrittenAfterHalfClose = true;
                        throw new InvalidOperationException("a write after the request half was closed");
                    }

                    _calls.HelloSent = true;
                    _calls.Written++;
                    return Task.CompletedTask;
                }

                public Task CompleteAsync()
                {
                    _calls._halfClosed.TrySetResult(true);
                    return Task.CompletedTask;
                }
            }

            /// <summary>The shard's half: the messages as they arrive, and after the goodbye the end.</summary>
            private sealed class Responses<T> : IAsyncStreamReader<T>
            {
                private readonly GoodbyeCalls _calls;
                private readonly Marshaller<T> _marshaller;
                private bool _saidGoodbye;
                private T _current = default!;

                public Responses(GoodbyeCalls calls, Marshaller<T> marshaller)
                {
                    _calls = calls;
                    _marshaller = marshaller;
                }

                public T Current => _current;

                public async Task<bool> MoveNext(CancellationToken cancellationToken)
                {
                    if (!_saidGoodbye)
                    {
                        await _calls._arrived.WaitAsync(cancellationToken).ConfigureAwait(false);
                        byte[] message = _calls.Next();
                        _saidGoodbye = ReferenceEquals(message, _calls._goodbye);
                        _current = _marshaller.ContextualDeserializer(new Payload(message));
                        return true;
                    }

                    // An Open stream ends once the client has closed its half; Subscribe has none.
                    if (_calls._open)
                    {
                        await _calls._halfClosed.Task.WaitAsync(cancellationToken).ConfigureAwait(false);
                    }

                    Status? end = _calls.EndsWith;
                    if (end == null)
                    {
                        await Task.Delay(Timeout.Infinite, cancellationToken).ConfigureAwait(false);
                        return false;
                    }

                    if (end.Value.StatusCode == StatusCode.OK)
                    {
                        return false;
                    }

                    throw new RpcException(end.Value);
                }
            }
        }
    }
}
