using System;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    public sealed class MotionTests
    {
        private static double Render(MotionBuffer<int> poses, double seconds)
        {
            var (a, b, alpha) = poses.SampleAt(seconds, .05, 4);
            return a + (b - a) * (double)alpha;
        }

        [Test]
        public void BurstIgnoresLateTicksAndDuplicatesCannotDelayTheEndpoint()
        {
            var poses = new MotionBuffer<int>();
            const ulong start = 1UL << 60;
            for (int i = 1; i <= 6; i++) poses.Track(start + (ulong)i, i, 0);
            poses.Track(start + 5, -10, .01);
            poses.Track(start + 6, 6, .02);
            Assert.That(Render(poses, 0), Is.EqualTo(2));
            Assert.That(Render(poses, .025), Is.EqualTo(2.5));
            Assert.That(Render(poses, 1), Is.EqualTo(6));
            poses.Clear();
            Assert.That(poses.HasSamples, Is.False);
            poses.Track(1, 42, 2);
            Assert.That(Render(poses, 2), Is.EqualTo(42));
        }

        [Test]
        public void StationaryGapDoesNotAddASecondOfDelayOnResume()
        {
            var poses = new MotionBuffer<int>();
            poses.Track(1, 1, 0);
            poses.Track(2, 2, .05);
            Assert.That(Render(poses, .2), Is.EqualTo(2));
            poses.Track(22, 3, 1.05);
            Assert.That(Render(poses, 1.05), Is.EqualTo(2));
            Assert.That(Render(poses, 1.075), Is.EqualTo(2.5).Within(.001));
            Assert.That(Render(poses, 1.2), Is.EqualTo(3));
        }

        [TestCase(30)]
        [TestCase(75)]
        public void PollingBetweenSourceTicksDoesNotAddJitter(int fps)
        {
            var poses = new MotionBuffer<int>();
            int next = 0;
            for (int frame = 0; frame < fps * 5; frame++)
            {
                double now = (double)frame / fps;
                while (next <= frame * 20 / fps)
                {
                    poses.Track((ulong)next, next, now);
                    next++;
                }
                double x = Render(poses, now);
                if (frame > fps * 2) Assert.That(now * 20 - x, Is.EqualTo(1).Within(.01));
            }
        }

        [Test]
        public void ADeliveryStallAddsTemporaryHeadroomThenReturnsToOneTick()
        {
            var poses = new MotionBuffer<int>();
            int next = 0;
            double previous = 0;
            for (int frame = 0; frame <= 300; frame++)
            {
                double now = frame / 60d;
                // Rendering continues during a 200 ms stall. Five poses arrive together.
                while ((frame < 30 || frame >= 42) && next <= frame / 3)
                {
                    poses.Track((ulong)next, next, now);
                    next++;
                }
                double x = Render(poses, now);
                Assert.That(x, Is.InRange(previous, next - 1d));
                double delay = now * 20 - x;
                if (frame == 102) Assert.That(delay, Is.InRange(1.5, 2.5));
                if (frame == 300) Assert.That(delay, Is.EqualTo(1).Within(.01));
                previous = x;
            }
        }

        [TestCase(0)]
        [TestCase(.02)]
        public void PlaybackStaysSmoothAtSixtyFramesPerSecond(double jitter)
        {
            var poses = new MotionBuffer<int>();
            int next = 0;
            double previous = 0;
            for (int frame = 0; frame < 600; frame++)
            {
                double now = frame / 60d;
                while (next / 20d + next % 2 * jitter <= now)
                {
                    poses.Track((ulong)next, next, now);
                    next++;
                }
                double x = Render(poses, now);
                Assert.That(x, Is.InRange(previous, next - 1d));
                if (frame > 120)
                {
                    Assert.That(x - previous, Is.InRange(.2, .46));
                    if (jitter == 0) Assert.That(now * 20 - x, Is.EqualTo(1).Within(.01));
                }
                previous = x;
            }
        }

        [Test]
        public void SteadyPlaybackDoesNotAllocatePerPoseOrFrame()
        {
            var poses = new MotionBuffer<int>();
            for (int i = 0; i < 50; i++) poses.Track((ulong)i, i, i / 20d);
            Render(poses, 2.5);
            long start = GC.GetAllocatedBytesForCurrentThread();
            for (int i = 50; i < 1050; i++)
            {
                poses.Track((ulong)i, i, i / 20d);
                Render(poses, i / 20d);
                Render(poses, i / 20d + .025);
            }
            long bytes = GC.GetAllocatedBytesForCurrentThread() - start;
            Assert.That(bytes, Is.Zero);
        }

        [Test]
        public void SparseSamplesKeepMovingAcrossEmptyAndLateFrames()
        {
            var motion = new MotionBuffer<int>(4);
            const ulong start = 1UL << 60;
            motion.Push(start, 0);
            motion.Push(start + 4, 4);
            Assert.That(motion.Sample(start + 4, .5), Is.EqualTo((0, 4, .125f)));
            Assert.That(motion.Sample(start + 4, 2), Is.EqualTo((0, 4, .5f)));
            Assert.That(motion.Sample(start + 5, 0), Is.EqualTo((0, 4, .5f)));
            motion.Push(start + 8, 8);
            Assert.That(motion.Sample(start + 9, 0), Is.EqualTo((4, 8, .25f)));
            motion.Clear();
            motion.Push(1, 30);
            Assert.That(motion.Sample(1, 0), Is.EqualTo((30, 30, 1f)));
            motion.Push(2, 31);
            motion.Push(1, 100);
            Assert.That(motion.Sample(1, 0), Is.EqualTo((100, 100, 1f)));
        }

        [Test]
        public void AutomaticDelayFollowsCadenceAndNeverRewindsWhileJitterIncreases()
        {
            var motion = new MotionBuffer<int>();
            motion.Push(1, 1);
            motion.Push(5, 5);
            Assert.That(motion.Sample(5, 2), Is.EqualTo((1, 5, .5f)));
            Assert.That(motion.Sample(5, 2, 3), Is.EqualTo((1, 5, .5f)));
            motion.Push(9, 9);
            Assert.That(motion.Sample(9, 0, 1), Is.EqualTo((1, 5, .75f)));
            motion.Clear();
            motion.Push(999, 100);
            motion.Push(1000, 101);
            Assert.That(motion.Sample(1000, .5), Is.EqualTo((100, 101, .5f)));
        }

        [Test]
        public void ReconcileReplaysOnlyUnacknowledgedMovement()
        {
            var first = new TaskCompletionSource<Result>();
            var second = new TaskCompletionSource<Result>();
            int sent = 0;
            var motion = new Prediction<int, int>(_ => ++sent == 1 ? first.Task : second.Task,
                (x, step, tick) => x + step);
            _ = motion.Submit(7, 1);
            _ = motion.Submit(8, 2);
            Assert.That(motion.Sample(0), Is.EqualTo(3));
            first.SetResult(new Result(ResultCode.Rejected, "blocked"));
            Assert.That(motion.Sample(0), Is.EqualTo(2));
            second.SetResult(new Result(ResultCode.Ok, ""));
            Assert.That(motion.Sample(1), Is.EqualTo(1));
            Assert.That(sent, Is.EqualTo(2));
        }
    }
}
