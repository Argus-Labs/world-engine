using System;
using System.Collections.Generic;
using System.Threading.Tasks;

namespace WorldEngine.World
{
    /// <summary>
    /// Predict pure movement on the session thread. Each generated command's task
    /// acknowledges one input, on success or failure. Sample after Poll.
    /// </summary>
    public sealed class Prediction<TState, TInput>
    {
        private readonly Func<TInput, Task<Result>> _send;
        private readonly Func<TState, TInput, ulong, TState> _step;
        private readonly List<(ulong Tick, TInput Input, Task<Result> Reply)> _pending = new();

        public Prediction(Func<TInput, Task<Result>> send, Func<TState, TInput, ulong, TState> step)
        {
            _send = send ?? throw new ArgumentNullException(nameof(send));
            _step = step ?? throw new ArgumentNullException(nameof(step));
        }

        public Task<Result> Submit(ulong tick, TInput input)
        {
            Prune();
            if (_pending.Count >= ShardSession.Window) throw new InvalidOperationException("Prediction window full.");
            Task<Result> reply = _send(input);
            _pending.Add((tick, input, reply));
            return reply;
        }

        public TState Sample(TState confirmed)
        {
            Prune();
            foreach (var item in _pending) confirmed = _step(confirmed, item.Input, item.Tick);
            return confirmed;
        }

        /// <summary>Drop speculation on actor or baseline replacement. Does not cancel commands.</summary>
        public void Reset() => _pending.Clear();

        private void Prune() => _pending.RemoveAll(static item => item.Reply.IsCompleted);
    }
}
