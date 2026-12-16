using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    /// <summary>Why a stream ended, as far as its transport can tell.</summary>
    public enum StreamEnd
    {
        /// <summary>The stream has not ended, or there is none.</summary>
        None,

        /// <summary>
        /// The stream ended and the transport cannot say why: the network, or the client closed it.
        /// A new stream may be opened.
        /// </summary>
        Closed,

        /// <summary>
        /// The shard ended the stream because a newer session of the same identity replaced it (the
        /// status "aborted"). The client must not open a new stream by itself for this reason: two
        /// instances that both did would replace each other for ever.
        /// </summary>
        Superseded,

        /// <summary>
        /// The shard ended the stream and a new one may be opened at once: the client fell behind,
        /// or the shard is stopping (the status "unavailable").
        /// </summary>
        Unavailable,

        /// <summary>
        /// The shard refused the stream, or ended it, for a reason a new stream will not cure by
        /// itself: it cannot name the caller, the request is not a valid one, or the client sent
        /// more than the shard takes. The table under "How a stream ends" in FRAME.md lists them.
        /// </summary>
        Failed,

        /// <summary>The initial baseline or a command reply missed the session's deadline.</summary>
        TimedOut,
    }

    /// <summary>
    /// Why the shard ended a session it had accepted: <c>Goodbye.reason</c> in frame.proto. A value
    /// this client does not know is kept as its number.
    /// </summary>
    public enum GoodbyeReason
    {
        /// <summary>The shard gave no reason this client has a name for.</summary>
        Unspecified = 0,

        /// <summary>A newer session of the same identity replaced this one.</summary>
        Replaced = 1,

        /// <summary>
        /// The client sent more than the shard takes: more of its commands waited for a tick than
        /// the shard holds for one session, or a message was larger than the shard reads.
        /// </summary>
        Flooded = 2,

        /// <summary>The client did not read the stream fast enough.</summary>
        Lagged = 3,

        /// <summary>
        /// An older server stalled. The session can reconnect.
        /// </summary>
        Stalled = 4,

        /// <summary>The shard is stopping.</summary>
        Stopping = 5,
    }

    /// <summary>
    /// What the shard said when it ended a session: the last message of its stream. It is why the
    /// stream ended, whatever the transport reports afterwards (the status, a reset, or nothing).
    /// </summary>
    public readonly struct Goodbye
    {
        // ServerMessage.goodbye, and the highest field number of a member of ServerMessage's oneof.
        private const uint ServerMessageGoodbye = 5;
        private const uint ServerMessageMembers = 5;

        public Goodbye(GoodbyeReason reason, string message)
        {
            Reason = reason;
            Message = message ?? "";
        }

        /// <summary>Why the shard ended the session, as it travelled.</summary>
        public GoodbyeReason Reason { get; }

        /// <summary>The shard's words for the reason, for a log. Not for parsing.</summary>
        public string Message { get; }

        /// <summary>What the goodbye means for a client that wants its session back: see <see cref="EndOf"/>.</summary>
        public StreamEnd End => EndOf(Reason);

        /// <summary>
        /// What a goodbye with the reason means for a client that wants its session back: the table
        /// under "How a stream ends" in FRAME.md. A reason this client does not know, and no reason,
        /// are <see cref="StreamEnd.Failed"/>: the client does not come back by itself.
        /// </summary>
        public static StreamEnd EndOf(GoodbyeReason reason)
        {
            switch (reason)
            {
                case GoodbyeReason.Replaced:
                    return StreamEnd.Superseded;
                case GoodbyeReason.Lagged:
                case GoodbyeReason.Stalled:
                case GoodbyeReason.Stopping:
                    return StreamEnd.Unavailable;
                default:
                    return StreamEnd.Failed;
            }
        }

        /// <summary>
        /// Reads the goodbye an encoded <c>ServerMessage</c> carries, if it carries one: for a
        /// transport, which must act on a goodbye the moment it arrives. As for any oneof, the last
        /// member on the wire is the one that is set. Bytes that are no message carry no goodbye:
        /// the session that applies them says what is wrong with them.
        /// </summary>
        public static bool TryRead(ReadOnlySpan<byte> serverMessage, out Goodbye goodbye)
        {
            goodbye = default;
            try
            {
                uint member = 0;
                ReadOnlySpan<byte> body = default;
                var reader = new WireReader(serverMessage);
                while (reader.Next())
                {
                    if (reader.Field >= 1 && reader.Field <= ServerMessageMembers && reader.Type == WireType.LengthDelimited)
                    {
                        member = reader.Field;
                        body = reader.ReadSpan();
                    }
                    else
                    {
                        reader.Skip();
                    }
                }

                if (member != ServerMessageGoodbye)
                {
                    return false;
                }

                goodbye = Read(body);
                return true;
            }
            catch (WireException)
            {
                return false;
            }
        }

        /// <summary>Reads a <c>Goodbye</c> message. It throws <see cref="WireException"/> for one that is malformed.</summary>
        internal static Goodbye Read(ReadOnlySpan<byte> body)
        {
            int reason = 0;
            string message = "";
            var reader = new WireReader(body);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        reason = unchecked((int)reader.ReadUInt64());
                        break;
                    case 2:
                        message = reader.ReadString();
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            return new Goodbye((GoodbyeReason)reason, message);
        }

        public override string ToString() => "goodbye " + Reason + " (" + End + "): " + Message;
    }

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

        /// <summary>
        /// Why the stream ended. It is <see cref="StreamEnd.None"/> until <see cref="IsClosed"/> is
        /// true, and does not change after.
        /// </summary>
        StreamEnd End { get; }

        /// <summary>Ends the stream. Closing twice is harmless.</summary>
        void Close();
    }

    /// <summary>
    /// A transport that can look for a replacement notice beyond a discarded backlog.
    /// The session stops accepting commands and polls for IsClosed while the transport drains.
    /// </summary>
    public interface IBacklogDrain
    {
        /// <summary>Stop sending and close after a bounded wait for the stream's end.</summary>
        void DrainAfterOverflow();
    }

    /// <summary>
    /// A transport that is two queues in memory: what tests, tools and offline replay put under a
    /// session. Whoever plays the shard calls <see cref="Deliver"/> and reads <see cref="Sent"/>.
    /// </summary>
    public sealed class InMemoryTransport : ITransport
    {
        private readonly List<byte[]> _sent = new List<byte[]>();
        private StreamEnd _end;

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

        public bool IsClosed => _end != StreamEnd.None && Inbound.IsEmpty;

        public StreamEnd End => IsClosed ? _end : StreamEnd.None;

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
            if (_end == StreamEnd.None)
            {
                _sent.Add(message.ToArray());
            }
        }

        /// <summary>Ends the stream. Messages already delivered can still be received.</summary>
        public void Close() => Close(StreamEnd.Closed);

        /// <summary>Ends the stream as the shard does, for a reason. The first reason given stands.</summary>
        public void Close(StreamEnd reason)
        {
            if (_end == StreamEnd.None)
            {
                _end = reason == StreamEnd.None ? StreamEnd.Closed : reason;
            }
        }
    }
}
