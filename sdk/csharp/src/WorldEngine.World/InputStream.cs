using System;
using System.Collections.Generic;
using System.Threading.Tasks;

namespace WorldEngine.World
{
    /// <summary>One fixed step. Sequence starts at one and never wraps within an avatar.</summary>
    public readonly struct InputFrame<T>
    {
        internal InputFrame(uint sequence, T input) => (Sequence, Input) = (sequence, input);
        public uint Sequence { get; }
        public T Input { get; }
    }

    /// <summary>Encode the batch before returning. The span is borrowed only for this call.</summary>
    public delegate Task InputSender<T>(ReadOnlySpan<InputFrame<T>> batch);

    /// <summary>
    /// Predict one avatar on the simulation thread. Only a snapshot acknowledges steps.
    /// A command reply frees upload capacity, even when the command was refused.
    /// </summary>
    public sealed class InputStream<TState, TInput>
    {
        private const int MaxSnapshots = 32;
        // Bound the transport's queue even if replies take longer than the entire prediction window.
        private const int MaxUploads = 4;
        private readonly Func<TState, TInput, TState> _simulate;
        private readonly InputSender<TInput> _send;
        private readonly Action<TState>? _restore;
        private readonly Queue<(uint Through, TState State)> _snapshots = new(MaxSnapshots);
        private readonly List<(uint Through, Task Send)> _uploads = new(MaxUploads);
        private InputFrame<TInput>[] _pending = Array.Empty<InputFrame<TInput>>();
        private int _count, _window, _quietTicks;
        private uint _issued, _queued;
        private bool _unsent;
        private Exception? _lastSendError;

        /// <param name="simulate">Advance one fixed tick, without one-time effects. Also called during replay.</param>
        /// <param name="send">Send the pending prefix in sequence order, including unconfirmed steps.</param>
        /// <param name="window">Maximum speculative steps. Match the server's catch-up budget.</param>
        /// <param name="restore">Optional. Reset an external physics solver before replaying inputs.</param>
        public InputStream(Func<TState, TInput, TState> simulate, InputSender<TInput> send,
            int window = 12, Action<TState>? restore = null)
        {
            _simulate = simulate ?? throw new ArgumentNullException(nameof(simulate));
            _send = send ?? throw new ArgumentNullException(nameof(send));
            _restore = restore;
            Window = window;
        }

        /// <summary>Shrinking the window pauses new steps until outstanding inputs drain.</summary>
        public int Window
        {
            get => _window;
            set
            {
                if (value < 1 || value > 128) throw new ArgumentOutOfRangeException(nameof(value));
                if (value > _pending.Length) Array.Resize(ref _pending, value);
                _window = value;
            }
        }

        public uint Confirmed { get; private set; }
        public ReadOnlySpan<InputFrame<TInput>> Pending => _pending.AsSpan(0, _count);
        public int DroppedSnapshots { get; private set; }
        public int CoalescedBatches { get; private set; }
        /// <summary>Includes late failures even if no new input has been sent. Reset on Resume.</summary>
        public Exception? LastSendError
        {
            get
            {
                CollectUploads();
                return _lastSendError;
            }
        }

        /// <summary>
        /// Run one render frame. Drain every queued pose, then simulate all available
        /// ticks, sending at most one batch. Pass zero ticks between simulation steps.
        /// Previous and Current are the final two poses for interpolation. Hold the
        /// old interpolation pair between steps unless a correction replaced it.
        /// </summary>
        /// <param name="reconcile">Choose the pose to keep after replay, given the old prediction
        /// and the corrected pose. By default accept the correction.</param>
        /// <param name="updatePending">Optional change to the remaining inputs after replay,
        /// before the next fixed step, for example when movement speed changes.</param>
        public (TState Previous, TState Current, int Advanced) Advance(TState state, TInput input, int ticks,
            Func<TState, TState, TState>? reconcile = null, Func<TInput, TInput>? updatePending = null)
        {
            if (ticks < 0) throw new ArgumentOutOfRangeException(nameof(ticks));
            // A newly available upload slot should include this frame's input.
            // Don't send a stale prefix while draining the last snapshot.
            while (_snapshots.Count != 0 && TryReconcile(out var corrected))
                state = reconcile == null ? corrected : reconcile(state, corrected);

            if (ticks > 0 && updatePending != null) UpdatePending(updatePending);
            return Step(state, input, ticks);
        }

        /// <summary>Run one step, or hold position and retry the outstanding batch under backpressure.</summary>
        public bool TryStep(ref TState state, TInput input)
        {
            var frame = Step(state, input, 1);
            state = frame.Current;
            return frame.Advanced != 0;
        }

