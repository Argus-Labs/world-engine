using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Globalization;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Net.Client;
using NUnit.Framework;
using Shard.Combat;

namespace WorldEngine.Cardinal.Tests.Live
{
    /// <summary>
    /// Sessions the shard ends while their clients are sending, many of them, one after another, on
    /// every <see cref="Carrier"/>: a session a newer one of its identity replaces, one that sends
    /// more than the shard holds, and one whose shard stops. Each must be told why its stream
    /// ended, however the HTTP stack under it orders what the shard sent and what it answered the
    /// commands that were still on their way with: a replaced or a flooding client that took the
    /// end for a broken connection would come back by itself, and a replaced one that does
    /// replaces the session that replaced it.
    /// </summary>
    /// <remarks>
    /// CARDINAL_ENDED_ATTEMPTS says how many sessions of each kind each carrier ends: a few by
    /// default, so that the tests run with the others, and thousands for a stress run.
    /// CARDINAL_ENDED_LOG names a file every session's outcome is appended to, and
    /// CARDINAL_ENDED_PRESSURE says how many commands a client keeps on their way.
    /// </remarks>
    [TestFixture(Carrier.Http2Open)]
    [TestFixture(Carrier.Http2SubscribeAndSend)]
    [TestFixture(Carrier.GrpcWebSubscribeAndSend)]
    [Category("Live")]
    [NonParallelizable]
    public class EndedSessionTests
    {
        private const int DefaultAttempts = 20;
        private const int DefaultPressure = 32;

        private static readonly TimeSpan AskEvery = TimeSpan.FromMilliseconds(50);
        private static readonly TimeSpan NoiseEvery = TimeSpan.FromMilliseconds(0.1);

        // ClientMessage{hello: ClientHello{}}: after the first, a shard passes over it.
        private static readonly byte[] SecondHello = { 0x0a, 0x00 };

        private readonly Carrier _carrier;

        public EndedSessionTests(Carrier carrier)
        {
            _carrier = carrier;
        }

        [SetUp]
        public void DriveTheSessionsFromThisThread() => SynchronizationContext.SetSynchronizationContext(null);

        private static int Number(string variable, int otherwise)
        {
            string? named = Environment.GetEnvironmentVariable(variable);
            return string.IsNullOrEmpty(named) ? otherwise : int.Parse(named, CultureInfo.InvariantCulture);
        }

        private static bool IsOpen(SessionStatus status) =>
            status == SessionStatus.Connecting || status == SessionStatus.Syncing || status == SessionStatus.Live;

        /// <summary>What the ended sessions of one test made of their ends.</summary>
        private sealed class Tally
        {
            private readonly SortedDictionary<string, int> _outcomes = new SortedDictionary<string, int>(StringComparer.Ordinal);
            private readonly string? _log = Environment.GetEnvironmentVariable("CARDINAL_ENDED_LOG");
            private readonly string _what;
            private readonly Stopwatch _clock = Stopwatch.StartNew();

            public Tally(Carrier carrier, string what)
            {
                _what = what + " (" + carrier + ")";
            }

            public int Attempts { get; private set; }

            public List<string> Misclassified { get; } = new List<string>();

            /// <summary>How many of the sessions opened a new stream by themselves.</summary>
            public int CameBack { get; set; }

            /// <summary>The sessions that should not have noticed anything and did.</summary>
            public List<string> Disturbed { get; } = new List<string>();

            public void Record(int attempt, string who, string outcome, bool told, string detail)
            {
                Attempts++;
                _outcomes[outcome] = _outcomes.TryGetValue(outcome, out int seen) ? seen + 1 : 1;
                if (!told)
                {
                    Misclassified.Add("attempt " + attempt + " (" + who + ") " + outcome + ": " + detail);
                }

                Write(_what + " " + attempt + " " + who + " " + outcome + (told ? "" : " MISCLASSIFIED " + detail));
            }

            public string Summary()
            {
                string summary = _what + ": attempts=" + Attempts + " misclassified=" + Misclassified.Count
                    + " came-back-by-itself=" + CameBack + " disturbed=" + Disturbed.Count
                    + " in " + _clock.Elapsed.TotalSeconds.ToString("F1", CultureInfo.InvariantCulture) + " s; "
                    + string.Join("; ", _outcomes.Select(pair => pair.Key + " x" + pair.Value));
                TestContext.Progress.WriteLine(summary);
                foreach (string line in Misclassified.Take(10).Concat(Disturbed.Take(10)))
                {
                    TestContext.Progress.WriteLine("  " + line);
                }

                Write(summary);
                return summary;
            }

            private void Write(string line)
            {
                if (!string.IsNullOrEmpty(_log))
                {
                    System.IO.File.AppendAllText(_log, line + "\n");
                }
            }
        }

