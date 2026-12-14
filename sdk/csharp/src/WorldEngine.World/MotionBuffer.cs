using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    /// <summary>A bounded source-tick timeline for one moving object. Push samples in tick order.</summary>
    public sealed class MotionBuffer<T> where T : struct
    {
        private readonly List<(ulong Tick, T Row)> _points = new();
        private readonly int _delay;
        private float _progress;

        public MotionBuffer(int delayTicks)
        {
            if (delayTicks < 1 || delayTicks > 30) throw new ArgumentOutOfRangeException(nameof(delayTicks));
            _delay = delayTicks;
        }

        public void Clear()
        {
            _points.Clear();
            _progress = 0;
        }

        public void Push(ulong tick, T row)
        {
            if (_points.Count != 0)
            {
                ulong last = _points[_points.Count - 1].Tick;
                if (tick < last) Clear();
                if (tick == last)
                {
                    _points[_points.Count - 1] = (tick, row);
                    return;
                }
            }
            if (_points.Count == 32) Advance();
            _points.Add((tick, row));
        }

        private void Advance()
        {
            _points.RemoveAt(0);
            _progress = 0;
        }

        /// <summary>Render relative to the newest received tick, including empty frames.</summary>
        public (T Previous, T Current, float Alpha) Sample(ulong tick, double elapsedTicks)
        {
            if (_points.Count == 0) throw new InvalidOperationException("Push a motion sample first.");
            while (_points.Count > 1)
            {
                var a = _points[0];
                var b = _points[1];
                double span = b.Tick - a.Tick;
                double offset = (tick >= a.Tick ? (double)(tick - a.Tick) : 0) + elapsedTicks - _delay;
                if (offset < span)
                {
                    // A late frame must never rewind the displayed position.
                    _progress = Math.Max(_progress, (float)(offset / span));
                    return (a.Row, b.Row, _progress);
                }
                Advance();
            }
            return (_points[0].Row, _points[0].Row, 1);
        }
    }
}
