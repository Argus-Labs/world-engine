using System;
using System.Runtime.CompilerServices;
using System.IO;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    public sealed class FlushCancellationTests
    {
        private static readonly CommandType<int> Command = new CommandType<int>(
            301u, "test.Command", (ref MsgPackReader r) => r.ReadInt32(),
            (MsgPackWriter w, in int v) => w.WriteInt64(v));
        private static readonly WorldSchema Schema = new WorldSchema(
            4u, "hash-v1", 1UL, Array.Empty<string>(), new ITypeDescriptor[] { Command });

        private sealed class ControlledTransport : ITransport
        {
            public readonly FakeTransport Inner = new FakeTransport();
            public Func<CancellationToken, Task>? BeforeSend;
            public event Action<byte[]>? MessageReceived
            {
                add => Inner.MessageReceived += value;
                remove => Inner.MessageReceived -= value;
            }
            public event Action<StreamEnd>? Closed
            {
                add => Inner.Closed += value;
                remove => Inner.Closed -= value;
            }
            public Task ConnectAsync(Uri uri, CancellationToken ct = default) => Inner.ConnectAsync(uri, ct);
            public async Task SendAsync(ReadOnlyMemory<byte> payload, CancellationToken ct = default)
            {
                ct.ThrowIfCancellationRequested();
                if (BeforeSend != null) await BeforeSend(ct);
                await Inner.SendAsync(payload, ct);
            }
            public Task CloseAsync(int code = 1000, string reason = "", CancellationToken ct = default)
                => Inner.CloseAsync(code, reason, ct);
            public void Dispose() => Inner.Dispose();
        }

        private static async Task<ShardSession> Connect(ControlledTransport tr, int batchSize = 256, ShardSession? existing = null)
        {
            var session = existing ?? new ShardSession(Schema);
            await session.ConnectAsync("ws://localhost/ws", new ConnectOptions
            {
                Transport = tr, MaxCommandBatchSize = batchSize,
            });
            tr.Inner.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));
            tr.Inner.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(0, false)));
            session.Poll();
            return session;
        }

        private static ulong[] Sequences(ControlledTransport tr) => WireFrameHelper.DecodeBatchSeqs(tr.Inner.Sent).ToArray();

        private static async Task Reply(ShardSession session, ControlledTransport tr, params Task<Result>[] commands)
        {
            tr.Inner.Deliver(WireFrameHelper.TickFrame(1, false, null, WireFrameHelper.OwnBlock(
                replies: Enumerable.Range(1, commands.Length).Select(i => ((ulong)i, ReplyCode.Ok, "")).ToArray())));
            session.Poll();
            foreach (var command in commands)
            {
                Assert.That(command.IsCompleted, Is.True);
                Assert.That((await command).Ok, Is.True);
            }
            Assert.That(session.PendingCommands, Is.Zero);
            Assert.That(session.Status, Is.EqualTo(SessionStatus.Live));
        }

        [Test]
        public async Task PreCanceledFlushRetainsCommandForRetry()
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            var command = session.Send(Command, 7);
            using var cts = new CancellationTokenSource();
            cts.Cancel();
            Assert.CatchAsync<OperationCanceledException>(async () => await session.FlushCommandsAsync(cts.Token));
            Assert.That(Sequences(tr), Is.Empty);
            Assert.That(session.PendingCommands, Is.EqualTo(1));
            await session.FlushCommandsAsync();
            var next = session.Send(Command, 8);
            await session.FlushCommandsAsync();
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1, 2 }));
            await Reply(session, tr, command, next);
        }

        [Test]
        public async Task CancellationWhileWaitingRetainsChunkAndOverlappingFlushDoesNotDuplicate()
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            var command = session.Send(Command, 7);
            using var gate = new SemaphoreSlim(0);
            using var cts = new CancellationTokenSource();
            int entries = 0;
            tr.BeforeSend = ct => { Interlocked.Increment(ref entries); return gate.WaitAsync(ct); };
            Task flush = session.FlushCommandsAsync(cts.Token);
            Assert.That(flush.IsCompleted, Is.False);
            Task retry = session.FlushCommandsAsync();
            Assert.That(retry.IsCompleted, Is.False);
            Assert.That(entries, Is.EqualTo(1));
            cts.Cancel();
            Assert.CatchAsync<OperationCanceledException>(async () => await flush);
            gate.Release(2);
            await retry.WaitAsync(TimeSpan.FromSeconds(5));
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1 }));
            await Reply(session, tr, command);
        }

        [TestCase(false)]
        [TestCase(true)]
        public async Task MultiChunkFlushAwaitsEveryChunkAndRetriesOnlyUnsentCommands(bool cancel)
        {
            var tr = new ControlledTransport();
            double ms = 0;
            using var session = await Connect(tr, 2, new ShardSession(Schema, () => ms));
            session.SimulateLatency(100, 0);
            var commands = Enumerable.Range(0, 5).Select(i => session.Send(Command, i)).ToArray();
            using var gate = new SemaphoreSlim(0);
            using var cts = new CancellationTokenSource();
            var entered = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            int sends = 0;
            tr.BeforeSend = ct =>
            {
                if (++sends != 2) return Task.CompletedTask;
                entered.TrySetResult(true);
                return gate.WaitAsync(ct);
            };
            ms = 200;
            Task flush = session.FlushCommandsAsync(cts.Token);
            await entered.Task.WaitAsync(TimeSpan.FromSeconds(5));
            Assert.That(flush.IsCompleted, Is.False);
            if (cancel)
            {
                cts.Cancel();
                Assert.CatchAsync<OperationCanceledException>(async () => await flush);
                tr.BeforeSend = null;
                await session.FlushCommandsAsync();
            }
            else
            {
                gate.Release();
                await flush.WaitAsync(TimeSpan.FromSeconds(5));
            }
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1, 2, 3, 4, 5 }));
            Assert.That(tr.Inner.Sent.Count, Is.EqualTo(4));
            await Reply(session, tr, commands);
        }

        [TestCase(false)]
        [TestCase(true)]
        public async Task AsyncFlushConsumesTransportErrorsAndPollCompletesPending(bool cancellation)
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            var command = session.Send(Command, 7);
            int calls = 0;
            tr.BeforeSend = ct =>
            {
                calls++;
                return Task.FromException(cancellation ? new OperationCanceledException() : new IOException("send failed"));
            };
            await session.FlushCommandsAsync();
            Assert.That(calls, Is.EqualTo(1));
            Assert.That(session.CommandBytes, Is.Zero);
            Assert.That(session.PendingCommands, Is.EqualTo(1));
            tr.Inner.SimulateClose(WebSocketCloseCodes.Abnormal);
            session.Poll();
            Assert.That((await command).Ok, Is.False);
            Assert.That(session.PendingCommands, Is.Zero);
            Assert.That(session.Status, Is.EqualTo(SessionStatus.Disconnected));
        }

        [MethodImpl(MethodImplOptions.NoInlining)]
        private static async Task ExerciseSynchronousFlushError(bool cancellation)
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            _ = session.Send(Command, 7);
            var failed = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            int calls = 0;
            tr.BeforeSend = async ct =>
            {
                Interlocked.Increment(ref calls);
                await failed.Task;
                if (cancellation) throw new OperationCanceledException("flush-unobserved-test");
                throw new IOException("flush-unobserved-test");
            };
            session.FlushCommands();
            failed.SetResult(true);
            // This queued request completes only after the fire-and-forget send has settled.
            await session.FlushCommandsAsync().WaitAsync(TimeSpan.FromSeconds(5));
            Assert.That(calls, Is.EqualTo(2));
        }

        [TestCase(false)]
        [TestCase(true)]
        public async Task SynchronousFlushDoesNotRaiseUnobservedTaskException(bool cancellation)
        {
            int unobserved = 0;
            void OnUnobserved(object? sender, UnobservedTaskExceptionEventArgs args)
            {
                if (args.Exception.Flatten().InnerExceptions.Any(e => e.Message == "flush-unobserved-test"))
                    Interlocked.Increment(ref unobserved);
            }
            TaskScheduler.UnobservedTaskException += OnUnobserved;
            try
            {
                await ExerciseSynchronousFlushError(cancellation);
                GC.Collect();
                GC.WaitForPendingFinalizers();
                GC.Collect();
                Assert.That(unobserved, Is.Zero);
            }
            finally { TaskScheduler.UnobservedTaskException -= OnUnobserved; }
        }

        [Test]
        public async Task NonCanceledOverlappingFlushesSendEachCommandOnce()
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            var command = session.Send(Command, 7);
            using var gate = new SemaphoreSlim(0);
            int calls = 0;
            tr.BeforeSend = ct => { Interlocked.Increment(ref calls); return gate.WaitAsync(ct); };
            Task first = session.FlushCommandsAsync();
            Task second = session.FlushCommandsAsync();
            Assert.That(calls, Is.EqualTo(1));
            Assert.That(second.IsCompleted, Is.False);
            gate.Release(2);
            await Task.WhenAll(first, second).WaitAsync(TimeSpan.FromSeconds(5));
            Assert.That(calls, Is.EqualTo(1));
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1 }));
            await Reply(session, tr, command);
        }

        [Test]
        public async Task CancelingQueuedFlushDoesNotCancelActiveSend()
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            var command = session.Send(Command, 7);
            using var gate = new SemaphoreSlim(0);
            using var cancel = new CancellationTokenSource();
            int calls = 0;
            tr.BeforeSend = ct => { Interlocked.Increment(ref calls); return gate.WaitAsync(ct); };
            Task first = session.FlushCommandsAsync();
            Task second = session.FlushCommandsAsync(cancel.Token);
            Assert.That(calls, Is.EqualTo(1));
            cancel.Cancel();
            var error = Assert.CatchAsync<OperationCanceledException>(async () => await second);
            Assert.That(error!.CancellationToken, Is.EqualTo(cancel.Token));
            Assert.That(first.IsCompleted, Is.False);
            gate.Release();
            await first.WaitAsync(TimeSpan.FromSeconds(5));
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1 }));
            await Reply(session, tr, command);
        }

        [Test]
        public async Task ReconnectedSessionIsIndependentOfStalledUnownedTransport()
        {
            var old = new ControlledTransport();
            using var session = await Connect(old);
            var stall = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            old.BeforeSend = ct => stall.Task;
            var abandoned = session.Send(Command, 7);
            Task oldFlush = session.FlushCommandsAsync();
            try
            {
                session.SimulateDisconnect();
                session.Poll();
                Assert.That((await abandoned).Ok, Is.False);
                var next = new ControlledTransport();
                await Connect(next, existing: session);
                var command = session.Send(Command, 8);
                await session.FlushCommandsAsync().WaitAsync(TimeSpan.FromSeconds(5));
                Assert.That(oldFlush.IsCompleted, Is.False);
                Assert.That(Sequences(next), Is.EqualTo(new ulong[] { 1 }));
                await Reply(session, next, command);
            }
            finally
            {
                stall.TrySetResult(true);
                await oldFlush.WaitAsync(TimeSpan.FromSeconds(5));
            }
        }

        [Test]
        public async Task TransportErrorStopsMultiChunkFlushWithoutDiscardingOrCountingCommands()
        {
            double ms = 0;
            var tr = new ControlledTransport();
            using var session = await Connect(tr, 2, new ShardSession(Schema, () => ms));
            session.SimulateLatency(100, 0);
            var commands = Enumerable.Range(0, 5).Select(i => session.Send(Command, i)).ToArray();
            ms = 200;
            int calls = 0;
            tr.BeforeSend = ct => { calls++; throw new IOException("send failed"); };
            await session.FlushCommandsAsync();
            Assert.That(calls, Is.EqualTo(1));
            Assert.That(session.CommandBytes, Is.Zero);
            Assert.That(session.PendingCommands, Is.EqualTo(5));
            Assert.That(Sequences(tr), Is.Empty);
            tr.BeforeSend = null;
            await session.FlushCommandsAsync();
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1, 2, 3, 4, 5 }));
            await Reply(session, tr, commands);
        }

        [Test]
        public async Task AutomaticFlushBatchesBurstWhileEarlierSendIsInFlight()
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr, 2);
            // Completing this source inline settles the entire automatic flush, including
            // its finally block, before we inspect the remaining partial batch.
            var gate = new TaskCompletionSource<bool>();
            int calls = 0;
            tr.BeforeSend = ct => { calls++; return gate.Task; };
            var commands = Enumerable.Range(0, 7).Select(i => session.Send(Command, i)).ToArray();
            Assert.That(calls, Is.EqualTo(1));
            gate.SetResult(true);
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1, 2, 3, 4, 5, 6 }));
            Assert.That(calls, Is.EqualTo(3));
            session.Poll();
            await session.FlushCommandsAsync().WaitAsync(TimeSpan.FromSeconds(5));
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1, 2, 3, 4, 5, 6, 7 }));
            await Reply(session, tr, commands);
        }

        [TestCase(false)]
        [TestCase(true)]
        public async Task AutomaticFlushAllowsAnotherThreadToReserveAFlushDuringTransportSend(bool followUp)
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr, 2);
            var gate = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            var probed = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            Task? probe = null;
            bool lockFree = false;
            int calls = 0;
            tr.BeforeSend = ct =>
            {
                if (Interlocked.Increment(ref calls) == 1 && followUp) return gate.Task;
                // The worker only reserves a flush, without awaiting its send. This must
                // finish even while the transport's synchronous SendAsync entry is active.
                probe = Task.Run(() => { _ = session.FlushCommandsAsync(); });
                lockFree = probe.Wait(TimeSpan.FromSeconds(2));
                probed.TrySetResult(true);
                return Task.CompletedTask;
            };
            var commands = Enumerable.Range(0, followUp ? 4 : 2).Select(i => session.Send(Command, i)).ToArray();
            gate.TrySetResult(true);
            await probed.Task.WaitAsync(TimeSpan.FromSeconds(5));
            await probe!.WaitAsync(TimeSpan.FromSeconds(5));
            // Assert outside the transport callback: send failures are intentionally consumed.
            Assert.That(lockFree, Is.True);
            await session.FlushCommandsAsync().WaitAsync(TimeSpan.FromSeconds(5));
            Assert.That(calls, Is.EqualTo(followUp ? 2 : 1));
            Assert.That(Sequences(tr), Is.EqualTo(Enumerable.Range(1, commands.Length).Select(i => (ulong)i)));
            await Reply(session, tr, commands);
        }

        [TestCase(false)]
        [TestCase(true)]
        public async Task SecondChunkFailureCountsOnlyFirstChunkAndRetainsTheRest(bool retry)
        {
            double ms = 0;
            var tr = new ControlledTransport();
            using var session = await Connect(tr, 2, new ShardSession(Schema, () => ms));
            session.SimulateLatency(100, 0);
            var commands = Enumerable.Range(0, 5).Select(i => session.Send(Command, i)).ToArray();
            ms = 200;
            int calls = 0;
            tr.BeforeSend = ct =>
            {
                if (++calls >= 2) throw new IOException("second chunk failed");
                return Task.CompletedTask;
            };
            await session.FlushCommandsAsync();
            Assert.That(calls, Is.EqualTo(2));
            Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1, 2 }));
            Assert.That(session.CommandBytes, Is.EqualTo(tr.Inner.Sent[1].Length));
            Assert.That(session.PendingCommands, Is.EqualTo(5));
            if (retry)
            {
                tr.BeforeSend = null;
                await session.FlushCommandsAsync();
                Assert.That(Sequences(tr), Is.EqualTo(new ulong[] { 1, 2, 3, 4, 5 }));
                Assert.That(session.CommandBytes, Is.EqualTo(tr.Inner.Sent.Skip(1).Sum(f => (long)f.Length)));
                await Reply(session, tr, commands);
            }
            else
            {
                tr.Inner.SimulateClose(WebSocketCloseCodes.Abnormal);
                session.Poll();
                Assert.That(session.PendingCommands, Is.Zero);
                Assert.That(session.CommandBytes, Is.EqualTo(tr.Inner.Sent[1].Length));
                foreach (Task<Result> command in commands)
                {
                    Assert.That(command.IsCompleted, Is.True);
                    Assert.That((await command).Ok, Is.False);
                }
            }
        }

        [Test]
        public async Task CallerCancellationNormalizesNonCancellationTransportError()
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            var command = session.Send(Command, 7);
            using var cancel = new CancellationTokenSource();
            tr.BeforeSend = ct => { cancel.Cancel(); throw new IOException("socket aborted"); };
            var error = Assert.CatchAsync<OperationCanceledException>(async () => await session.FlushCommandsAsync(cancel.Token));
            Assert.That(error!.CancellationToken, Is.EqualTo(cancel.Token));
            Assert.That(session.CommandBytes, Is.Zero);
            tr.BeforeSend = null;
            await session.FlushCommandsAsync();
            await Reply(session, tr, command);
        }
    }
}
