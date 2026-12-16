using System;
using System.Diagnostics;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Core;
using NUnit.Framework;
using Shard.Combat;
using WorldEngine.World.Grpc;

namespace WorldEngine.World.Tests
{
    /// <summary>
    /// What the status a session's stream ends with means for the session: the table under "How a
    /// stream ends" in FRAME.md, status by status, on calls that end as the test says. The Go
    /// client's transport.EndOf holds the same table, and its TestEndOfEveryStatus the same rows.
    /// </summary>
    public class GrpcTransportEndTests
    {
        private static readonly TimeSpan Patience = TimeSpan.FromSeconds(20);

        // ClientMessage{command: Command{seq: 1, type_id: 1}}
        private static readonly byte[] Command = { 0x12, 0x04, 0x08, 0x01, 0x10, 0x01 };

        // ClientMessage{hello: ClientHello{protocol_epoch: 1}}
        private static readonly byte[] Hello = { 0x0a, 0x02, 0x08, 0x01 };

        private static readonly (StatusCode Code, StreamEnd End)[] Ends =
        {
            (StatusCode.OK, StreamEnd.Closed),
            (StatusCode.Cancelled, StreamEnd.Closed),
            (StatusCode.Unknown, StreamEnd.Closed),
            (StatusCode.InvalidArgument, StreamEnd.Failed),
            (StatusCode.DeadlineExceeded, StreamEnd.Closed),
            (StatusCode.NotFound, StreamEnd.Failed),
            (StatusCode.AlreadyExists, StreamEnd.Closed),
            (StatusCode.PermissionDenied, StreamEnd.Failed),
            (StatusCode.ResourceExhausted, StreamEnd.Failed),
            (StatusCode.FailedPrecondition, StreamEnd.Failed),
            (StatusCode.Aborted, StreamEnd.Superseded),
            (StatusCode.OutOfRange, StreamEnd.Closed),
            (StatusCode.Unimplemented, StreamEnd.Failed),
            (StatusCode.Internal, StreamEnd.Closed),
            (StatusCode.Unavailable, StreamEnd.Unavailable),
            (StatusCode.DataLoss, StreamEnd.Closed),
            (StatusCode.Unauthenticated, StreamEnd.Failed),
        };

        [SetUp]
        public void OffTheTestsContext() => SynchronizationContext.SetSynchronizationContext(null);

        [Test]
        public void EveryStatusThereIsHasARow()
        {
            Assert.That(Ends.Select(row => row.Code), Is.EquivalentTo(Enum.GetValues<StatusCode>()));
        }

        /// <summary>
        /// A stream that ends as soon as it has begun, as one the shard refuses does: the session
        /// reports the end the table names, and says whether a new stream may follow by itself.
        /// </summary>
        [TestCase(GrpcSessionMode.Bidirectional)]
        [TestCase(GrpcSessionMode.ServerStreamAndUnary)]
        public void TheStatusAStreamEndsWithSaysWhetherANewOneMayFollow(GrpcSessionMode mode)
        {
            foreach ((StatusCode code, StreamEnd end) in Ends)
            {
                var calls = new EndingCalls();
                calls.EndTheStream(new Status(code, "said the shard"));

                var shard = new CombatShard();
                using var transport = new GrpcTransport(calls, mode);
                shard.Session.Connect(transport);
                Await(
                    () =>
                    {
                        shard.Session.Poll();
                        return shard.Session.Status != SessionStatus.Connecting;
                    },
                    "the end of a stream that ends \"" + code + "\"");

                Assert.That(transport.End, Is.EqualTo(end), code.ToString());
                Assert.That(transport.EndStatus.StatusCode, Is.EqualTo(code));
                Assert.That(shard.Session.LastStreamEnd, Is.EqualTo(end), code.ToString());
                Assert.That(
                    shard.Session.Status,
                    Is.EqualTo(end == StreamEnd.Superseded ? SessionStatus.Superseded : SessionStatus.Disconnected),
                    code.ToString());
                Assert.That(
                    shard.Session.MayReconnect, Is.EqualTo(end == StreamEnd.Closed || end == StreamEnd.Unavailable), code.ToString());

                // The reason the shard gave is the application's to show.
                if (code != StatusCode.OK)
                {
                    Assert.That(transport.EndStatus.Detail, Is.EqualTo("said the shard"), code.ToString());
                }
            }
        }

