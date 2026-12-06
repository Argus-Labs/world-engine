using System;
using System.Diagnostics;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Core;
using NUnit.Framework;
using Shard.Combat;
using WorldEngine.Cardinal.Grpc;

namespace WorldEngine.Cardinal.Tests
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
                // A Send that ends OK took the commands. One that ends "cancelled" was cancelled by
                // the transport, whose stream had ended first. "Failed precondition" is below.
                if (code == StatusCode.OK || code == StatusCode.Cancelled || code == StatusCode.FailedPrecondition)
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
                Sent?.Invoke();

                Task<TResponse> response = status.StatusCode == StatusCode.OK
                    ? Task.FromResult(method.ResponseMarshaller.Deserializer(Array.Empty<byte>()))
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
