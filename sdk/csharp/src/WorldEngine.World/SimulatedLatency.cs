using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    // Commands stay in the existing, bounded resend window. Only their sequence and
    // due time live here. Inbound messages wait in the real queue, under its normal limits.
    internal sealed class SimulatedLatency
    {
        private readonly int _upload, _download, _jitter;
        private uint _seed;
        private int? _wait;
        private readonly Queue<(ulong Sequence, double Due)> _outbound = new();

        internal SimulatedLatency(int upload, int download, int jitter, uint seed)
        {
            _upload = upload;
            _download = download;
            _jitter = jitter;
            _seed = seed;
        }

        internal void Clear()
        {
            _outbound.Clear();
            _wait = null;
        }

        private int Delay(int ms)
        {
            _seed = unchecked(_seed * 1664525 + 1013904223);
            return Math.Max(0, ms + (int)(_jitter * (_seed / 2147483648.0 - 1)));
        }

        internal void Queue(ulong sequence, double now) =>
            _outbound.Enqueue((sequence, now + Delay(_upload)));

        internal bool Due(double now, out ulong sequence)
        {
            if (_outbound.TryPeek(out var item) && item.Due <= now)
            {
                sequence = _outbound.Dequeue().Sequence;
                return true;
            }
            sequence = 0;
            return false;
        }

        internal bool Ready(InboundQueue queue)
        {
            if (queue.IsEmpty) return false;
            _wait ??= Delay(_download);
            if (queue.OldestAge.TotalMilliseconds < _wait.Value) return false;
            _wait = null;
            return true;
        }
    }
}
