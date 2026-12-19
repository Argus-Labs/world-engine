using System;
using System.Collections.Concurrent;
using System.Collections.Generic;
using System.Diagnostics;
using System.Globalization;
using System.IO;
using System.Text;
using System.Threading;
using NUnit.Framework;

namespace WorldEngine.World.Tests.Live
{
    /// <summary>
    /// A real shard for a test: the program tests/conformance/cmd/livehost, which serves the
    /// ShatterMark shard of the corpus on a host of world/server. It is built once per
    /// test run into a temporary directory and started once per test on a snapshot directory of its own. It
    /// listens on 127.0.0.1 at a port the system picks and says which on its standard output; the
    /// test drives it through its standard input.
    /// </summary>
    internal sealed class LiveHost : IDisposable
    {
        private static readonly TimeSpan Patience = TimeSpan.FromSeconds(30);
        private static readonly object BuildLock = new object();
        private static string? _binary;
        private static string? _scratch;

        private readonly Process _process;
        private readonly BlockingCollection<string> _lines = new BlockingCollection<string>();
        private readonly StringBuilder _errors = new StringBuilder();
        private readonly string _snapshots;

        private LiveHost(Process process, string snapshots)
        {
            _process = process;
            _snapshots = snapshots;
        }

        /// <summary>The port the shard listens on now. A restart changes it.</summary>
        public int Port { get; private set; }
        public string AuthUrl { get; private set; } = "";

        /// <summary>The stream epoch of the shard's current start.</summary>
        public ulong StreamEpoch { get; private set; }

        public string Address => "http://127.0.0.1:" + Port.ToString(CultureInfo.InvariantCulture);

        /// <summary>
        /// The directory this run's host binary and snapshot directories are in, under the system's temporary
        /// directory.
        /// </summary>
        private static string Scratch
        {
            get
            {
                if (_scratch == null)
                {
                    _scratch = Path.Combine(Path.GetTempPath(), "world-live-" + Guid.NewGuid().ToString("N"));
                    Directory.CreateDirectory(_scratch);
                }

                return _scratch;
            }
        }

        /// <summary>
        /// Builds the host program, once: WORLD_LIVEHOST names a binary built already, and
        /// otherwise the Go toolchain builds it from the repository the tests were built in.
        /// </summary>
        private static string Binary()
        {
            lock (BuildLock)
            {
                if (_binary != null)
                {
                    return _binary;
                }

                string? named = Environment.GetEnvironmentVariable("WORLD_LIVEHOST");
                if (!string.IsNullOrEmpty(named))
                {
                    return _binary = named;
                }

                string output = Path.Combine(Scratch, "livehost");
                var build = new ProcessStartInfo("go")
                {
                    WorkingDirectory = RepositoryRoot(),
                    RedirectStandardError = true,
                    RedirectStandardOutput = true,
                    UseShellExecute = false,
                };
                build.ArgumentList.Add("build");
                build.ArgumentList.Add("-o");
                build.ArgumentList.Add(output);
                build.ArgumentList.Add("./tests/conformance/cmd/livehost");

                using Process go = Process.Start(build)!;
                string errors = go.StandardError.ReadToEnd();
                go.WaitForExit();
                Assert.That(go.ExitCode, Is.EqualTo(0), "go build ./tests/conformance/cmd/livehost failed:\n" + errors);

                return _binary = output;
            }
        }

        private static string RepositoryRoot()
        {
            for (DirectoryInfo? at = new DirectoryInfo(TestContext.CurrentContext.TestDirectory); at != null; at = at.Parent)
            {
                if (File.Exists(Path.Combine(at.FullName, "go.mod")))
                {
                    return at.FullName;
                }
            }

            throw new DirectoryNotFoundException("no go.mod above " + TestContext.CurrentContext.TestDirectory);
        }

        /// <summary>Removes what the run left in the temporary directory.</summary>
        public static void CleanUp()
        {
            lock (BuildLock)
            {
                if (_scratch != null && Directory.Exists(_scratch))
                {
                    Directory.Delete(_scratch, true);
                }

                _scratch = null;
                _binary = null;
            }
        }

        /// <summary>
        /// Starts a shard on a snapshot directory of its own. The arguments after the tick rate are flags of
        /// the host program with their values, for a test that needs a shard set up another way.
        /// </summary>
        public static LiveHost Start(int tickRate = 50, params string[] flags)
        {
            string snapshots = Path.Combine(Scratch, "snapshots-" + Guid.NewGuid().ToString("N"));
            var start = new ProcessStartInfo(Binary())
            {
                RedirectStandardInput = true,
                RedirectStandardOutput = true,
                RedirectStandardError = true,
                UseShellExecute = false,
            };
            start.ArgumentList.Add("-snapshots");
            start.ArgumentList.Add(snapshots);
            start.ArgumentList.Add("-tick-rate");
            start.ArgumentList.Add(tickRate.ToString(CultureInfo.InvariantCulture));
            foreach (string flag in flags)
            {
                start.ArgumentList.Add(flag);
            }

            var host = new LiveHost(Process.Start(start)!, snapshots);
            host.Listen();
            host.ReadReady(host.Expect("ready"));
            return host;
        }

