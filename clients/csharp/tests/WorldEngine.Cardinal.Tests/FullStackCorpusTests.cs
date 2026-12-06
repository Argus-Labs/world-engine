using System;
using System.IO;
using System.Linq;
using NUnit.Framework;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// Plays one real session of the Rampage example shard to the generated Rampage code:
    /// fullstack-rampage.golden, beside this file, holds every server message a Go client received
    /// from the shard binary over the real transport, on one stream and, after a reconnect, on a
    /// second, with the commands the client sent in between. After every step it says what a client
    /// must hold, as the Go reference client holds it.
    /// <para>
    /// The frames are not built for a test. The shard ran the whole game, so they carry the types
    /// of its arena module as well as combat's, under type IDs the code generated from combat's
    /// lock does not know: the session has to pass over them and still end up with exactly the
    /// state, the trace and the bytes the reference has.
    /// </para>
    /// <para>
    /// pkg/next/examples/rampage/fullstack records the file (TestRecordedSession, with -update) and
    /// checks it against the Go reference without.
    /// </para>
    /// </summary>
    public class FullStackCorpusTests
    {
        private const string FileName = "fullstack-rampage.golden";

        /// <summary>
        /// The recording, in the directory of the tests' sources: the file CARDINAL_FULLSTACK_CORPUS
        /// names, or the checked-in one of the repository the tests were built in.
        /// </summary>
        private static string CorpusPath
        {
            get
            {
                string? named = Environment.GetEnvironmentVariable("CARDINAL_FULLSTACK_CORPUS");
                if (!string.IsNullOrEmpty(named))
                {
                    return named;
                }

                for (DirectoryInfo? at = new DirectoryInfo(TestContext.CurrentContext.TestDirectory); at != null; at = at.Parent)
                {
                    string file = Path.Combine(
                        at.FullName, "clients", "csharp", "tests", "WorldEngine.Cardinal.Tests", FileName);
                    if (File.Exists(file))
                    {
                        return file;
                    }
                }

                throw new FileNotFoundException(
                    "no " + FileName + " above " + TestContext.CurrentContext.TestDirectory + "; set CARDINAL_FULLSTACK_CORPUS");
            }
        }

        [Test]
        public void RecordedSessionDecodesToWhatGoExpects()
        {
            CorpusFile file = CorpusFile.Load(CorpusPath);

            Assert.That(file.SchemaName, Is.EqualTo("rampage"), "the frames are for the code generated from combat's lock");

            Schema schema = Rampage.Combat.CombatSchema.Schema;
            var player = new CorpusPlayer(schema);
            var bare = new BarePlayer(schema);

            int messages = 0;
            int compared = 0;

            foreach (CorpusStep step in file.Steps)
            {
                string holds = player.Play(step);
                string at = FileName + ":" + step.Line + " (" + step.Verb + ")";

                if (step.Want != null)
                {
                    Assert.That(holds, Is.EqualTo(step.Want), at);
                }
                else
                {
                    Assert.That(CorpusPlayer.Sha256(holds), Is.EqualTo(step.WantSha256), at);
                }

                compared++;
                if (step.Verb == "recv")
                {
                    messages++;
                }

                // Real frames are well formed: the session never gives up on one.
                Assert.That(player.Session.Status, Is.Not.EqualTo(SessionStatus.Faulted), at);

                // A session nobody listens to holds the same state after the same step.
                bare.Play(step);
                Assert.That(bare.Status, Is.EqualTo(player.Session.Status), at + ", with no listeners");
                Assert.That(bare.State(), Is.EqualTo(StateOf(holds)), at + ", with no listeners");
            }

            // It is a session worth decoding: two streams, commands that were answered, and a fight
            // in the state at the end.
            Assert.That(file.Steps.Count(s => s.Verb == "connect"), Is.EqualTo(2), "the session has one reconnect in it");
            Assert.That(file.Steps.Count(s => s.Verb == "command"), Is.GreaterThan(0));
            Assert.That(messages, Is.GreaterThan(100));
            Assert.That(player.Session.PendingCommands, Is.EqualTo(0), "every command was answered");

            int rows = player.Session.State.Tables.Sum(table => table.Count);
            Assert.That(rows, Is.GreaterThan(100), "rows of combat's tables at the end");

            TestContext.Progress.WriteLine(
                "full-stack corpus: " + messages + " real server messages, " + compared +
                " steps each compared with the expected JSON, " + player.Checks + " further assertions, " +
                rows + " rows held at the end");
        }

        /// <summary>Returns the "state" member of what a session holds: the last one, and the only one outside a string.</summary>
        private static string StateOf(string holds)
        {
            const string member = ",\"state\":";
            int at = holds.IndexOf(member, StringComparison.Ordinal);
            Assert.That(at, Is.GreaterThan(0));

            return holds.Substring(at + member.Length, holds.Length - at - member.Length - 1);
        }
    }
}
