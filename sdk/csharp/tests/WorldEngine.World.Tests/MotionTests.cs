using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    public sealed class MotionTests
    {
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