        private void Listen()
        {
            // WORLD_LIVEHOST_STDERR names a file the host's standard error is also kept in, for a
            // run that looks at what the host logged: with GODEBUG=http2debug=2 in the environment,
            // which the host inherits, that is every HTTP/2 frame it read and wrote.
            string? kept = Environment.GetEnvironmentVariable("WORLD_LIVEHOST_STDERR");

            _process.ErrorDataReceived += (sender, e) =>
            {
                if (e.Data != null)
                {
                    lock (_errors)
                    {
                        if (string.IsNullOrEmpty(kept))
                        {
                            _errors.AppendLine(e.Data);
                        }
                        else
                        {
                            File.AppendAllText(kept, e.Data + "\n");
                        }
                    }
                }
            };
            _process.BeginErrorReadLine();

            var reader = new Thread(() =>
            {
                try
                {
                    string? line;
                    while ((line = _process.StandardOutput.ReadLine()) != null)
                    {
                        _lines.Add(line);
                    }
                }
                catch (IOException)
                {
                }
                catch (ObjectDisposedException)
                {
                }

                _lines.CompleteAdding();
            })
            {
                IsBackground = true,
                Name = "livehost output",
            };
            reader.Start();
        }

        /// <summary>Sends one line to the host and returns its answer, which must be of the given kind.</summary>
        private Dictionary<string, string> Ask(string line, string answer)
        {
            _process.StandardInput.WriteLine(line);
            _process.StandardInput.Flush();
            return Expect(answer);
        }

        /// <summary>Reads the host's next line: its first word, and the name=value pairs after it.</summary>
        private Dictionary<string, string> Expect(string kind)
        {
            if (!_lines.TryTake(out string? line, Patience))
            {
                Assert.Fail("the live host said nothing for " + Patience.TotalSeconds + " s, waiting for \"" + kind + "\"\n" + Errors());
            }

            int space = line!.IndexOf(' ');
            string first = space < 0 ? line : line.Substring(0, space);
            Assert.That(first, Is.EqualTo(kind), "the live host answered: " + line + "\n" + Errors());

            // The last value may hold spaces: it runs to the end of the line.
            var values = new Dictionary<string, string>();
            string rest = space < 0 ? "" : line.Substring(space + 1);
            while (rest.Length > 0)
            {
                int equals = rest.IndexOf('=');
                if (equals < 0)
                {
                    break;
                }

                string name = rest.Substring(0, equals);
                rest = rest.Substring(equals + 1);

                int end = name == "state" ? -1 : rest.IndexOf(' ');
                values[name] = end < 0 ? rest : rest.Substring(0, end);
                rest = end < 0 ? "" : rest.Substring(end + 1);
            }

            return values;
        }

        private void ReadReady(Dictionary<string, string> ready)
        {
            AuthUrl = ready["auth"];
            Port = int.Parse(ready["port"], CultureInfo.InvariantCulture);
            StreamEpoch = ulong.Parse(ready["stream_epoch"], CultureInfo.InvariantCulture);
        }

        private string Errors()
        {
            lock (_errors)
            {
                return _errors.Length == 0 ? "" : "its standard error:\n" + _errors;
            }
        }

        /// <summary>
        /// Stops the shard cleanly and boots it again on the same snapshot directory, as a shard that restarted:
        /// a new stream epoch, a new port, and the state and the sequence spaces the snapshot holds.
        /// </summary>
        public void Restart() => ReadReady(Ask("restart", "ready"));

        /// <summary>
        /// Opens a session as the identity from Go, which ends any other session it has, and returns
        /// what a Go <c>sync.Mirror</c> holds after its baseline: the tick, and the state as
        /// canonical JSON.
        /// </summary>
        public (ulong Tick, string State) Mirror(string identity)
        {
            Dictionary<string, string> answer = Ask("mirror " + identity, "mirror");
            return (ulong.Parse(answer["tick"], CultureInfo.InvariantCulture), answer["state"]);
        }

        /// <summary>Sends one Attack as another player, from Go, and returns its reply code.</summary>
        public int Attack(string identity, Entity target, int amount)
        {
            Dictionary<string, string> answer = Ask(
                "attack " + identity + " " + target.Value.ToString(CultureInfo.InvariantCulture) + " "
                + amount.ToString(CultureInfo.InvariantCulture),
                "attacked");
            return int.Parse(answer["code"], CultureInfo.InvariantCulture);
        }

        /// <summary>The session service's counters since the shard's last start.</summary>
        public Dictionary<string, ulong> Stats()
        {
            var stats = new Dictionary<string, ulong>();
            foreach (KeyValuePair<string, string> pair in Ask("stats", "stats"))
            {
                stats[pair.Key] = ulong.Parse(pair.Value, CultureInfo.InvariantCulture);
            }

            return stats;
        }

        public void Dispose()
        {
            try
            {
                if (!_process.HasExited)
                {
                    // The end of its input stops the host cleanly.
                    _process.StandardInput.Close();
                    if (!_process.WaitForExit(15000))
                    {
                        _process.Kill(true);
                    }
                }
            }
            catch (InvalidOperationException)
            {
            }
            catch (IOException)
            {
            }

            _process.Dispose();

            try
            {
                if (Directory.Exists(_snapshots))
                {
                    Directory.Delete(_snapshots, true);
                }
            }
            catch (IOException)
            {
            }
        }
    }

}

/// <summary>
/// Removes the host binary and the snapshot directories when the run's tests are done. It is in no namespace,
/// so it is of the whole assembly: every test that starts a host is covered, whichever namespace
/// it is in.
/// </summary>
[SetUpFixture]
public class LiveHostCleanUp
{
    [OneTimeTearDown]
    public void RemoveTheScratchDirectory() => WorldEngine.World.Tests.Live.LiveHost.CleanUp();
}
