using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Globalization;
using System.IO;
using System.Linq;
using System.Text;
using System.Threading;
using NUnit.Framework;
using Shard.Combat;
using WorldEngine.World.Tests.Live;
using WorldEngine.World.Grpc;

namespace WorldEngine.World.Tests.Unity
{
    /// <summary>
    /// Runs a built player of the Unity sample (clients/csharp/unity) with no window and requires
    /// of its log what the sample is there to show: against a real shard, that it connects, awaits
    /// a command and sees a watched row change; and on the recorded frames of the corpus, what
    /// applying them allocates under IL2CPP.
    /// </summary>
    /// <remarks>
    /// The tests need a player, which only a Unity editor can build:
    /// <c>moon run client-csharp:unity-build</c>. WORLD_UNITY_PLAYER names its executable; without
    /// it the tests are ignored. WORLD_UNITY_LOGS names a directory to keep the player's logs in.
    /// Run them alone with <c>dotnet test --filter TestCategory=Unity</c>.
    /// </remarks>
    [Category("Unity")]
    [NonParallelizable]
    public class UnityPlayerTests
    {
        private static readonly TimeSpan Patience = TimeSpan.FromSeconds(120);

        private string _scratch = "";
        private bool _keepLogs;

        [OneTimeSetUp]
        public void FindAPlaceForTheLogs()
        {
            string? named = Environment.GetEnvironmentVariable("WORLD_UNITY_LOGS");
            _keepLogs = !string.IsNullOrEmpty(named);
            _scratch = _keepLogs ? named! : Path.Combine(Path.GetTempPath(), "world-unity-" + Guid.NewGuid().ToString("N"));
            Directory.CreateDirectory(_scratch);
        }

        [OneTimeTearDown]
        public void RemoveTheLogs()
        {
            if (!_keepLogs && Directory.Exists(_scratch))
            {
                Directory.Delete(_scratch, true);
            }
        }

        private static string Player()
        {
            string? player = Environment.GetEnvironmentVariable("WORLD_UNITY_PLAYER");
            if (string.IsNullOrEmpty(player))
            {
                Assert.Ignore("WORLD_UNITY_PLAYER names no built player of clients/csharp/unity (moon run client-csharp:unity-build)");
            }

            Assert.That(File.Exists(player), Is.True, "WORLD_UNITY_PLAYER names " + player + ", which is not there");
            return player!;
        }

        /// <summary>A player started in batch mode with no window, and its log.</summary>
        private sealed class Run : IDisposable
        {
            private readonly Process _process;
            private readonly string _log;
            private readonly StringBuilder _output = new StringBuilder();

            public Run(string player, string scratch, string name, params string[] arguments)
            {
                _log = Path.Combine(scratch, name + ".log");
                File.Delete(_log);

                var start = new ProcessStartInfo(player)
                {
                    RedirectStandardOutput = true,
                    RedirectStandardError = true,
                    UseShellExecute = false,
                };

                foreach (string argument in new[] { "-batchmode", "-nographics", "-logFile", _log }.Concat(arguments))
                {
                    start.ArgumentList.Add(argument);
                }

                // The player keeps its preferences under the user's configuration directory: give it one of its own.
                start.Environment["XDG_CONFIG_HOME"] = Path.Combine(scratch, "config");

                _process = Process.Start(start)!;
                _process.OutputDataReceived += Keep;
                _process.ErrorDataReceived += Keep;
                _process.BeginOutputReadLine();
                _process.BeginErrorReadLine();
            }

            public bool HasExited => _process.HasExited;

            private void Keep(object sender, DataReceivedEventArgs e)
            {
                if (e.Data != null)
                {
                    lock (_output)
                    {
                        _output.AppendLine(e.Data);
                    }
                }
            }

            /// <summary>Waits for the player to end and returns its exit code.</summary>
            public int Wait()
            {
                if (!_process.WaitForExit((int)Patience.TotalMilliseconds))
                {
                    _process.Kill(true);
                    Assert.Fail("the player still ran after " + Patience.TotalSeconds + " s\n" + Everything());
                }

                _process.WaitForExit();
                return _process.ExitCode;
            }

