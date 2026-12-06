using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Globalization;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Core;
using Grpc.Net.Client;
using NUnit.Framework;
using Shard.Combat;

namespace WorldEngine.Cardinal.Tests.Live
{
    /// <summary>
    /// Many callers the shard cannot name, one after another, on every <see cref="Carrier"/>: each
    /// must be told that it is refused, in a way the session reports as final, however the HTTP
    /// stack under it orders what the shard sent. Sessions of callers the shard does name stream
    /// from the same shard meanwhile, one of them on the very connection half of the refused calls
    /// are made on, and must not notice.
    /// </summary>
    /// <remarks>
    /// CARDINAL_REFUSED_ATTEMPTS says how many refused calls each carrier makes: a few by default,
    /// so that the test runs with the others, and thousands for a stress run. CARDINAL_REFUSED_LOG
    /// names a file every call's outcome is appended to.
    /// </remarks>
    [TestFixture(Carrier.Http2Open)]
    [TestFixture(Carrier.Http2SubscribeAndSend)]
    [TestFixture(Carrier.GrpcWebSubscribeAndSend)]
    [Category("Live")]
    [NonParallelizable]
    public class RefusedCallerTests
    {
        private const int DefaultAttempts = 40;

        private static readonly TimeSpan AskEvery = TimeSpan.FromMilliseconds(50);

        private static readonly Marshaller<byte[]> Bytes = Marshallers.Create<byte[]>(bytes => bytes, bytes => bytes);

        private static readonly Method<byte[], byte[]> SendMethod = new Method<byte[], byte[]>(
            MethodType.Unary, "worldengine.cardinal.v2.SessionService", "Send", Bytes, Bytes);

        private readonly Carrier _carrier;
        private LiveHost _host = null!;

        public RefusedCallerTests(Carrier carrier)
        {
            _carrier = carrier;
        }

        [SetUp]
        public void StartAShard()
        {
            SynchronizationContext.SetSynchronizationContext(null);
            _host = LiveHost.Start();
        }

        [TearDown]
        public void StopTheShard() => _host.Dispose();

        private static int Attempts()
        {
            string? named = Environment.GetEnvironmentVariable("CARDINAL_REFUSED_ATTEMPTS");
            return string.IsNullOrEmpty(named) ? DefaultAttempts : int.Parse(named, CultureInfo.InvariantCulture);
        }

        /// <summary>One accepted session that streams while the refused callers come and go.</summary>
        private sealed class Bystander : IDisposable
        {
            private readonly List<Task<Result>> _commands = new List<Task<Result>>();

            public Bystander(LiveClient client)
            {
                Client = client;
                client.Session.FrameApplied += frame =>
                {
                    Frames++;
                    Skipped += frame.TicksSkipped;
                };
                client.Session.StatusChanged += status => Statuses.Add(status);
            }

            public LiveClient Client { get; }

            public int Frames { get; private set; }

            public ulong Skipped { get; private set; }

            public List<SessionStatus> Statuses { get; } = new List<SessionStatus>();

            /// <summary>Sends a command the game rejects: it changes nothing, and its reply is a round trip.</summary>
            public void Ask() => _commands.Add(Client.Shard.Combat.Attack(new Entity(999, 1), 1));

            public void Poll() => Client.Session.Poll();

            /// <summary>Requires that the session never left the stream it began on, and missed nothing.</summary>
            public void RequireUndisturbed(string who)
            {
                Client.PollUntil(() => _commands.All(command => command.IsCompleted), who + "'s commands");

                Assert.That(Statuses, Is.Empty, who + "'s session changed its status");
                Assert.That(Client.Session.Status, Is.EqualTo(SessionStatus.Live), who);
                Assert.That(Client.Session.LastStreamEnd, Is.EqualTo(StreamEnd.None), who);
                Assert.That(Skipped, Is.EqualTo(0ul), who + " missed ticks");
                Assert.That(Frames, Is.GreaterThan(0), who + " got no frame");
                Assert.That(_commands, Is.Not.Empty);
                foreach (Task<Result> command in _commands)
                {
                    Assert.That(command.Result.Code, Is.EqualTo(ResultCode.Rejected), who + ": " + command.Result);
                }
            }

            public void Dispose() => Client.Dispose();
        }

