using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    // Commands stay in the session's pending table. Only their encoded batch item and due time live here.
    internal sealed class SimulatedLatency
    {
        private readonly int _upload;
        private readonly int _download;
        private readonly int _jitter;
        private uint _seed;
        private int? _wait;
        private readonly Queue<(ulong Sequence, uint TypeId, byte[] Payload, double Due)> _outbound = new Queue<(ulong, uint, byte[], double)>();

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

        internal void Queue(ulong sequence, uint typeId, byte[] payload, double now) =>
            _outbound.Enqueue((sequence, typeId, payload, now + Delay(_upload)));

        internal bool TryDequeueDue(double now, out ulong sequence, out uint typeId, out byte[] payload)
        {
            if (_outbound.TryPeek(out var item) && item.Due <= now)
            {
                _outbound.Dequeue();
                sequence = item.Sequence;
                typeId = item.TypeId;
                payload = item.Payload;
                return true;
            }

            sequence = 0;
            typeId = 0;
            payload = Array.Empty<byte>();
            return false;
        }

        internal bool TryDequeueAny(out ulong sequence, out uint typeId, out byte[] payload)
        {
            if (_outbound.TryDequeue(out var item))
            {
                sequence = item.Sequence;
                typeId = item.TypeId;
                payload = item.Payload;
                return true;
            }

            sequence = 0;
            typeId = 0;
            payload = Array.Empty<byte>();
            return false;
        }

        internal bool Ready(bool hasInbound, double oldestAgeMs)
        {
            if (!hasInbound)
            {
                return false;
            }

            _wait ??= Delay(_download);
            if (oldestAgeMs < _wait.Value)
            {
                return false;
            }

            _wait = null;
            return true;
        }
    }
}
