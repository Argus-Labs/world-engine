using System;
using System.Collections.Generic;
using NUnit.Framework;
using WorldEngine.Cardinal.Bench;

namespace WorldEngine.Cardinal.Tests.Unity
{
    /// <summary>
    /// Runs the bench of the Unity sample on .NET: the file clients/csharp/unity/Assets/Sample/FrameBench.cs,
    /// compiled into the tests as it stands. What it prints here is the .NET number to hold beside
    /// the one an IL2CPP player prints for the same case, and what it asserts is what
    /// <see cref="AllocationTests"/> asserts of the same frames, so the bench cannot drift from them.
    /// </summary>
    public class FrameBenchTests
    {
        /// <summary>Exact bytes, from the runtime's own count for the thread. .NET has no count of objects.</summary>
        private sealed class ThreadMeter : IAllocationMeter
        {
            private long _before;

            public void Begin() => _before = GC.GetAllocatedBytesForCurrentThread();

            public Allocation End() => new Allocation(GC.GetAllocatedBytesForCurrentThread() - _before, -1, -1);
        }

        private static BenchResult Find(List<BenchResult> results, string start)
        {
            BenchResult? found = null;
            foreach (BenchResult result in results)
            {
                if (result.Name.StartsWith(start, StringComparison.Ordinal))
                {
                    Assert.That(found, Is.Null, "two cases start with \"" + start + "\"");
                    found = result;
                }
            }

            Assert.That(found, Is.Not.Null, "no case starts with \"" + start + "\"");
            return found!;
        }

        [Test]
        public void TheBenchOfTheUnitySampleCostsOnDotNetWhatTheAllocationTestsSay()
        {
            List<BenchResult> results = new FrameBench(CorpusFile.Directory, new ThreadMeter()).Run();

            foreach (BenchResult result in results)
            {
                TestContext.Progress.WriteLine("bench (.NET " + Environment.Version + "): " + result);
            }

            Assert.That(results, Has.Count.EqualTo(13));

            // The meter reads nothing of nothing, and an object of an object.
            Assert.That(Find(results, "control: a round that allocates nothing").BytesPerUnit, Is.EqualTo(0));
            Assert.That(Find(results, "control: a round that makes one byte[24]").BytesPerUnit, Is.InRange(40.0, 64.0));
            Assert.That(Find(results, "control: a round that makes one object").BytesPerUnit, Is.InRange(16.0, 32.0));

            Assert.That(Find(results, "rows of numbers (Position), no handlers").BytesPerUnit, Is.EqualTo(0));
            Assert.That(Find(results, "rows of numbers, a table handler").BytesPerUnit, Is.EqualTo(0));
            Assert.That(Find(results, "rows with one 7-character string each").BytesPerUnit,
                Is.InRange(FrameBench.Rows * 30.0, FrameBench.Rows * 56.0));
            Assert.That(Find(results, "300 rows removed or 300 rows added").BytesPerUnit, Is.EqualTo(0));
            Assert.That(Find(results, "300 events of numbers").BytesPerUnit, Is.EqualTo(0));
            Assert.That(Find(results, "one command sent and answered").BytesPerUnit, Is.LessThan(400));

            // The scenario synthetic has rows with strings and lists in them, which cost what they hold;
            // its hello is a handful of numbers.
            BenchResult first = Find(results, "the scenario synthetic, played for the first time");
            Assert.That(first.Units, Is.EqualTo(7), "the messages of the scenario synthetic");
            Assert.That(Find(results, "the scenario synthetic on a new session: its hello").Units, Is.EqualTo(FrameBench.Plays));
            Assert.That(Find(results, "the scenario synthetic on a new session: a part of its baseline").Units, Is.EqualTo(2 * FrameBench.Plays));
            Assert.That(Find(results, "the scenario synthetic on a new session: a tick frame").Units, Is.EqualTo(4 * FrameBench.Plays));
        }
    }
}