        /// <summary>
        /// A Send the shard refuses ends the session's stream for the client with the same status,
        /// which means the same.
        /// </summary>
        [Test]
        public void TheStatusASendEndsWithMeansTheSame()
        {
            foreach ((StatusCode code, StreamEnd end) in Ends)
            {
                // A Send that ends OK took the commands. "Failed precondition" is below.
                // A remote cancellation is independent of the still-open Subscribe.
                if (code == StatusCode.OK || code == StatusCode.FailedPrecondition)
                {
                    continue;
                }

                var calls = new EndingCalls { SendEndsWith = new Status(code, "said the shard") };
                using var transport = new GrpcTransport(calls, GrpcSessionMode.ServerStreamAndUnary);
                transport.Send(Hello);
                transport.Send(Command);
                Await(() => transport.IsClosed, "the end of a stream whose Send ended \"" + code + "\"");

                Assert.That(transport.End, Is.EqualTo(end), code.ToString());
                Assert.That(transport.EndStatus.StatusCode, Is.EqualTo(code));
                Assert.That(transport.EndStatus.Detail, Is.EqualTo("said the shard"), code.ToString());
            }
        }

        /// <summary>
        /// "Failed precondition" from Send says that the shard holds no session the commands are
        /// for: the stream is ending, and what it ends with says what the client may do.
        /// </summary>
        [Test]
        public void ASendWithNoSessionLeavesTheEndToTheStream()
        {
            var noSession = new Status(StatusCode.FailedPrecondition, "the caller has no session open");

            // A newer session of the identity replaced this one: the stream ends "aborted".
            {
                var calls = new EndingCalls { SendEndsWith = noSession };
                calls.Sent += () => calls.EndTheStream(new Status(StatusCode.Aborted, "a newer session replaced this one"));

                using var transport = new GrpcTransport(calls, GrpcSessionMode.ServerStreamAndUnary);
                transport.Send(Hello);
                transport.Send(Command);
                Await(() => transport.IsClosed, "the end of a stream a newer session replaced");

                Assert.That(transport.End, Is.EqualTo(StreamEnd.Superseded));
                Assert.That(transport.EndStatus.StatusCode, Is.EqualTo(StatusCode.Aborted));
            }

            // A stream that says nothing, of a shard that forgot the session: a new stream may follow.
            {
                var calls = new EndingCalls { SendEndsWith = noSession };

                using var transport = new GrpcTransport(calls, GrpcSessionMode.ServerStreamAndUnary);
                transport.Send(Hello);
                transport.Send(Command);
                Await(() => transport.IsClosed, "the end of a stream whose shard has no session for it");

                Assert.That(transport.End, Is.EqualTo(StreamEnd.Closed));
                Assert.That(transport.EndStatus.StatusCode, Is.EqualTo(StatusCode.FailedPrecondition));
            }
        }