        /// <summary>What a session made of the end of its stream, as one word a tally counts.</summary>
        private static string Outcome(LiveClient client, string commands) =>
            client.Session.Status + "/" + client.Session.LastStreamEnd + "/" + client.Transport.EndStatus.StatusCode
            + (client.Session.MayReconnect ? "/may-reconnect" : "/final") + "/" + commands
            + "/" + (client.Session.LastGoodbye is Goodbye goodbye ? "goodbye-" + goodbye.Reason : "no-goodbye");

        /// <summary>Whether the session was told why in a goodbye of the reason.</summary>
        private static bool SaidGoodbye(LiveClient client, GoodbyeReason reason) =>
            client.Session.LastGoodbye is Goodbye goodbye && goodbye.Reason == reason && goodbye.End == client.Session.LastStreamEnd;

        /// <summary>
        /// Polls the session's transport, and the bystanders, until its stream is over: a session
        /// ends at the shard's goodbye, and its transport closes its half of the stream and reads the
        /// stream's end after that. A client that is disposed before then cuts the stream off, which
        /// the shard counts as a stream whose client went away instead of answering.
        /// </summary>
        private static void Settle(LiveClient client, Bystanders? others)
        {
            var clock = Stopwatch.StartNew();
            while (!client.Transport.IsClosed && clock.Elapsed < LiveClient.Patience)
            {
                client.Session.Poll();
                others?.Poll();
                Thread.Sleep(1);
            }
        }

        /// <summary>
        /// Requires of the shard that it said goodbye to every session it ended, and on <c>Open</c>
        /// that every client answered it: no stream waited out, was cut off or went away.
        /// </summary>
        private void RequireAnswered(Dictionary<string, ulong> stats, int attempts, string summary)
        {
            string goodbyes = "goodbyes: said=" + stats["said"] + " answered=" + stats["answered"] + " gone=" + stats["gone"]
                + " unanswered=" + stats["unanswered"] + " cut=" + stats["cut"] + " unwritten=" + stats["unwritten"]
                + " waiting=" + stats["waiting"];
            TestContext.Progress.WriteLine(goodbyes);
            Assert.That(stats["said"], Is.EqualTo((ulong)attempts), goodbyes + "; " + summary);
            ulong answering = _carrier == Carrier.Http2Open ? (ulong)attempts : 0;
            Assert.That(stats["answered"], Is.EqualTo(answering), goodbyes);
            Assert.That(stats["gone"] + stats["unanswered"] + stats["cut"] + stats["unwritten"], Is.EqualTo(0ul), goodbyes);
        }

        private static string Detail(LiveClient client)
        {
            string detail = client.Transport.EndStatus.Detail ?? "";
            return detail.Length > 160 ? detail.Substring(0, 160) : detail;
        }

        /// <summary>The two sessions that stream from the shard throughout, one on a channel the test shares with them.</summary>
        private sealed class Bystanders : IDisposable
        {
            private readonly Stopwatch _asked = Stopwatch.StartNew();

            public Bystanders(Carrier carrier, string address)
            {
                Shared = LiveClient.Channel(carrier, address);
                Alice = new Bystander(new LiveClient(carrier, "alice"));
                Bob = new Bystander(new LiveClient(carrier, "bob"));
                Alice.Client.GoLive(Shared);
                Bob.Client.GoLive(address);
                Alice.Statuses.Clear();
                Bob.Statuses.Clear();
            }

            public GrpcChannel Shared { get; }

            public Bystander Alice { get; }

            public Bystander Bob { get; }

            /// <summary>Polls both, and has each send a command every so often, by the clock.</summary>
            public void Poll()
            {
                Alice.Poll();
                Bob.Poll();
                if (_asked.Elapsed >= AskEvery)
                {
                    _asked.Restart();
                    Alice.Ask();
                    Bob.Ask();
                }
            }

            public void RequireUndisturbed()
            {
                Alice.Ask();
                Bob.Ask();
                Alice.RequireUndisturbed("alice");
                Bob.RequireUndisturbed("bob");
            }

            public void Dispose()
            {
                Alice.Dispose();
                Bob.Dispose();
                Shared.Dispose();
            }
        }