            /// <summary>The lines of the log that start with the word, which is what the sample itself reports.</summary>
            public List<string> Lines(string word)
            {
                var lines = new List<string>();
                if (File.Exists(_log))
                {
                    foreach (string line in File.ReadAllLines(_log))
                    {
                        if (line.StartsWith(word + " ", StringComparison.Ordinal))
                        {
                            lines.Add(line);
                        }
                    }
                }

                return lines;
            }

            /// <summary>The log and what the player wrote to its standard streams, for a failure's message.</summary>
            public string Everything()
            {
                string log = File.Exists(_log) ? File.ReadAllText(_log) : "(no log at " + _log + ")";
                lock (_output)
                {
                    return "the player's log:\n" + log + "\nits standard output and error:\n" + _output;
                }
            }

            public void Dispose()
            {
                try
                {
                    if (!_process.HasExited)
                    {
                        _process.Kill(true);
                    }
                }
                catch (InvalidOperationException)
                {
                }

                _process.Dispose();
            }
        }

        /// <summary>Requires the lines to hold, in this order, one line that starts with each of the given starts.</summary>
        private static void InOrder(List<string> lines, Run run, params string[] starts)
        {
            int at = 0;
            foreach (string start in starts)
            {
                while (at < lines.Count && !lines[at].StartsWith(start, StringComparison.Ordinal))
                {
                    at++;
                }

                Assert.That(at, Is.LessThan(lines.Count),
                    "the player never reported, in its turn, a line that starts with \"" + start + "\"\n" + string.Join("\n", lines) + "\n" + run.Everything());
                at++;
            }
        }

        [Test]
        public void EntityViewsFollowTheShardAndReleaseObjectsOnSignOut()
        {
            string player = Player();
            SynchronizationContext.SetSynchronizationContext(null);
            using LiveHost host = LiveHost.Start();
            using var run = new Run(player, _scratch, "views", "-worldHost", host.Address, "-worldViews");
            int exitCode = run.Wait();
            Assert.That(exitCode, Is.Zero, run.Everything());
            InOrder(run.Lines("SAMPLE"), run, "SAMPLE views created 3", "SAMPLE views updated",
                "SAMPLE views removed", "SAMPLE views released");
        }

        // Once over each way the player can reach the shard: the fallback on Unity's own HTTP stack,
        // and the one bidirectional stream on an HTTP/2 handler.
        [TestCase("subscribe", "SessionService.Subscribe and Send as gRPC-Web on HTTP/1.1")]
        [TestCase("open", "SessionService.Open on HTTP/2")]
        public void ThePlayerConnectsAwaitsACommandAndSeesAWatchedRowChange(string stream, string carrier)
        {
            string player = Player();
            SynchronizationContext.SetSynchronizationContext(null);

            using LiveHost host = LiveHost.Start();
            using var bob = new LiveClient(Carrier.Http2Open, "bob");
            bob.GoLive(host.Address);

            // The sample attacks the target with the lowest ID and watches the next one.
            Entity[] targets = bob.Health.Entities.ToArray();
            Array.Sort(targets);
            Assert.That(targets, Has.Length.EqualTo(3));
            Entity attacked = targets[0], watched = targets[1];

            using var run = new Run(
                player, _scratch, "live-" + stream, "-worldHost", host.Address, "-worldPlayer", "unity", "-worldStream", stream);

            // Once the sample's own attack has landed, another player hits the row it watches.
            bob.PollUntil(
                () => run.HasExited || (bob.Shard.State.TryGet(attacked, out Health health) && health.Current == 90),
                "the Unity player's attack to land");
            Assert.That(run.HasExited, Is.False, "the player ended before its attack landed\n" + run.Everything());
            Assert.That(bob.Await(bob.Shard.Combat.Attack(watched, 7)).Ok, Is.True);

            int code = run.Wait();
            List<string> lines = run.Lines("SAMPLE");
            foreach (string line in lines)
            {
                TestContext.Progress.WriteLine("unity player: " + (line.Length > 300 ? line.Substring(0, 300) + "..." : line));
            }

            Assert.That(code, Is.EqualTo(0), "the player's exit code\n" + string.Join("\n", lines) + "\n" + run.Everything());

            // It connected, and its command's effects came before the reply: the row, the event,
            // and only then did the await return.
            string epoch = host.StreamEpoch.ToString(CultureInfo.InvariantCulture);
            InOrder(lines, run,
                "SAMPLE player: Unity ",
                "SAMPLE connecting to " + host.Address + " as unity, " + carrier,
                "SAMPLE status Connecting",
                "SAMPLE status Syncing",
                "SAMPLE status Live",
                "SAMPLE live streamEpoch=" + epoch + " tickRate=50 ",
                "SAMPLE command Attack: entity " + attacked + " (has 100) amount 10",
                "SAMPLE table Health: entity " + attacked + " 100 -> 90 ",
                "SAMPLE event DamageDealt: entity " + attacked + " amount 10",
                "SAMPLE reply: ok code=1, entity " + attacked + " has 90 ",
                "SAMPLE state ",
                "SAMPLE done");

            // The row it watched: as it was, and as another player left it.
            InOrder(lines, run,
                "SAMPLE status Live",
                "SAMPLE watch: entity " + watched + " has 100 of 100 ",
                "SAMPLE table Health: entity " + watched + " 100 -> 93 ",
                "SAMPLE watch: entity " + watched + " has 93 of 100 ",
                "SAMPLE state ",
                "SAMPLE done");
            Assert.That(lines.Single(line => line.StartsWith("SAMPLE live ", StringComparison.Ordinal)),
                Does.Contain(" schemaMatches=True healthRows=3"));

            // The state the player held at its end is the shard's, as Go's own mirror holds it for the same identity.
            string state = lines.Single(line => line.StartsWith("SAMPLE state ", StringComparison.Ordinal)).Substring("SAMPLE state ".Length);
            Assert.That(LiveClient.WithoutTick(state), Is.EqualTo(LiveClient.WithoutTick(host.Mirror("unity").State)));
            Assert.That(LiveClient.WithoutTick(state), Is.EqualTo(bob.StateJson()));
        }