        [TestCase("cancelled", false)]
        [TestCase("invalid", false)]
        [TestCase("io", false)]
        [TestCase("cancellation", false)]
        [TestCase("cancelled", true)]
        [TestCase("invalid", true)]
        [TestCase("io", true)]
        [TestCase("cancellation", true)]
        public async Task AnIndependentSendFailureAllowsReconnect(string failure, bool synchronous)
        {
            Exception error = failure switch
            {
                "cancelled" => new RpcException(new Status(StatusCode.Cancelled, "remote cancellation")),
                "invalid" => new InvalidOperationException("send failed"),
                "io" => new System.IO.IOException("send failed"),
                _ => new OperationCanceledException("independent cancellation"),
            };
            var calls = new EndingCalls
            {
                SendFailure = _ => synchronous ? throw error : Task.FromException(error),
            };
            var shard = new CombatShard();
            using var transport = new GrpcTransport(calls, GrpcSessionMode.ServerStreamAndUnary);
            shard.Session.Connect(transport);
            transport.Send(Command);
            Await(() => transport.IsClosed, "independent unary failure closing Subscribe");
            shard.Session.Poll();

            Assert.That(transport.End, Is.EqualTo(StreamEnd.Closed));
            Assert.That(transport.EndStatus.StatusCode,
                Is.EqualTo(failure == "cancelled" ? StatusCode.Cancelled : StatusCode.Unknown));
            Assert.That(shard.Session.MayReconnect, Is.True);

            // A new transport can send commands; the closed one accepts no further work.
            var recovered = new EndingCalls();
            using var next = new GrpcTransport(recovered, GrpcSessionMode.ServerStreamAndUnary);
            shard.Session.Connect(next);
            next.Send(Command);
            Await(() => recovered.SendCount == 1, "commands on the replacement transport");
            transport.Send(Command);
            await Task.Delay(100);
            Assert.That(calls.SendCount, Is.EqualTo(1));
        }

        [TestCase(StatusCode.Unavailable)]
        [TestCase(StatusCode.Cancelled)]
        public async Task ARefusedSendDoesNotSendCommandsQueuedWhileItWasInFlight(StatusCode code)
        {
            var response = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
            var calls = new EndingCalls { SendFailure = _ => response.Task };
            using var transport = new GrpcTransport(calls, GrpcSessionMode.ServerStreamAndUnary);
            transport.Send(Hello);
            transport.Send(Command);
            Await(() => calls.SendCount == 1, "the first Send");
            transport.Send(Command);
            response.SetException(new RpcException(new Status(code, "refused")));
            Await(() => transport.IsClosed, "refusal closing the transport");
            await Task.Delay(100);
            Assert.That(calls.SendCount, Is.EqualTo(1), "no Send after refusal finishes");
            Assert.That(transport.EndStatus.StatusCode, Is.EqualTo(code));
        }

        [TestCase("close", false)]
        [TestCase("dispose", false)]
        [TestCase("overflow", false)]
        [TestCase("close", true)]
        [TestCase("dispose", true)]
        [TestCase("overflow", true)]
        public void LocalCancellationKeepsItsOwnEnd(string action, bool rpcCancellation)
        {
            var cancelled = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
            var calls = new EndingCalls
            {
                SendFailure = async token =>
                {
                    try
                    {
                        await Task.Delay(Timeout.Infinite, token);
                    }
                    catch (OperationCanceledException)
                    {
                        cancelled.TrySetResult();
                        if (rpcCancellation)
                        {
                            throw new RpcException(new Status(StatusCode.Cancelled, "local unary cancellation"));
                        }

                        throw;
                    }
                },
            };
            using var transport = new GrpcTransport(calls, GrpcSessionMode.ServerStreamAndUnary);
            transport.Send(Hello);
            transport.Send(Command);
            Await(() => calls.SendCount == 1, "an in-flight Send");
            transport.Send(Command);
            if (action == "close")
            {
                transport.Close();
            }
            else if (action == "dispose")
            {
                transport.Dispose();
            }
            else
            {
                ((IBacklogDrain)transport).DrainAfterOverflow();
            }

            Await(() => cancelled.Task.IsCompleted && transport.IsClosed, "local cancellation ending both calls");
            Assert.That(transport.End, Is.EqualTo(StreamEnd.Closed));
            Assert.That(transport.EndStatus.StatusCode, Is.EqualTo(StatusCode.Cancelled));
            Assert.That(transport.EndStatus.Detail, Is.Not.EqualTo("local unary cancellation"));
            Assert.That(calls.SendCount, Is.EqualTo(1));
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
        /// The calls of one session, which end as the test says: the session's stream when the test
        /// ends it, and every Send at once.
        /// </summary>
        private sealed class EndingCalls : CallInvoker
        {
            private readonly TaskCompletionSource<Status> _stream =
                new TaskCompletionSource<Status>(TaskCreationOptions.RunContinuationsAsynchronously);

            /// <summary>What every Send ends with.</summary>
            public Status SendEndsWith { get; set; } = Status.DefaultSuccess;

            private int _sendCount;
            public int SendCount => Volatile.Read(ref _sendCount);
            public Func<CancellationToken, Task>? SendFailure { get; set; }

            /// <summary>Raised when a Send has been made, before it ends.</summary>
            public event Action? Sent;

            /// <summary>Ends the session's stream with the status, now or as soon as it begins.</summary>
            public void EndTheStream(Status status) => _stream.TrySetResult(status);

            public override AsyncDuplexStreamingCall<TRequest, TResponse> AsyncDuplexStreamingCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options)
            {
                return new AsyncDuplexStreamingCall<TRequest, TResponse>(
                    new Requests<TRequest>(),
                    new Responses<TResponse>(_stream.Task),
                    Task.FromResult(new Metadata()),
                    () => Status.DefaultSuccess,
                    () => new Metadata(),
                    () => { });
            }

            public override AsyncServerStreamingCall<TResponse> AsyncServerStreamingCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options, TRequest request)
            {
                return new AsyncServerStreamingCall<TResponse>(
                    new Responses<TResponse>(_stream.Task),
                    Task.FromResult(new Metadata()),
                    () => Status.DefaultSuccess,
                    () => new Metadata(),
                    () => { });
            }

