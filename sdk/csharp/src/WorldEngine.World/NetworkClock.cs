using System;
using System.Diagnostics;

namespace WorldEngine.World
{
    /// <summary>Timing observed by this session. Estimates are for presentation, never authority.</summary>
    public sealed class NetworkClock
    {
        private readonly Func<double> _now;
        private double _arrival;
        private ulong _tick, _floor;
        private uint _rate;
        private bool _haveLatency;

        internal NetworkClock(Func<double>? milliseconds) =>
            _now = milliseconds ?? (() => Stopwatch.GetTimestamp() * (1000.0 / Stopwatch.Frequency));

        internal double Now => _now();

        /// <summary>Smoothed command-to-reply time, including server processing and local polling.</summary>
        public double CommandLatencyMs { get; private set; }

        /// <summary>Smoothed variation in frame arrival relative to their source ticks.</summary>
        public double JitterMs { get; private set; }

        /// <summary>Extra render ticks to cover variation in frame arrival.</summary>
        public int JitterTicks => (int)Math.Min(8, Math.Floor(JitterMs * _rate / 500));

        /// <summary>Estimated server tick. Extrapolation stops after 250 ms without a frame.</summary>
        public ulong EstimatedTick => Estimate(Now);

        private ulong Estimate(double now)
        {
            double aheadMs = Math.Clamp(now - _arrival + CommandLatencyMs * .5, 0, 250);
            ulong extra = (ulong)(aheadMs * _rate / 1000);
            return Math.Max(_floor, _tick + Math.Min(ulong.MaxValue - _tick, extra));
        }

        internal void Reset(ulong tick, uint rate)
        {
            _tick = _floor = tick;
            _rate = rate;
            _arrival = Now;
            _haveLatency = false;
            CommandLatencyMs = JitterMs = 0;
        }

        internal void Frame(ulong tick)
        {
            double now = Now;
            _floor = Estimate(now);
            if (_rate != 0)
            {
                // Empty source ticks are normally omitted. Compare elapsed time with the actual gap.
                double error = Math.Abs(now - _arrival - (tick - _tick) * (1000.0 / _rate));
                JitterMs += (Math.Min(error, 8000.0 / _rate) - JitterMs) / 8;
            }
            _arrival = now;
            _tick = tick;
        }

        internal void Reply(double sent)
        {
            double latency = Math.Max(0, Now - sent);
            CommandLatencyMs = _haveLatency ? CommandLatencyMs + (latency - CommandLatencyMs) / 8 : latency;
            _haveLatency = true;
        }
    }
}
