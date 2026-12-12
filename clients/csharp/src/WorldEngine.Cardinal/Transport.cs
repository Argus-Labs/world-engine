using System;
using System.Collections.Generic;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// The seam between a session and the network: one stream of whole messages each way. A
    /// <see cref="ShardSession"/> writes <c>ClientMessage</c> bytes to it and takes
    /// <c>ServerMessage</c> bytes from its <see cref="Inbound"/> queue, and knows nothing else about
    /// how they travel.
    /// </summary>
    /// <remarks>
    /// The session calls every member from the one thread that drives it, and never blocks: an
    /// implementation that does its I/O elsewhere queues in <see cref="Send"/> and hands over
    /// through <see cref="Inbound"/>, which its reader may add to from any thread. A reader awaits
    /// what <see cref="InboundQueue.Add"/> returns before it reads the next message, and stops for
    /// good when it says false. An implementation must not call back into the session.
    /// </remarks>
    public interface ITransport
    {
        /// <summary>
        /// Queues one <c>ClientMessage</c>. The span is the session's buffer and is valid only for
        /// the length of the call.
        /// </summary>
        void Send(ReadOnlySpan<byte> message);

        /// <summary>
        /// What has arrived on the stream and waits for the session, in arrival order: the
        /// transport adds every <c>ServerMessage</c> to it, and the session takes them in
        /// <see cref="ShardSession.Poll"/>, under its <see cref="ShardSession.InboundBudget"/>.
        /// </summary>
        InboundQueue Inbound { get; }

        /// <summary>
        /// Whether the stream has ended and every message that arrived has been handed over: the
        /// stream is over and <see cref="Inbound"/> is empty.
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
        private readonly List<byte[]> _sent = new List<byte[]>();
        private bool _ended;

        /// <summary>Makes a transport whose queue measures age by the machine's monotonic clock.</summary>
        public InMemoryTransport()
            : this(null)
        {
        }

        /// <summary>Makes a transport whose queue measures age by the given clock: a test's.</summary>
        public InMemoryTransport(Func<TimeSpan>? clock)
        {
            Inbound = new InboundQueue(clock);
        }

        /// <summary>The messages the session has sent, oldest first.</summary>
        public IReadOnlyList<byte[]> Sent => _sent;

        public InboundQueue Inbound { get; }

        public bool IsClosed => _ended && Inbound.IsEmpty;

        /// <summary>
        /// Delivers one <c>ServerMessage</c> to the session's queue. While the queue is full the
        /// message is held back (<see cref="InboundQueue.Held"/>), as unread bytes wait on a socket,
        /// until Poll makes room. Once the session has fallen behind, or given the stream up, it is
        /// dropped.
        /// </summary>
        /// <remarks>
        /// A message's age counts from when it enters the queue, by the clock the transport was
        /// made with. A session that polls within <see cref="InboundBudget.MaxAge"/> of that gets
        /// everything delivered, in order, over as many Polls as it takes; one that does not falls
        /// behind and loses the rest of the stream. A tool that delivers a recording whole and
        /// applies it at its own pace gives its session <see cref="InboundBudget.Unbounded"/>.
        /// </remarks>
        public void Deliver(ReadOnlySpan<byte> message) => _ = Inbound.Add(message);

        public void Send(ReadOnlySpan<byte> message)
        {
            if (!_ended)
            {
                _sent.Add(message.ToArray());
            }
        }

        /// <summary>Ends the stream. Messages already delivered can still be received.</summary>
        public void Close() => _ended = true;
    }
}
