using System;

namespace WorldEngine.World
{
    /// <summary>Converts render time to whole simulation steps. Keep one per simulation.</summary>
    public struct FixedStepClock
    {
        private double _remaining;

        /// <summary>Fraction of a step left for rendering between the last two simulated poses.</summary>
        public float Alpha { get; private set; }

        /// <summary>Consume all elapsed seconds. Only the prediction window limits speculative steps.</summary>
        public int Advance(double elapsedSeconds, double stepSeconds)
        {
            if (!double.IsFinite(elapsedSeconds) || elapsedSeconds < 0)
                throw new ArgumentOutOfRangeException(nameof(elapsedSeconds));
            if (!double.IsFinite(stepSeconds) || stepSeconds <= 0)
                throw new ArgumentOutOfRangeException(nameof(stepSeconds));
            double total = _remaining + elapsedSeconds;
            // Unity supplies single-precision deltas. Treat a rounding error at
            // the step boundary as zero rather than waiting another render.
            int steps = checked((int)Math.Floor(total / stepSeconds + 1e-7));
            _remaining = Math.Max(0, total - steps * stepSeconds);
            Alpha = (float)(_remaining / stepSeconds);
            return steps;
        }

        public void Reset() => this = default;
    }
}
