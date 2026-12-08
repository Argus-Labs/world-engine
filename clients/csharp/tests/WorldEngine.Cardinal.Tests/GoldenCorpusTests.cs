using System;
using System.Collections.Generic;
using System.Linq;
using NUnit.Framework;

namespace WorldEngine.Cardinal.Tests
{
    /// <summary>
    /// Plays every scenario of the golden corpus to a session made from the generated code and
    /// requires, step by step, exactly the state, the trace and the bytes the Go side wrote down.
    /// Each scenario is played twice at once: to a session with a listener on everything, which
    /// gives the trace, and to one with no listener at all, which must hold the same state.
    /// </summary>
    public class GoldenCorpusTests
    {
        /// <summary>The generated schema each corpus schema name stands for.</summary>
        private static readonly Dictionary<string, Func<Schema>> Schemas = new Dictionary<string, Func<Schema>>
        {
            ["shatter"] = () => Shard.Combat.CombatSchema.Schema,
            ["shapes"] = () => Shard.Shapes.ShapesSchema.Schema,
            ["synthetic"] = () => Synthetic.Combat.CombatSchema.Schema,
        };

        private static IEnumerable<TestCaseData> Scenarios()
        {
            foreach (CorpusFile file in CorpusFile.LoadAll())
            {
                yield return new TestCaseData(file).SetArgDisplayNames(file.Name);
            }
        }

        [TestCaseSource(nameof(Scenarios))]
        public void ScenarioDecodesToWhatGoExpects(object scenario)
        {
            Tally tally = Play((CorpusFile)scenario);

            TestContext.Out.WriteLine(scenario + ": " + tally);
        }

        // An empty directory, or one that lacks a shard's scenarios, must not pass for a corpus that
        // decodes.
        [Test]
        public void TheWholeCorpusIsHere()
        {
            List<CorpusFile> files = CorpusFile.LoadAll();
            var total = new Tally();

            foreach (CorpusFile file in files)
            {
                total.Add(Play(file));
            }

            Assert.That(files.Select(f => f.SchemaName).Distinct().OrderBy(n => n, StringComparer.Ordinal),
                Is.EqualTo(Schemas.Keys.OrderBy(n => n, StringComparer.Ordinal)), "the schemas the corpus covers");
            Assert.That(total.Messages, Is.GreaterThan(0));

            // A session decodes an event only for somebody who listens. The one event of the corpus
            // that is not a valid payload therefore ends the session that listens and is passed
            // over by the one that does not: the only place the two may part.
            Assert.That(total.Unheard, Is.EqualTo(new[] { "shapes-malformed" }),
                "the scenarios in which only the session with listeners found a message malformed");

            TestContext.Progress.WriteLine("golden corpus: " + files.Count + " scenarios, " + total);
        }

        private static Tally Play(CorpusFile file)
        {
            Assert.That(Schemas.TryGetValue(file.SchemaName, out Func<Schema>? schema), Is.True,
                file.Name + ": no generated code for schema \"" + file.SchemaName + "\"");

            var player = new CorpusPlayer(schema!());
            var bare = new BarePlayer(schema!());
            bool parted = false;
            var tally = new Tally();

            foreach (CorpusStep step in file.Steps)
            {
                string holds = player.Play(step);
                string at = file.Name + ".golden:" + step.Line + " (" + step.Verb + ")";

                if (step.Want != null)
                {
                    Assert.That(holds, Is.EqualTo(step.Want), at);
                }
                else
                {
                    Assert.That(CorpusPlayer.Sha256(holds), Is.EqualTo(step.WantSha256), at);
                }

                tally.Steps++;
                if (step.Verb == "recv")
                {
                    tally.Messages++;
                }

                // The session nobody listens to holds the same state after the same step.
                bare.Play(step);
                parted = parted && step.Verb != "session";
                if (parted)
                {
                    continue;
                }

                if (player.Session.Status == SessionStatus.Faulted)
                {
                    // What a malformed message left behind is not defined.
                    if (bare.Status != SessionStatus.Faulted)
                    {
                        parted = true;
                        tally.Unheard.Add(file.Name);
                    }

                    continue;
                }

                Assert.That(bare.Status, Is.EqualTo(player.Session.Status), at + ", with no listeners");
                Assert.That(bare.State(), Is.EqualTo(StateOf(holds)), at + ", with no listeners");
                tally.Bare += 2;
            }

            tally.Checks = tally.Steps + tally.Bare + player.Checks;

            return tally;
        }

        /// <summary>Returns the "state" member of what a session holds: the last one, and the only one outside a string.</summary>
        private static string StateOf(string holds)
        {
            const string member = ",\"state\":";
            int at = holds.IndexOf(member, StringComparison.Ordinal);
            Assert.That(at, Is.GreaterThan(0));

            return holds.Substring(at + member.Length, holds.Length - at - member.Length - 1);
        }

        private sealed class Tally
        {
            public int Messages;
            public int Steps;
            public int Bare;
            public int Checks;
            public List<string> Unheard = new List<string>();

            public void Add(Tally other)
            {
                Messages += other.Messages;
                Steps += other.Steps;
                Bare += other.Bare;
                Checks += other.Checks;
                Unheard.AddRange(other.Unheard);
            }

            public override string ToString() =>
                Messages + " server messages, " + Steps + " steps each compared with the expected JSON, " + Checks + " assertions (" +
                Bare + " of them on a session with no listeners)";
        }
    }
}