        [Test]
        public void EveryRefusedCallerSeesARefusal()
        {
            int attempts = Attempts();
            string? log = Environment.GetEnvironmentVariable("CARDINAL_REFUSED_LOG");

            // Two callers the shard names, streaming throughout: alice on the channel half of the
            // refused calls share, and bob on a connection of his own.
            using GrpcChannel shared = LiveClient.Channel(_carrier, _host.Address);
            using var alice = new Bystander(new LiveClient(_carrier, "alice"));
            using var bob = new Bystander(new LiveClient(_carrier, "bob"));
            alice.Client.GoLive(shared);
            bob.Client.GoLive(_host.Address);
            alice.Statuses.Clear();
            bob.Statuses.Clear();

            var outcomes = new SortedDictionary<string, int>(StringComparer.Ordinal);
            var misclassified = new List<string>();
            var clock = Stopwatch.StartNew();
            var asked = Stopwatch.StartNew();

            void Record(string kind, int attempt, string outcome, bool refused, string detail)
            {
                string key = kind + " " + outcome;
                outcomes[key] = outcomes.TryGetValue(key, out int seen) ? seen + 1 : 1;
                if (!refused)
                {
                    misclassified.Add("attempt " + attempt + " " + key + ": " + detail);
                }

                if (!string.IsNullOrEmpty(log))
                {
                    System.IO.File.AppendAllText(
                        log, _carrier + " " + attempt + " " + key + (refused ? "" : " MISCLASSIFIED " + detail) + "\n");
                }
            }

            for (int attempt = 1; attempt <= attempts; attempt++)
            {
                // A session: the stream opens, and the shard's answer is what the session makes of
                // it. Every other caller sends an empty name and the rest none; every other call
                // is made on alice's connection.
                bool onShared = attempt % 2 == 0;
                using (var nobody = new LiveClient(_carrier, attempt % 4 < 2 ? "" : null))
                {
                    if (onShared)
                    {
                        nobody.Connect(shared);
                    }
                    else
                    {
                        nobody.Connect(_host.Address);
                    }

                    nobody.PollUntil(
                        () =>
                        {
                            alice.Poll();
                            bob.Poll();
                            return nobody.Session.Status != SessionStatus.Connecting;
                        },
                        "the shard's answer to a caller it cannot name");

                    Status status = nobody.Transport.EndStatus;
                    string outcome = nobody.Session.Status + "/" + nobody.Session.LastStreamEnd + "/" + status.StatusCode
                        + (nobody.Session.MayReconnect ? "/may-reconnect" : "/final");
                    bool refused = nobody.Session.Status == SessionStatus.Disconnected
                        && nobody.Session.LastStreamEnd == StreamEnd.Failed
                        && status.StatusCode == StatusCode.Unauthenticated
                        && status.Detail.Contains("X-Player-Id", StringComparison.Ordinal)
                        && !nobody.Session.MayReconnect
                        && !nobody.Shard.State.Ready;
                    Record(onShared ? "session(shared)" : "session(own)", attempt, outcome, refused, status.ToString());
                }

                // A unary call of the session service, as the same caller.
                {
                    using GrpcChannel? own = onShared ? null : LiveClient.Channel(_carrier, _host.Address);
                    StatusCode code = SendAsNobody(own ?? shared, attempt % 4 < 2 ? "" : null, out string detail);
                    Record(onShared ? "send(shared)" : "send(own)", attempt, code.ToString(), code == StatusCode.Unauthenticated, detail);
                }

                // A command every so often, by the clock: an identity may send 120 a second, and a
                // thousand refused calls take little more than one.
                if (asked.Elapsed >= AskEvery)
                {
                    asked.Restart();
                    alice.Ask();
                    bob.Ask();
                }
            }

            alice.Ask();
            bob.Ask();

            string summary = "refused callers (" + _carrier + "): attempts=" + (2 * attempts)
                + " misclassified=" + misclassified.Count + " in " + clock.Elapsed.TotalSeconds.ToString("F1", CultureInfo.InvariantCulture)
                + " s; " + string.Join("; ", outcomes.Select(pair => pair.Key + " x" + pair.Value));
            TestContext.Progress.WriteLine(summary);
            foreach (string line in misclassified.Take(10))
            {
                TestContext.Progress.WriteLine("  " + line);
            }

            if (!string.IsNullOrEmpty(log))
            {
                System.IO.File.AppendAllText(log, summary + "\n");
            }

            // The callers the shard does name were not disturbed: same stream, every tick, every reply.
            alice.RequireUndisturbed("alice");
            bob.RequireUndisturbed("bob");

            Dictionary<string, ulong> stats = _host.Stats();
            Assert.That(stats["opened"], Is.EqualTo(2ul), "a caller with no name gets no session");
            Assert.That(misclassified, Is.Empty, summary);
        }

        /// <summary>
        /// Calls SessionService.Send with no name and returns the status the call ended with.
        /// </summary>
        private static StatusCode SendAsNobody(GrpcChannel channel, string? identity, out string detail)
        {
            // SendRequest{commands: [Command{seq: 1, type_id: 1}]}
            byte[] request = { 0x0a, 0x04, 0x08, 0x01, 0x10, 0x01 };
            try
            {
                var options = new CallOptions(LiveClient.Credentials(identity), deadline: DateTime.UtcNow + LiveClient.Patience);
                channel.CreateCallInvoker().AsyncUnaryCall(SendMethod, null, options, request).ResponseAsync.GetAwaiter().GetResult();
                detail = "the shard took the commands";
                return StatusCode.OK;
            }
            catch (RpcException e)
            {
                detail = e.Status.ToString();
                return e.StatusCode;
            }
        }
    }
}