        [Test]
        public void ThePlayerSignsInWithArgusBeforeConnecting()
        {
            string player = Player();
            SynchronizationContext.SetSynchronizationContext(null);
            using var host = LiveHost.Start(50, "-test-argus");
            var project = new WorldProject("example/combat", host.AuthUrl);
            using var other = new WorldClient(WorldAuth.Argus(project, _ => { }), host.Address);
            other.SignInAsync().GetAwaiter().GetResult();
            var ready = other.ConnectAsync<CombatShard>();
            var timeout = Stopwatch.StartNew();
            void Pump()
            {
                other.Poll();
                if (timeout.Elapsed > Patience) Assert.Fail("Timed out waiting for the signed-in player.");
                Thread.Sleep(1);
            }

            while (!ready.IsCompleted) Pump();
            var shard = ready.GetAwaiter().GetResult();
            Entity[] targets = shard.State.Table<Health>().Entities.ToArray();
            Array.Sort(targets);

            using var run = new Run(player, _scratch, "argus", "-worldHost", host.Address,
                "-worldAuthUrl", host.AuthUrl, "-worldGameId", project.GameId);
            while (!run.HasExited && !(shard.State.TryGet(targets[0], out Health row) && row.Current == 90))
                Pump();
            Assert.That(run.HasExited, Is.False, run.Everything());
            var reply = shard.Combat.Attack(targets[1], 7);
            while (!reply.IsCompleted) Pump();
            Assert.That(reply.Result.Ok, Is.True);
            Assert.That(run.Wait(), Is.Zero, run.Everything());
            InOrder(run.Lines("SAMPLE"), run, "SAMPLE sign-in requested", "SAMPLE signed in as player-2",
                "SAMPLE status Live", "SAMPLE reply: ok", "SAMPLE done");
        }