            public override AsyncUnaryCall<TResponse> AsyncUnaryCall<TRequest, TResponse>(
                Method<TRequest, TResponse> method, string? host, CallOptions options, TRequest request)
            {
                Status status = SendEndsWith;
                Interlocked.Increment(ref _sendCount);
                Sent?.Invoke();

                Task<TResponse> response = SendFailure != null
                    ? FailSend<TResponse>(options.CancellationToken)
                    : status.StatusCode == StatusCode.OK
                    ? Task.FromResult(method.ResponseMarshaller.Deserializer(Array.Empty<byte>()))
                    : Task.FromException<TResponse>(new RpcException(status));

                return new AsyncUnaryCall<TResponse>(
                    response, Task.FromResult(new Metadata()), () => status, () => new Metadata(), () => { });
            }

            private Task<T> FailSend<T>(CancellationToken token)
            {
                // Invoke outside the async helper to exercise synchronous interceptor failures too.
                Task failure = SendFailure!(token);
                return AwaitFailure<T>(failure);
            }

            private static async Task<T> AwaitFailure<T>(Task failure)
            {
                await failure.ConfigureAwait(false);
                throw new InvalidOperationException("the test Send must fail");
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

            /// <summary>The client's half of a stream: what is written to it goes nowhere.</summary>
            private sealed class Requests<T> : IClientStreamWriter<T>
            {
                public WriteOptions? WriteOptions { get; set; }

                public Task WriteAsync(T message) => Task.CompletedTask;

                public Task CompleteAsync() => Task.CompletedTask;
            }

            /// <summary>The shard's half of a stream: no message, and then the status it ends with.</summary>
            private sealed class Responses<T> : IAsyncStreamReader<T>
            {
                private readonly Task<Status> _end;

                public Responses(Task<Status> end)
                {
                    _end = end;
                }

                public T Current => throw new InvalidOperationException("the stream has no message");

                public async Task<bool> MoveNext(CancellationToken cancellationToken)
                {
                    Status status = await _end.WaitAsync(cancellationToken).ConfigureAwait(false);
                    if (status.StatusCode == StatusCode.OK)
                    {
                        return false;
                    }

                    throw new RpcException(status);
                }
            }
        }
    }
}
