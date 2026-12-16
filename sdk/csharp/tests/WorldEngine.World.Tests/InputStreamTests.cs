using System;
using System.Collections.Generic;
using System.Threading.Tasks;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    public sealed class InputStreamTests
    {
        [Test]
        public void FrameSimulatesEveryStepButEncodesOnlyOneBatch()
        {
            var sent = new List<InputFrame<int>[]>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                sent.Add(batch.ToArray());
                return Task.CompletedTask;
            });
            var clock = new FixedStepClock();
            var frame = stream.Advance(0, 1, clock.Advance(.31, .05));
            Assert.That(clock.Alpha, Is.EqualTo(.2).Within(.00001));
            Assert.That(frame, Is.EqualTo((5, 6, 6)));
            Assert.That(sent.Count, Is.EqualTo(1));
            Assert.That(sent[0].Length, Is.EqualTo(6));
            stream.QueueSnapshot(2, 3);
            stream.QueueSnapshot(5, 6);
            var replay = new List<int>();
            frame = stream.Advance(frame.Current, 2, clock.Advance(.29, .05),
                (before, after) => { replay.Add(after); return after; }, dx => dx * 2);
            Assert.That(replay, Is.EqualTo(new[] { 7, 7 }), "both poses use the original velocities");
            Assert.That(frame, Is.EqualTo((17, 19, 6)));
            Assert.That(sent.Count, Is.EqualTo(2));
            Assert.That(sent[1].Length, Is.EqualTo(7));
            Assert.That(sent[1][0].Input, Is.EqualTo(2));
            Assert.That(sent[1][0].Sequence, Is.EqualTo(6));
            Assert.That(sent[1][6].Sequence, Is.EqualTo(12));
            Assert.That(clock.Alpha, Is.EqualTo(0).Within(.00001));
        }

        [Test]
        public void TheFirstUploadAfterCongestionIncludesThisFramesRelease()
        {
            var pending = new TaskCompletionSource<bool>();
            var sent = new List<int>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                sent.Add(batch[^1].Input);
                return pending.Task;
            });
            int x = 0;
            for (int i = 0; i < 5; ++i) x = stream.Advance(x, 1, 1).Current;
            Assert.That(sent.Count, Is.EqualTo(4));
            pending.SetResult(true);
            var release = stream.Advance(x, 0, 1);
            Assert.That(release, Is.EqualTo((5, 5, 1)));
            Assert.That(sent, Is.EqualTo(new[] { 1, 1, 1, 1, 0 }));
            stream.QueueSnapshot(6, 5);
            stream.Advance(5, 0, 0);
            Assert.That(stream.Pending.Length, Is.Zero);
        }

        [Test]
        public void AFailedUploadIsVisibleEvenWhenNoMoreStepsAreSent()
        {
            var upload = new TaskCompletionSource<bool>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, _ => upload.Task);
            stream.Advance(0, 1, 1);
            stream.QueueSnapshot(1, 1);
            stream.Advance(1, 0, 0);
            upload.SetException(new InvalidOperationException("late failure"));
            Assert.That(stream.LastSendError?.Message, Is.EqualTo("late failure"));
            Assert.That(stream.Pending.Length, Is.Zero);

            upload = new TaskCompletionSource<bool>();
            stream.Advance(1, 1, 1);
            stream.Resume(2);
            upload.SetException(new InvalidOperationException("old baseline"));
            Assert.That(stream.LastSendError, Is.Null);
        }

        [Test]
        public void FrameThrottlesAtTheWindowAndRetriesAfterImmediateCarrierFailure()
        {
            var sent = new List<uint>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                sent.Add(batch[^1].Sequence);
                if (sent.Count == 1) throw new InvalidOperationException();
                return Task.CompletedTask;
            }, window: 3);
            var frame = stream.Advance(1, 2, 50);
            Assert.That(frame, Is.EqualTo((7, 7, 3)));
            Assert.That(stream.LastSendError, Is.TypeOf<InvalidOperationException>());
            stream.Advance(7, 2, 4);
            Assert.That(sent, Is.EqualTo(new[] { 3u, 3u }));
            stream.QueueSnapshot(3, 7);
            stream.Advance(7, 2, 0);
            Assert.That(stream.Pending.Length, Is.Zero);
            Assert.Throws<ArgumentOutOfRangeException>(() => stream.Advance(0, 1, -1));
        }

        [Test]
        public void StepClockKeepsElapsedSecondsAcrossRateChangesAndResetsOnHandoff()
        {
            var clock = new FixedStepClock();
            Assert.That(clock.Advance(.12, .1), Is.EqualTo(1));
            Assert.That(clock.Advance(.02, .04), Is.EqualTo(1));
            Assert.That(clock.Advance(.333, .05), Is.EqualTo(6));
            clock.Reset();
            Assert.That(clock.Alpha, Is.Zero);
            Assert.That(clock.Advance(.02, .05), Is.Zero);
            Assert.Throws<ArgumentOutOfRangeException>(() => clock.Advance(double.NaN, .05));
            Assert.Throws<ArgumentOutOfRangeException>(() => clock.Advance(-1, .05));
            Assert.Throws<ArgumentOutOfRangeException>(() => clock.Advance(0, 0));
        }

        [Test]
        public void RepliesNeverRetireInputsAndReconciliationReplaysOnlyTheUnconfirmedSuffix()
        {
            var restored = new List<int>();
            var batches = new List<InputFrame<int>[]>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                batches.Add(batch.ToArray());
                return Task.CompletedTask;
            }, restore: restored.Add);
            int x = 0;
            stream.TryStep(ref x, 2);
            stream.TryStep(ref x, 3);
            stream.TryStep(ref x, 4);
            Assert.That(x, Is.EqualTo(9));
            Assert.That(stream.Pending.Length, Is.EqualTo(3));
            stream.QueueSnapshot(1, 1);
            stream.QueueSnapshot(2, 4);
            for (int i = 0; i < 50; i++) stream.QueueSnapshot((uint)(i % 3), 999);
            Assert.That(stream.TryReconcile(out x), Is.True);
            Assert.That(x, Is.EqualTo(8));
            Assert.That(stream.TryReconcile(out x), Is.True);
            Assert.That(x, Is.EqualTo(8));
            Assert.That(stream.TryReconcile(out _), Is.False);
            Assert.That(restored, Is.EqualTo(new[] { 1, 4 }));
            Assert.That(stream.DroppedSnapshots, Is.Zero);
            stream.UpdatePending(dx => dx * 2);
            stream.TryStep(ref x, 0);
            Assert.That(batches[3].Length, Is.EqualTo(2));
            Assert.That(batches[3][0].Sequence, Is.EqualTo(3));
            Assert.That(batches[3][0].Input, Is.EqualTo(8));
            Assert.That(batches[3][1].Input, Is.Zero);
            Assert.That(batches[2][2].Input, Is.EqualTo(4));
        }

        [Test]
        public void StalledUploadHoldsAtWindowAndCatchesUpWithOneCompletePrefix()
        {
            var uploads = new List<TaskCompletionSource<bool>>();
            var sent = new List<InputFrame<int>[]>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                sent.Add(batch.ToArray());
                var done = new TaskCompletionSource<bool>();
                uploads.Add(done);
                return done.Task;
            }, window: 11);
            int x = 0;
            for (int i = 0; i < 36; ++i)
                Assert.That(stream.TryStep(ref x, 1), Is.EqualTo(i < 11));
            Assert.That(x, Is.EqualTo(11));
            Assert.That(sent.Count, Is.EqualTo(4));
            uploads[2].SetResult(true);
            Assert.That(stream.TryStep(ref x, 0), Is.False);
            Assert.That(sent.Count, Is.EqualTo(5));
            for (int i = 0; i < 11; i++) Assert.That(sent[4][i].Sequence, Is.EqualTo(i + 1));
            stream.QueueSnapshot(11, 9);
            Assert.That(stream.TryReconcile(out x), Is.True);
            Assert.That(x, Is.EqualTo(9));
            uploads[4].SetResult(true);
            Assert.That(stream.TryStep(ref x, 0), Is.True);
            Assert.That(sent[5][0].Sequence, Is.EqualTo(12));
            Assert.That(sent[5][0].Input, Is.Zero);
        }

        [Test]
        public void LastReleaseDrainsWhenRenderingContinuesWithoutANewInput()
        {
            var done = new TaskCompletionSource<bool>();
            var sent = new List<int>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                sent.Add(batch[^1].Input);
                return done.Task;
            });
            int x = 0;
            foreach (int dx in new[] { 1, 1, 1, 1, 0 }) stream.TryStep(ref x, dx);
            Assert.That(sent.Count, Is.EqualTo(4));
            done.SetResult(true);
            stream.QueueSnapshot(4, 4);
            Assert.That(stream.TryReconcile(out _), Is.True);
            Assert.That(stream.TryReconcile(out _), Is.False);
            Assert.That(sent, Is.EqualTo(new[] { 1, 1, 1, 1, 0 }));
        }

        [Test]
        public void ThrottledStepsRetryWithTheSameSequenceAfterARefusal()
        {
            int n = 0;
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                Assert.That(batch[0].Sequence, Is.EqualTo(1));
                n++;
                return Task.FromException(new InvalidOperationException("busy"));
            }, window: 1);
            int x = 0;
            for (int i = 0; i < 5; ++i) stream.TryStep(ref x, 1);
            Assert.That(n, Is.EqualTo(2));
            Assert.That(x, Is.EqualTo(1));
            Assert.That(stream.LastSendError?.Message, Is.EqualTo("busy"));
        }

        [Test]
        public void RejoinCanRollBackWithoutReusingNumbersOrApplyingOldSnapshots()
        {
            var stream = new InputStream<int, int>((x, dx) => x + dx, _ => Task.CompletedTask);
            int x = 0;
            stream.Resume(41);
            stream.TryStep(ref x, 2);
            stream.QueueSnapshot(42, 100);
            stream.Resume(2);
            Assert.That(stream.TryReconcile(out _), Is.False);
            Assert.That(stream.Confirmed, Is.EqualTo(2));
            stream.TryStep(ref x, 3);
            Assert.That(stream.Pending.Length, Is.EqualTo(1));
            Assert.That(stream.Pending[0].Sequence, Is.EqualTo(43));
            stream.Discard();
            stream.QueueSnapshot(43, 0);
            Assert.That(stream.TryReconcile(out _), Is.False);
            stream.Resume(uint.MaxValue);
            Assert.Throws<InvalidOperationException>(() => stream.TryStep(ref x, 1));
            Assert.That(x, Is.EqualTo(5));
        }

        [Test]
        public void IdleTicksRetryTheSuffixThenStopWhenTheReleaseIsConfirmed()
        {
            var sent = new List<uint>();
            var stream = new InputStream<int, int>((x, dx) => x + dx, batch =>
            {
                sent.Add(batch[0].Sequence);
                return Task.CompletedTask;
            });
            int x = 0;
            stream.TryStep(ref x, 1);
            stream.TryStep(ref x, 0);
            stream.QueueSnapshot(1, 1);
            Assert.That(stream.TryReconcile(out x), Is.True);
            for (int i = 0; i < 4; i++) stream.Idle();
            Assert.That(sent, Is.EqualTo(new[] { 1u, 1u, 2u }));
            stream.QueueSnapshot(2, 1);
            Assert.That(stream.TryReconcile(out x), Is.True);
            for (int i = 0; i < 20; i++) stream.Idle();
            Assert.That(sent.Count, Is.EqualTo(3));
        }

        [Test]
        public void BurstKeepsTheNewestSnapshotsAndAReplacementCanDiscardQueuedPoses()
        {
            var stream = new InputStream<int, int>((x, dx) => x + dx, _ => Task.CompletedTask);
            for (int i = 1; i <= 34; i++) stream.QueueSnapshot((uint)i, i);
            Assert.That(stream.DroppedSnapshots, Is.EqualTo(2));
            Assert.That(stream.TryReconcile(out int x), Is.True);
            Assert.That(x, Is.EqualTo(3));
            stream.ClearSnapshots();
            stream.QueueSnapshot(4, 100);
            Assert.That(stream.TryReconcile(out x), Is.True);
            Assert.That(x, Is.EqualTo(100));
            Assert.Throws<ArgumentOutOfRangeException>(() => stream.Window = 129);
            Assert.Throws<ArgumentOutOfRangeException>(() => stream.Window = 0);
        }
    }
}