        // A caller the shard cannot name, once over each way the player can reach the shard: the
        // player is told that it is refused, by the status and with the shard's reason, and not that
        // its stream broke, which it would open again for ever.
        [TestCase("subscribe", "SessionService.Subscribe and Send as gRPC-Web on HTTP/1.1")]
        [TestCase("open", "SessionService.Open on HTTP/2")]
        public void ThePlayerIsToldThatTheShardCannotNameIt(string stream, string carrier)
        {
            string player = Player();
            SynchronizationContext.SetSynchronizationContext(null);

            using LiveHost host = LiveHost.Start();

            // The development authenticator names no caller whose name is empty.
            using var run = new Run(
                player, _scratch, "refused-" + stream, "-worldHost", host.Address, "-worldPlayer", "", "-worldStream", stream);

            int code = run.Wait();
            List<string> lines = run.Lines("SAMPLE");
            foreach (string line in lines)
            {
                TestContext.Progress.WriteLine("unity player: " + (line.Length > 300 ? line.Substring(0, 300) + "..." : line));
            }

            Assert.That(code, Is.EqualTo(1), "the player's exit code\n" + string.Join("\n", lines) + "\n" + run.Everything());
            InOrder(lines, run,
                "SAMPLE connecting to " + host.Address + " as , " + carrier,
                "SAMPLE status Connecting",
                "SAMPLE status Disconnected",
                "SAMPLE failed: the session is Disconnected (), the stream ended with Failed (Status(StatusCode=\"Unauthenticated\"");
            Assert.That(
                lines.Single(line => line.StartsWith("SAMPLE failed: ", StringComparison.Ordinal)),
                Does.Contain("X-Player-Id header is required"));
            Assert.That(lines.Any(line => line.StartsWith("SAMPLE status Syncing", StringComparison.Ordinal)), Is.False);
            Assert.That(host.Stats()["opened"], Is.EqualTo(0ul), "a caller with no name gets no session");
        }

        // A session the shard ends while the player sends, once over each way the player can reach
        // the shard: replaced by a newer session of its identity, and ended for flooding. The
        // player is told why in the shard's goodbye, whatever its HTTP stack then makes of the
        // stream, and may not come back by itself. On Open, YetAnotherHttpHandler must carry the
        // half-close that answers the goodbye: the shard counts the stream as answered, not as one
        // it waited out or that went away.
        [TestCase("open", "replaced")]
        [TestCase("subscribe", "replaced")]
        [TestCase("open", "flooded")]
        [TestCase("subscribe", "flooded")]
        public void ThePlayerIsToldWhyTheShardEndedItsSession(string stream, string end)
        {
            string player = Player();
            SynchronizationContext.SetSynchronizationContext(null);

            using LiveHost host = end == "flooded" ? LiveHost.Start(50, "-max-pending", "16") : LiveHost.Start();
            using var run = new Run(
                player, _scratch, "ended-" + stream + "-" + end, "-worldHost", host.Address, "-worldPlayer", "unity",
                "-worldStream", stream, "-worldEnd", end);

            LiveClient? newer = null;
            try
            {
                if (end == "replaced")
                {
                    // Once the player sends, another instance of the same player opens a session.
                    var clock = Stopwatch.StartNew();
                    while (!run.HasExited && !run.Lines("SAMPLE").Contains("SAMPLE sending") && clock.Elapsed < Patience)
                    {
                        Thread.Sleep(10);
                    }

                    Assert.That(run.Lines("SAMPLE"), Does.Contain("SAMPLE sending"), "the player never sent\n" + run.Everything());
                    newer = new LiveClient(Carrier.Http2Open, "unity");
                    newer.GoLive(host.Address);
                }

                int code = run.Wait();
                List<string> lines = run.Lines("SAMPLE");
                foreach (string line in lines)
                {
                    TestContext.Progress.WriteLine("unity player: " + (line.Length > 300 ? line.Substring(0, 300) + "..." : line));
                }

                Assert.That(code, Is.EqualTo(0), "the player's exit code\n" + string.Join("\n", lines) + "\n" + run.Everything());

                string ended = lines.Single(line => line.StartsWith("SAMPLE ended ", StringComparison.Ordinal));
                string transport = lines.Single(line => line.StartsWith("SAMPLE transport ", StringComparison.Ordinal));
                if (end == "replaced")
                {
                    Assert.That(ended, Does.StartWith("SAMPLE ended status=Superseded end=Superseded goodbye=Replaced mayReconnect=False "));
                    Assert.That(ended, Does.EndWith(" waiting=0"), "every command that waited failed");
                    Assert.That(transport, Does.StartWith("SAMPLE transport closed=True end=Superseded "));

                    // The newer session was not disturbed, and the player did not come back.
                    newer!.Session.Poll();
                    Assert.That(newer.Session.Status, Is.EqualTo(SessionStatus.Live));
                    Assert.That(newer.Await(newer.Shard.Combat.Attack(new Entity(999, 1), 1)).Code, Is.EqualTo(ResultCode.Rejected));
                }
                else
                {
                    Assert.That(ended, Does.StartWith("SAMPLE ended status=Disconnected end=Failed goodbye=Flooded mayReconnect=False "));
                    Assert.That(transport, Does.StartWith("SAMPLE transport closed=True end=Failed "));
                }

                InOrder(lines, run, "SAMPLE status Live", "SAMPLE sending", "SAMPLE goodbye ", "SAMPLE status ", "SAMPLE ended ");

                Dictionary<string, ulong> stats = host.Stats();
                string goodbyes = string.Join(" ", stats.Select(pair => pair.Key + "=" + pair.Value));
                Assert.That(stats["opened"], Is.EqualTo(end == "replaced" ? 2ul : 1ul), goodbyes);
                Assert.That(stats["said"], Is.EqualTo(1ul), goodbyes);
                Assert.That(stats["answered"], Is.EqualTo(stream == "open" ? 1ul : 0ul), "on Open the player closes its half of the stream: " + goodbyes);
                Assert.That(stats["gone"] + stats["unanswered"] + stats["cut"] + stats["unwritten"], Is.EqualTo(0ul), goodbyes);
            }
            finally
            {
                newer?.Dispose();
            }
        }

