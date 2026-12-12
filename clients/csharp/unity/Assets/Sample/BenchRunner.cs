using System;
using Unity.Profiling;
using UnityEngine.Scripting;
using WorldEngine.Cardinal.Bench;

namespace WorldEngine.Cardinal.UnitySample
{
    /// <summary>
    /// Runs <see cref="FrameBench"/> in the player and reports what each case allocates.
    /// </summary>
    /// <remarks>
    /// What can be read depends on the build. Under IL2CPP
    /// <c>GC.GetAllocatedBytesForCurrentThread</c> always answers 0, and
    /// <c>GC.GetTotalAllocatedBytes</c> is not in Unity's .NET Standard 2.1 profile at all. That leaves:
    /// <list type="bullet">
    /// <item>In a development build, the profiler counters "GC Allocated In Frame" and "GC
    /// Allocation In Frame Count", read through <see cref="ProfilerRecorder"/>: exact bytes and
    /// exact counts. A release build has no such counters.</item>
    /// <item>In any build, the growth of the managed heap in use while the collector is off. The
    /// heap grows by blocks of 4096 bytes, each cut into slots of one size, so this tells of an
    /// allocation only once a block of its size is full: over 1000 rounds, about 4 bytes per round.
    /// The two controls show what it reads for one small object per round.</item>
    /// </list>
    /// The collector stays off for the whole run, so that nothing it takes back is handed out again
    /// unseen.
    /// <para>
    /// A Linux desktop player stands in here for a device build. What managed code allocates is
    /// settled when IL2CPP turns it into C++, the same step for every target, so a phone built
    /// with the same code generation option should make the same objects, of the same size on any
    /// 64-bit one. That is an argument, not a measurement: no phone ran this, and what a
    /// collection costs on a phone's processor is not measured at all.
    /// </para>
    /// </remarks>
    internal static class BenchRunner
    {
        public static int Run(string corpusDirectory)
        {
            GarbageCollector.Mode mode = GarbageCollector.GCMode;
            using var meter = new PlayerMeter();

            try
            {
                SampleMain.Say(
                    "BENCH runtime: " + SampleMain.Player + ", "
                    + (meter.Exact
                        ? "bytes and counts from the profiler counters \"GC Allocated In Frame\" and \"GC Allocation In Frame Count\""
                        : "no profiler counters in this build: heap growth only")
                    + ", heap growth from GC.GetTotalMemory with the collector off");

                GC.Collect();
                GarbageCollector.GCMode = GarbageCollector.Mode.Disabled;
                int collections = GC.CollectionCount(0);

                foreach (BenchResult result in new FrameBench(corpusDirectory, meter).Run())
                {
                    SampleMain.Say("BENCH " + result);
                }

                SampleMain.Say("BENCH collections during the run: " + (GC.CollectionCount(0) - collections));
                SampleMain.Say("BENCH done");
                return 0;
            }
            catch (Exception failure)
            {
                SampleMain.Say("BENCH failed: " + failure);
                return 1;
            }
            finally
            {
                GarbageCollector.GCMode = mode;
            }
        }

        private sealed class PlayerMeter : IAllocationMeter, IDisposable
        {
            private ProfilerRecorder _bytes = ProfilerRecorder.StartNew(ProfilerCategory.Memory, "GC Allocated In Frame");
            private ProfilerRecorder _count = ProfilerRecorder.StartNew(ProfilerCategory.Memory, "GC Allocation In Frame Count");
            private long _bytesBefore;
            private long _countBefore;
            private long _heapBefore;

            /// <summary>Whether this build has the counters that give exact bytes and counts.</summary>
            public bool Exact => _bytes.Valid && _count.Valid;

            // The counters are of the frame, and the whole bench runs inside one.
            public void Begin()
            {
                _heapBefore = GC.GetTotalMemory(false);
                _bytesBefore = Exact ? _bytes.CurrentValue : 0;
                _countBefore = Exact ? _count.CurrentValue : 0;
            }

            public Allocation End()
            {
                long bytes = Exact ? _bytes.CurrentValue - _bytesBefore : -1;
                long count = Exact ? _count.CurrentValue - _countBefore : -1;
                return new Allocation(bytes, count, GC.GetTotalMemory(false) - _heapBefore);
            }

            public void Dispose()
            {
                _bytes.Dispose();
                _count.Dispose();
            }
        }
    }
}