        [Test]
        public void AReplacedSessionIsToldSoWhileItSends()
        {
            int attempts = Number("CARDINAL_ENDED_ATTEMPTS", DefaultAttempts);
            int pressure = Number("CARDINAL_ENDED_PRESSURE", DefaultPressure);

            using LiveHost host = LiveHost.Start();
            using var others = new Bystanders(_carrier, host.Address);
            var tally = new Tally(_carrier, "replaced while sending");

            for (int attempt = 1; attempt <= attempts; attempt++)
            {
                // An identity of its own for every attempt: the two instances of one player. Every
                // other first instance streams on the connection alice streams on.
                string who = "dana" + attempt.ToString(CultureInfo.InvariantCulture);
                using var first = new LiveClient(_carrier, who);
                if (attempt % 2 == 0)
                {
                    first.GoLive(others.Shared);
                }
                else
                {
                    first.GoLive(host.Address);
                }

                using var second = new LiveClient(_carrier, who);
                var seen = new List<SessionStatus>();
                second.Session.StatusChanged += seen.Add;

                // The first instance has commands on their way, which the game rejects, when the
                // second one's session opens: every fourth on the very connection the first is on.
                var sent = new List<Task<Result>>();
                if (attempt % 4 == 0)
                {
                    second.Connect(others.Shared);
                }
                else
                {
                    second.Connect(host.Address);
                }

                var clock = Stopwatch.StartNew();
                while (IsOpen(first.Session.Status) && clock.Elapsed < LiveClient.Patience)
                {
                    if (first.Session.PendingCommands < pressure)
                    {
                        sent.Add(first.Shard.Combat.Attack(new Entity(999, 1), 1));
                    }

                    first.Session.Poll();
                    second.Session.Poll();
                    others.Poll();
                }

                Settle(first, others);

                // Every command has its outcome: the shard's reply, or the session's own verdict
                // that it was replaced. None waits for a stream that must not be opened.
                bool failed = first.Session.PendingCommands == 0 && sent.All(
                    command => command.IsCompleted && ((int)command.Result.Code > 0 || command.Result.Code == ResultCode.Superseded));
                bool told = first.Session.Status == SessionStatus.Superseded
                    && first.Session.LastStreamEnd == StreamEnd.Superseded
                    && !first.Session.MayReconnect
                    && failed
                    && SaidGoodbye(first, GoodbyeReason.Replaced);
                tally.Record(attempt, who, Outcome(first, failed ? "commands-failed" : "commands-wait"), told, Detail(first));

                // What a game does that follows the session: it comes back when the session says
                // that it may, and then it replaces the instance that replaced it.
                bool cameBack = first.Session.MayReconnect;
                if (cameBack)
                {
                    tally.CameBack++;
                    first.Connect(host.Address);
                }

                // The newer session is served as if nothing had been there before it.
                Task<Result>? asked = null;
                clock.Restart();
                while (clock.Elapsed < LiveClient.Patience)
                {
                    first.Session.Poll();
                    second.Session.Poll();
                    others.Poll();

                    if (asked == null && second.Session.Status == SessionStatus.Live)
                    {
                        asked = second.Shard.Combat.Attack(new Entity(999, 1), 1);
                    }

                    bool firstSettled = !cameBack || !IsOpen(first.Session.Status) || first.Session.Status == SessionStatus.Live;
                    if ((asked != null && asked.IsCompleted && firstSettled) || !IsOpen(second.Session.Status))
                    {
                        break;
                    }
                }

                if (cameBack)
                {
                    // The instance that came back is the newer one now, and ends the other.
                    clock.Restart();
                    while (second.Session.Status == SessionStatus.Live && clock.Elapsed < TimeSpan.FromSeconds(2))
                    {
                        first.Session.Poll();
                        second.Session.Poll();
                        others.Poll();
                    }
                }

                bool undisturbed = second.Session.Status == SessionStatus.Live
                    && second.Session.LastStreamEnd == StreamEnd.None
                    && asked != null && asked.IsCompleted && (int)asked.Result.Code > 0
                    && seen.SequenceEqual(new[] { SessionStatus.Connecting, SessionStatus.Syncing, SessionStatus.Live });
                if (!undisturbed)
                {
                    tally.Disturbed.Add(
                        "attempt " + attempt + " (" + who + "): the newer session is " + second.Session.Status + "/" + second.Session.LastStreamEnd
                        + " after " + string.Join(",", seen) + ", its command: " + (asked == null ? "not sent" : asked.IsCompleted ? asked.Result.ToString() : "waits"));
                }
            }

            string summary = tally.Summary();
            others.RequireUndisturbed();

            Dictionary<string, ulong> stats = host.Stats();
            Assert.That(tally.Misclassified, Is.Empty, summary);
            Assert.That(tally.CameBack, Is.EqualTo(0), summary);
            Assert.That(tally.Disturbed, Is.Empty, summary);
            Assert.That(stats["superseded"], Is.EqualTo((ulong)attempts), "one session replaced per attempt");
            Assert.That(stats["opened"], Is.EqualTo((ulong)(2 + (2 * attempts))), "two sessions per attempt, and the two that look on");
            RequireAnswered(stats, attempts, summary);
        }

