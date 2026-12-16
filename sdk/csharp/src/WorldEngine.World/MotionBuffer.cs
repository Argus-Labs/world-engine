using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    /// <summary>A bounded source-tick timeline for one moving object. Times are monotonic seconds.</summary>
    public sealed class MotionBuffer<T> where T : struct
    {
        private readonly List<(ulong Tick, T Row, double Span)> _points = new();
        private readonly int _delay;
        private float _progress;
        private ulong _interval, _lastGap;
        private double _arrival, _renderedArrival, _advanced, _lag, _jitter;
        private double? _renderedAt;
        private bool _resumed;

        /// <summary>Follow the source cadence and the variation in arrival times.</summary>
        public MotionBuffer() { }

        /// <summary>Use a fixed playback delay instead of adapting to arrivals.</summary>
        public MotionBuffer(int delayTicks)
        {
            if (delayTicks < 1 || delayTicks > 30) throw new ArgumentOutOfRangeException(nameof(delayTicks));
            _delay = delayTicks;
        }

        public bool HasSamples => _points.Count != 0;

        public void Clear()
        {
            _points.Clear();
            _progress = 0;
            _interval = _lastGap = 0;
            _renderedAt = null;
            _resumed = false;
            _advanced = _lag = _jitter = 0;
        }

        /// <summary>Record a snapshot. Ignore late updates. Clear on an epoch change or teleport.</summary>
        public void Track(ulong tick, T row, double now)
        {
            if (!double.IsFinite(now)) throw new ArgumentOutOfRangeException(nameof(now));
            if (!HasSamples) _arrival = now;
            else if (tick < _points[^1].Tick) return;
            else if (tick > _points[^1].Tick) _arrival = Math.Max(_arrival, now);
            Push(tick, row);
        }

        /// <summary>For callers already driving a source clock. A lower tick starts a new timeline.</summary>
        public void Push(ulong tick, T row)
        {
            double span = 1;
            if (HasSamples)
            {
                var last = _points[^1];
                if (tick == last.Tick)
                {
                    _points[^1] = (tick, row, last.Span);
                    return;
                }
                if (tick < last.Tick) Clear();
                else
                {
                    // A stationary row can be omitted for many ticks. A slower
                    // cadence takes two matching intervals to establish.
                    ulong gap = tick - last.Tick;
                    if (gap <= 30 && (gap <= (_interval == 0 ? 4 : _interval) || gap == _lastGap)) _interval = gap;
                    _lastGap = gap;
                    span = _delay == 0 ? Math.Min(gap, Cadence) : gap;
                    _resumed |= gap != span;
                    _advanced = Math.Min(32, _advanced + span);
                }
            }
            if (_points.Count == 32) Advance();
            _points.Add((tick, row, span));
        }

        private ulong Cadence => _interval == 0 ? 1 : _interval;

        private void Advance()
        {
            _points.RemoveAt(0);
            _progress = 0;
        }

        /// <summary>
        /// Pair with Track. Sample at the current local time using the source tick duration.
        /// Caps adaptive delay and never extrapolates beyond the newest row.
        /// </summary>
        public (T Previous, T Current, float Alpha) SampleAt(double now, double stepSeconds, int maxDelayTicks = 30)
        {
            if (!double.IsFinite(now)) throw new ArgumentOutOfRangeException(nameof(now));
            if (!(stepSeconds > 0) || !double.IsFinite(stepSeconds)) throw new ArgumentOutOfRangeException(nameof(stepSeconds));
            if (maxDelayTicks < 1 || maxDelayTicks > 30) throw new ArgumentOutOfRangeException(nameof(maxDelayTicks));
            if (!HasSamples) throw new InvalidOperationException("Track a motion sample first.");
            ulong tick = _points[^1].Tick;
            double age = Math.Max(0, (now - _arrival) / stepSeconds);
            if (_delay != 0) return Sample(tick, age);

            double dt = Math.Max(0, (now - (_renderedAt ?? now)) / stepSeconds);
            double cadence = Cadence;
            if (!_renderedAt.HasValue)
                _jitter = Math.Clamp(_advanced - cadence, 0, 3) / 1.5;
            else if (_advanced > 0 && !_resumed && _arrival > _renderedArrival)
            {
                double error = Math.Abs((_arrival - _renderedArrival) / stepSeconds - _advanced);
                _jitter += (Math.Min(8, error) - _jitter) / 8;
            }

            // Follow the source rate, varying playback speed by at most 25%.
            // Rebase after a long frame instead of carrying its debt forward.
            double limit = Math.Min(maxDelayTicks, cadence + 3);
            bool rebase = dt > 2;
            double extra = rebase ? Math.Floor(2 * _jitter) : 1.5 * _jitter;
            double target = Math.Min(limit, cadence + extra) - age;
            double predicted = _lag + _advanced - dt;
            double adjustment = Math.Clamp((target - predicted) * .25, -dt * .25, dt * .25);
            double lag = !_renderedAt.HasValue || rebase ? target : predicted + adjustment;
            _lag = _points.Count == 1 ? 0 : Math.Clamp(lag, 0, limit);
            _resumed = false;
            _advanced = 0;
            _renderedAt = now;
            _renderedArrival = _arrival;
            return Read(tick, -_lag);
        }

        /// <summary>Render relative to the newest received tick, including empty frames.</summary>
        public (T Previous, T Current, float Alpha) Sample(ulong tick, double elapsedTicks)
            => Sample(tick, elapsedTicks, 0);

        public (T Previous, T Current, float Alpha) Sample(ulong tick, double elapsedTicks, int jitterTicks)
        {
            int delay = _delay == 0 ? Math.Min(30, (int)Cadence + Math.Clamp(jitterTicks, 0, 8)) : _delay;
            if (!HasSamples) throw new InvalidOperationException("Push a motion sample first.");
            return Read(tick, elapsedTicks - delay);
        }

        private (T Previous, T Current, float Alpha) Read(ulong tick, double offset)
        {
            while (_points.Count > 1)
            {
                var a = _points[0];
                var b = _points[1];
                // Subtract first to keep adjacent ticks distinct even beyond 2^53.
                double remaining = (tick >= b.Tick ? -(double)(tick - b.Tick) : b.Tick - tick) - offset;
                if (remaining > 0)
                {
                    _progress = Math.Max(_progress, (float)(1 - remaining / b.Span));
                    return (a.Row, b.Row, _progress);
                }
                Advance();
            }
            return (_points[0].Row, _points[0].Row, 1);
        }
    }
}