        [Test]
        public void ThePlayerAppliesTheRecordedFramesAndReportsWhatTheyAllocate()
        {
            string player = Player();

            using var run = new Run(player, _scratch, "bench", "-worldBench", CorpusFile.Directory);
            int code = run.Wait();
            List<string> lines = run.Lines("BENCH");
            foreach (string line in lines)
            {
                TestContext.Progress.WriteLine("unity player: " + line);
            }

            Assert.That(code, Is.EqualTo(0), "the player's exit code\n" + string.Join("\n", lines) + "\n" + run.Everything());
            InOrder(lines, run,
                "BENCH runtime: Unity ",
                "BENCH control: a round that allocates nothing:",
                "BENCH control: a round that makes one byte[24]:",
                "BENCH control: a round that makes one object:",
                "BENCH the scenario synthetic, played for the first time in the process, checked against the corpus:",
                "BENCH the scenario synthetic on a new session: its hello:",
                "BENCH the scenario synthetic on a new session: a part of its baseline:",
                "BENCH the scenario synthetic on a new session: a tick frame:",
                "BENCH rows of numbers (Position), no handlers:",
                "BENCH rows of numbers, a table handler, an observer and 300 watches:",
                "BENCH rows with one 7-character string each (EnemyTag), no handlers:",
                "BENCH 300 rows removed or 300 rows added (Velocity), with handlers:",
                "BENCH 300 events of numbers (EnemyDeath), one handler:",
                "BENCH one command sent and answered",
                "BENCH collections during the run: 0",
                "BENCH done");

            // Whatever the build can read, it reads nothing of a round that allocates nothing and of
            // the frames that must cost nothing; and it does read a round that makes an object.
            foreach (string start in new[]
            {
                "BENCH control: a round that allocates nothing:",
                "BENCH rows of numbers (Position), no handlers:",
                "BENCH rows of numbers, a table handler, an observer and 300 watches:",
                "BENCH 300 rows removed or 300 rows added (Velocity), with handlers:",
                "BENCH 300 events of numbers (EnemyDeath), one handler:",
            })
            {
                foreach (double number in Numbers(lines, start))
                {
                    Assert.That(number, Is.EqualTo(0), start);
                }
            }

            foreach (double number in Numbers(lines, "BENCH control: a round that makes one object:"))
            {
                Assert.That(number, Is.GreaterThan(0), "the meter reads nothing of an allocation");
            }
        }

        /// <summary>The numbers of the bench line with the given start: bytes, allocations and heap growth, as far as the build reports them.</summary>
        private static List<double> Numbers(List<string> lines, string start)
        {
            string line = lines.Single(l => l.StartsWith(start, StringComparison.Ordinal));
            string numbers = line.Substring(start.Length, line.IndexOf(" per ", start.Length, StringComparison.Ordinal) - start.Length);

            var values = new List<double>();
            foreach (string part in numbers.Split(','))
            {
                string number = part.Trim().Split(' ')[0];
                values.Add(double.Parse(number, CultureInfo.InvariantCulture));
            }

            Assert.That(values, Is.Not.Empty, line);
            return values;
        }
    }
}
