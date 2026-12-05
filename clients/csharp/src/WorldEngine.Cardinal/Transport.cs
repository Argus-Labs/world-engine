using System;
using System.Collections.Generic;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// The seam between a session and the network: one stream of whole messages each way. A
    /// <see cref="ShardSession"/> writes <c>ClientMessage</c> bytes to it and takes
    /// <c>ServerMessage</c> bytes from it, and knows nothing else about how they travel.
    /// </summary>
    /// <remarks>
    /// The session calls every member from the one thread that drives it, and never blocks: an
    /// implementation that does its I/O elsewhere queues in <see cref="Send"/> and hands over in
    /// <see cref="TryReceive"/>. An implementation must not call back into the session.
    /// </remarks>
    public interface ITransport
    {
        /// <summary>
        /// Queues one <c>ClientMessage</c>. The span is the session's buffer and is valid only for
        /// the length of the call.
        /// </summary>
        void Send(ReadOnlySpan<byte> message);

        /// <summary>
        /// Hands over the next <c>ServerMessage</c> that has arrived, if any, in arrival order. The
        /// memory must stay valid until the next call.
        /// </summary>
        bool TryReceive(out ReadOnlyMemory<byte> message);

        /// <summary>
        /// Whether the stream has ended and every message that arrived has been handed over.
        /// </summary>
        bool IsClosed { get; }

        /// <summary>Ends the stream. Closing twice is harmless.</summary>
        void Close();
    }

    /// <summary>
    /// A transport that is two queues in memory: what tests, tools and offline replay put under a
    /// session. Whoever plays the shard calls <see cref="Deliver"/> and reads <see cref="Sent"/>.
    /// </summary>
    public sealed class InMemoryTransport : ITransport
    {
        private readonly Queue<byte[]> _incoming = new Queue<byte[]>();
        private readonly List<byte[]> _sent = new List<byte[]>();
        private bool _ended;

        /// <summary>The messages the session has sent, oldest first.</summary>
        public IReadOnlyList<byte[]> Sent => _sent;

        public bool IsClosed => _ended && _incoming.Count == 0;

        /// <summary>Queues one <c>ServerMessage</c> for the session.</summary>
        public void Deliver(ReadOnlySpan<byte> message) => _incoming.Enqueue(message.ToArray());

        public void Send(ReadOnlySpan<byte> message)
        {
            if (!_ended)
            {
                _sent.Add(message.ToArray());
            }
        }

        public bool TryReceive(out ReadOnlyMemory<byte> message)
        {
            if (_incoming.Count == 0)
            {
                message = default;
                return false;
            }

            message = _incoming.Dequeue();
            return true;
        }

        /// <summary>Ends the stream. Messages already delivered can still be received.</summary>
        public void Close() => _ended = true;
    }
}