        private (TState Previous, TState Current, int Advanced) Step(TState state, TInput input, int ticks)
        {
            int advanced = Math.Clamp(_window - _count, 0, ticks);
            if (advanced > uint.MaxValue - _issued) throw new InvalidOperationException("Input sequence exhausted.");
            TState previous = state;
            for (int i = 0; i < advanced; i++)
            {
                previous = state;
                state = _simulate(state, input);
                _pending[_count++] = new InputFrame<TInput>(++_issued, input);
                if (_unsent) CoalescedBatches++;
                _unsent = true;
            }

            if (advanced < ticks) previous = state;
            Idle(advanced == 0 ? ticks : 0);
            return (previous, state, advanced);
        }

        /// <summary>Retry pending input on fixed ticks that produce no new movement.</summary>
        public void Idle() => Idle(1);

        private void Idle(int ticks)
        {
            if (_count == 0) return;
            _quietTicks += Math.Min(4, ticks);
            if (_unsent || _quietTicks >= 4) Flush();
        }

        private void CollectUploads()
        {
            for (int i = 0; i < _uploads.Count;)
            {
                var task = _uploads[i].Send;
                if (!task.IsCompleted)
                {
                    i++;
                    continue;
                }
                if (task.IsFaulted) _lastSendError = task.Exception!.GetBaseException();
                _uploads.RemoveAt(i);
            }
        }

        private void Flush()
        {
            CollectUploads();
            // The next batch covers every skipped upload. Never build an unbounded
            // transport queue or retire inputs just because their send completed.
            if (_uploads.Count == MaxUploads || (_uploads.Count != 0 && _uploads[^1].Through == _issued)) return;
            _quietTicks = 0;
            _unsent = false;
            try
            {
                var task = _send(Pending);
                if (!task.IsCompletedSuccessfully) _uploads.Add((_issued, task));
            }
            catch (Exception error)
            {
                // A synchronous encoder or transport failure must not lose the
                // simulation result or reuse the sequence on the next attempt.
                _lastSendError = error;
            }
        }

        /// <summary>Keep the first pose for each advancing input sequence. Repeated and stale poses are ignored.</summary>
        public void QueueSnapshot(uint through, TState state)
        {
            if (through <= _queued) return;
            if (_snapshots.Count == MaxSnapshots)
            {
                _snapshots.Dequeue();
                DroppedSnapshots++;
            }
            _snapshots.Enqueue((through, state));
            _queued = through;
        }

        /// <summary>Drain corrections before generating any new steps for the render frame.</summary>
        public bool TryReconcile(out TState corrected)
        {
            if (!_snapshots.TryDequeue(out var snapshot))
            {
                // The last coalesced step may be a release. Rendering can continue
                // without another fixed step to unblock the sender.
                if (_unsent && _count != 0) Flush();
                corrected = default!;
                return false;
            }
            Confirmed = snapshot.Through;
            _issued = Math.Max(_issued, Confirmed);
            int retired = 0;
            while (retired < _count && _pending[retired].Sequence <= Confirmed) retired++;
            if (retired > 0)
            {
                _count -= retired;
                Array.Copy(_pending, retired, _pending, 0, _count);
                Array.Clear(_pending, _count, retired);
                if (_count == 0) _unsent = false;
            }
            corrected = snapshot.State;
            _restore?.Invoke(corrected);
            foreach (var frame in Pending) corrected = _simulate(corrected, frame.Input);
            return true;
        }

        /// <summary>Recompute derived input data, such as velocity after a speed correction.</summary>
        public void UpdatePending(Func<TInput, TInput> update)
        {
            for (int i = 0; i < _count; i++)
            {
                var frame = _pending[i];
                _pending[i] = new InputFrame<TInput>(frame.Sequence, update(frame.Input));
            }
        }

        /// <summary>Ignore queued poses during a transition that keeps the current inputs.</summary>
        public void ClearSnapshots()
        {
            _snapshots.Clear();
            _queued = Confirmed;
        }

        /// <summary>Drop all speculation. Keep numbering above both the old and recovered cursors.</summary>
        public void Resume(uint through)
        {
            Confirmed = through;
            _issued = Math.Max(_issued, through);
            ClearSnapshots();
            Array.Clear(_pending, 0, _count);
            _count = _quietTicks = 0;
            _unsent = false;
            foreach (var upload in _uploads) _ = ObserveDiscarded(upload.Send);
            _uploads.Clear();
            _lastSendError = null;
        }

        private static async Task ObserveDiscarded(Task upload)
        {
            // Observe a late fault without letting an old baseline change the new one's diagnostics.
            try { await upload.ConfigureAwait(false); }
            catch (Exception) { }
        }

        /// <summary>Discard inputs through the last locally issued step, for example on a teleport.</summary>
        public void Discard() => Resume(_issued);
    }
}
