using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    /// <summary>One ordered feed across any number of generated event types.</summary>
    public sealed class OrderedEvents<T> : IDisposable
    {
        private readonly ShardSession _session;
        private readonly List<(uint Order, int Index, T Value, int Bytes)> _events = new();
        private Action<T, int>? _receive;
        private bool _sort;

        internal OrderedEvents(ShardSession session, Action<T, int> receive)
        {
            _session = session;
            _receive = receive ?? throw new ArgumentNullException(nameof(receive));
            _session.FrameApplied += Flush;
            _session.StatusChanged += OnStatus;
        }

        /// <summary>Call inside a typed event handler. Ordinals may have gaps. Ties keep arrival order.</summary>
        public void Enqueue(uint order, T value)
        {
            if (_receive == null) return;
            int bytes = _session.EventBytes;
            if (bytes < 0) throw new InvalidOperationException("Enqueue during event delivery.");
            if (_events.Count != 0 && order < _events[^1].Order) _sort = true;
            _events.Add((order, _events.Count, value, bytes));
        }

        private void Flush(FrameInfo frame)
        {
            if (frame.Reset)
            {
                Clear();
                return;
            }
            try
            {
                if (_sort) _events.Sort(static (a, b) => a.Order != b.Order
                    ? a.Order.CompareTo(b.Order) : a.Index.CompareTo(b.Index));
                // Receiving a message may end the session or dispose this feed.
                for (int i = 0; i < _events.Count; i++)
                {
                    var item = _events[i];
                    _receive?.Invoke(item.Value, item.Bytes);
                }
            }
            finally { Clear(); }
        }

        private void OnStatus(SessionStatus _) => Clear();

        private void Clear()
        {
            _events.Clear();
            _sort = false;
        }

        public void Dispose()
        {
            _receive = null;
            _session.FrameApplied -= Flush;
            _session.StatusChanged -= OnStatus;
            Clear();
        }
    }
}