        [Test]
        public void AFloodingSessionIsToldSo()
        {
            int attempts = Number("CARDINAL_ENDED_ATTEMPTS", DefaultAttempts);

            // A shard that holds few commands of one session for a tick: a session's window of
            // numbers then lets out more at once than the shard takes.
            using LiveHost host = LiveHost.Start(50, "-max-pending", "16");
            using var others = new Bystanders(_carrier, host.Address);
            var tally = new Tally(_carrier, "flooding");

            for (int attempt = 1; attempt <= attempts; attempt++)
            {
                string who = "flo" + attempt.ToString(CultureInfo.InvariantCulture);
                using var client = new LiveClient(_carrier, who);
                if (attempt % 2 == 0)
                {
                    client.GoLive(others.Shared);
                }
                else
                {
                    client.GoLive(host.Address);
                }

                // As many commands as the window lets out, at once and again until the stream ends.
                var clock = Stopwatch.StartNew();
                while (IsOpen(client.Session.Status) && clock.Elapsed < LiveClient.Patience)
                {
                    for (int burst = 0; burst < 64 && IsOpen(client.Session.Status); burst++)
                    {
                        _ = client.Shard.Combat.Attack(new Entity(999, 1), 1);
                    }

                    client.Session.Poll();
                    others.Poll();
                }

                Settle(client, others);

                // The client would do it again, so it does not come back by itself; what it sent
                // waits for the stream its application opens, or gives up.
                int waiting = client.Session.PendingCommands;
                bool told = client.Session.Status == SessionStatus.Disconnected
                    && client.Session.LastStreamEnd == StreamEnd.Failed
                    && !client.Session.MayReconnect
                    && SaidGoodbye(client, GoodbyeReason.Flooded);
                tally.Record(attempt, who, Outcome(client, waiting > 0 ? "commands-wait" : "commands-done"), told, Detail(client));
                if (client.Session.MayReconnect)
                {
                    tally.CameBack++;
                }
            }

            string summary = tally.Summary();
            others.RequireUndisturbed();

            Dictionary<string, ulong> stats = host.Stats();
            Assert.That(tally.Misclassified, Is.Empty, summary);
            Assert.That(tally.CameBack, Is.EqualTo(0), summary);
            Assert.That(stats["flooded"], Is.EqualTo((ulong)attempts), "one session ended for flooding per attempt");
            Assert.That(stats["opened"], Is.EqualTo((ulong)(2 + attempts)));
            RequireAnswered(stats, attempts, summary);
        }

        [Test]
        public void ASessionOfAShardThatStopsIsToldToComeBack()
        {
            // A stop and a start of the shard per attempt: a tenth as many as of the other ends.
            int attempts = Math.Max(2, Number("CARDINAL_ENDED_ATTEMPTS", DefaultAttempts) / 10);
            int pressure = Number("CARDINAL_ENDED_PRESSURE", DefaultPressure);

            using LiveHost host = LiveHost.Start();
            var tally = new Tally(_carrier, "stopping");

            for (int attempt = 1; attempt <= attempts; attempt++)
            {
                string who = "sam" + attempt.ToString(CultureInfo.InvariantCulture);
                using var client = new LiveClient(_carrier, who);
                client.GoLive(host.Address);

                // The shard is stopped, and started again, while the client sends. A shard that
                // stops answers nothing more, and a session whose commands all wait sends nothing
                // more: so the client also sends, every tenth of a millisecond, a message the shard
                // reads and passes over (a second hello), which keeps its half of an Open stream
                // busy up to the stream's end. Subscribe has no such half, and sends nothing of it.
                Task restart = Task.Run(host.Restart);
                var clock = Stopwatch.StartNew();
                var noise = Stopwatch.StartNew();
                while (IsOpen(client.Session.Status) && clock.Elapsed < LiveClient.Patience)
                {
                    if (client.Session.PendingCommands < pressure)
                    {
                        _ = client.Shard.Combat.Attack(new Entity(999, 1), 1);
                    }

                    if (noise.Elapsed >= NoiseEvery)
                    {
                        noise.Restart();
                        client.Transport.Send(SecondHello);
                    }

                    client.Session.Poll();
                }

                restart.GetAwaiter().GetResult();
                Settle(client, null);

                bool told = client.Session.Status == SessionStatus.Disconnected
                    && client.Session.LastStreamEnd == StreamEnd.Unavailable
                    && client.Session.MayReconnect
                    && SaidGoodbye(client, GoodbyeReason.Stopping);
                tally.Record(attempt, who, Outcome(client, "commands-wait"), told, Detail(client));

                // It may come back at once, and does: the shard that started again serves it.
                if (client.Session.MayReconnect)
                {
                    client.Connect(host.Address);
                    client.PollUntil(() => client.Session.Status == SessionStatus.Live, "the session to be live on the shard that started again");
                }
                else
                {
                    tally.Disturbed.Add("attempt " + attempt + " (" + who + "): may not come back after its shard stopped");
                }
            }

            string summary = tally.Summary();
            Assert.That(tally.Misclassified, Is.Empty, summary);
            Assert.That(tally.Disturbed, Is.Empty, summary);
        }
    }
}
