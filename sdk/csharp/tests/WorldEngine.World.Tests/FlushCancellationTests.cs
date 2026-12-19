using System;
using System.Collections.Generic;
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

        private static async Task<ShardSession> Connect(ControlledTransport tr, int batchSize = 256)
        {
            var session = new ShardSession(Schema);
            await session.ConnectAsync("ws://localhost/ws", new ConnectOptions
            {
                Transport = tr, MaxCommandBatchSize = batchSize,
            });
            tr.Inner.Deliver(WireFrameHelper.ServerHello(HelloStatus.Ok));
            tr.Inner.Deliver(WireFrameHelper.BaselineFrame(WireFrameHelper.BaselineBody(0, false)));
            session.Poll();
            return session;
        }

        private static ulong[] Sequences(ControlledTransport tr)
        {
            var seqs = new List<ulong>();
            foreach (byte[] frame in tr.Inner.Sent.Skip(1))
            {
                var r = new MsgPackReader(frame);
                Assert.That(r.ReadArrayHeader(), Is.EqualTo(2));
                Assert.That(r.ReadUInt32(), Is.EqualTo(2));
                int count = r.ReadArrayHeader();
                for (int i = 0; i < count; i++)
                {
                    Assert.That(r.ReadArrayHeader(), Is.EqualTo(3));
                    seqs.Add(r.ReadUInt64());
                    Assert.That(r.ReadUInt32(), Is.EqualTo(Command.TypeId));
                    r.ReadBytesSpan();
                }
            }
            return seqs.ToArray();
        }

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
            tr.BeforeSend = ct => gate.WaitAsync(ct);
            Task flush = session.FlushCommandsAsync(cts.Token);
            Assert.That(flush.IsCompleted, Is.False);
            Task retry = session.FlushCommandsAsync();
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
            using var session = await Connect(tr, 2);
            // Artificial upload delay accumulates enough commands to require several chunks.
            session.SimulateLatency(100000, 0);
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
            // Move delayed commands into the batch without flushing them yet.
            session.SimulateLatency(100000, 0);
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
        public async Task SynchronousFlushObservesTransportErrorsAndPollCompletesPending(bool cancellation)
        {
            var tr = new ControlledTransport();
            using var session = await Connect(tr);
            var command = session.Send(Command, 7);
            var failed = new TaskCompletionSource<bool>();
            tr.BeforeSend = async ct =>
            {
                await failed.Task;
                tr.Inner.SimulateClose(WebSocketCloseCodes.Abnormal);
                if (cancellation) throw new OperationCanceledException();
                throw new IOException("send failed");
            };
            session.FlushCommands();
            failed.SetResult(true);
            // The async API must also consume transport failures when its caller did not cancel.
            await session.FlushCommandsAsync();
            session.Poll();
            Assert.That(command.IsCompleted, Is.True);
            Assert.That((await command).Ok, Is.False);
            Assert.That(session.PendingCommands, Is.Zero);
            Assert.That(session.Status, Is.EqualTo(SessionStatus.Disconnected));
        }
    }
}
