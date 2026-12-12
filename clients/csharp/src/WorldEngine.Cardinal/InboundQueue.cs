using System;
using System.Buffers;
using System.Collections.Generic;
using System.Diagnostics;
using System.Threading.Tasks;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// The limits on what a stream may leave waiting for <see cref="ShardSession.Poll"/>: how many
    /// bytes, for how long, and how much of it one Poll applies.
    /// </summary>
    /// <remarks>
    /// <para>
    /// The bytes are a memory guard. A transport whose queue is full stops reading the network
    /// until Poll makes room, so the shard's queue for the session fills and the shard sees a
    /// client that is behind instead of a healthy stream.
    /// </para>
    /// <para>
    /// The age is the sign of a session that has fallen behind. When the oldest message has waited
    /// longer than <see cref="MaxAge"/>, the transport stops reading and the session's next Poll
    /// ends the stream and drops whatever waited (<see cref="ShardSession.FellBehind"/>). The state
    /// stays as of the last frame applied, never with a delta skipped, until the baseline of the
    /// next stream replaces it.
    /// </para>
    /// </remarks>
    public sealed class InboundBudget
    {
        /// <summary>4 MiB, 5 seconds and 64 messages per Poll.</summary>
        public static readonly InboundBudget Default = new InboundBudget(4 << 20, TimeSpan.FromSeconds(5), 64);

        /// <summary>
        /// No bound at all: for a tool that delivers a recording to an
        /// <see cref="InMemoryTransport"/> and applies it at its own pace. A game must not use it.
        /// </summary>
        public static readonly InboundBudget Unbounded = new InboundBudget(long.MaxValue, TimeSpan.MaxValue, int.MaxValue);

        public InboundBudget(long maxBytes, TimeSpan maxAge, int maxMessagesPerPoll)
        {
            if (maxBytes <= 0)
            {
                throw new ArgumentOutOfRangeException(nameof(maxBytes), maxBytes, "the byte budget must be positive");
            }

            if (maxAge <= TimeSpan.Zero)
            {
                throw new ArgumentOutOfRangeException(nameof(maxAge), maxAge, "the age bound must be positive");
            }

            if (maxMessagesPerPoll <= 0)
            {
                throw new ArgumentOutOfRangeException(nameof(maxMessagesPerPoll), maxMessagesPerPoll, "a Poll must apply at least one message");
            }

            MaxBytes = maxBytes;
            MaxAge = maxAge;
            MaxMessagesPerPoll = maxMessagesPerPoll;
        }

        /// <summary>
        /// How many bytes the messages waiting for Poll may hold. An empty queue takes one message
        /// whatever its size, so a message larger than the budget still arrives.
        /// </summary>
        public long MaxBytes { get; }

        /// <summary>How long a message may wait for Poll before the session counts as fallen behind.</summary>
        public TimeSpan MaxAge { get; }

        /// <summary>How many messages one Poll applies at most. The rest wait for the next Poll.</summary>
        public int MaxMessagesPerPoll { get; }
    }

    /// <summary>
    /// What has arrived on a stream and waits for the session: the one queue through which every
    /// transport hands its <c>ServerMessage</c>s over, under the session's
    /// <see cref="InboundBudget"/>. The transport's reader adds, from any thread; the session takes,
    /// in <see cref="ShardSession.Poll"/>.
    /// </summary>
    public sealed class InboundQueue
    {
        private static readonly Stopwatch Uptime = Stopwatch.StartNew();
        private static readonly Task<bool> Taken = Task.FromResult(true);
        private static readonly Task<bool> Dropped = Task.FromResult(false);

        private readonly object _gate = new object();
        private readonly Func<TimeSpan> _clock;
        private readonly Queue<Entry> _entries = new Queue<Entry>();
        private readonly Queue<HeldBack> _held = new Queue<HeldBack>();
        private InboundBudget _budget = InboundBudget.Default;
        private long _bytes;
        private byte[]? _handedOver;

        // Set once the session has fallen behind.
        private bool _over;

        // Set once the session has given the stream up: nothing more is taken.
        private bool _released;

        /// <summary>Makes a queue that measures age by the machine's monotonic clock.</summary>
        public InboundQueue()
            : this(null)
        {
        }

        /// <summary>Makes a queue that measures age by the given clock: a test's.</summary>
        /// <param name="clock">The time since any fixed point, never going back.</param>
        public InboundQueue(Func<TimeSpan>? clock)
        {
            _clock = clock ?? (() => Uptime.Elapsed);
        }

        /// <summary>The session's budget: <see cref="ShardSession.Connect"/> sets it.</summary>
        public InboundBudget Budget
        {
            get
            {
                lock (_gate)
                {
                    return _budget;
                }
            }

            internal set
            {
                lock (_gate)
                {
                    _budget = value;
                }
            }
        }

        /// <summary>How many messages wait for Poll.</summary>
        public int Count
        {
            get
            {
                lock (_gate)
                {
                    return _entries.Count;
                }
            }
        }

        /// <summary>How many bytes the messages that wait for Poll hold.</summary>
        public long Bytes
        {
            get
            {
                lock (_gate)
                {
                    return _bytes;
                }
            }
        }

        /// <summary>
        /// How many messages were added while the queue was full and are held back until Poll makes
        /// room: at most one for a reader that waits, as it should.
        /// </summary>
        public int Held
        {
            get
            {
                lock (_gate)
                {
                    return _held.Count;
                }
            }
        }

        /// <summary>How long the oldest message that waits for Poll has waited: zero when none does.</summary>
        public TimeSpan OldestAge
        {
            get
            {
                lock (_gate)
                {
                    return _entries.Count == 0 ? TimeSpan.Zero : _clock() - _entries.Peek().Arrived;
                }
            }
        }

        /// <summary>
        /// Whether the session has fallen behind the stream: a message has waited longer than the
        /// budget allows. The stream is then of no more use, and nothing more is taken.
        /// </summary>
        public bool Overflowed
        {
            get
            {
                lock (_gate)
                {
                    return _over || Behind();
                }
            }
        }

        /// <summary>Whether nothing waits: no message for Poll and none held back.</summary>
        public bool IsEmpty
        {
            get
            {
                lock (_gate)
                {
                    return _entries.Count == 0 && _held.Count == 0;
                }
            }
        }

        /// <summary>
        /// Adds a <c>ServerMessage</c> that has arrived. The bytes are copied before it returns. The
        /// task says what became of the message:
        /// <list type="bullet">
        /// <item>true, at once: it waits for Poll.</item>
        /// <item>
        /// false: the session has fallen behind (<see cref="Overflowed"/>), or has given the stream
        /// up, and the message is dropped. The reader stops reading for good.
        /// </item>
        /// <item>
        /// not complete yet: the queue is full, and the message is held back. The task completes
        /// with true once Poll has made room for it, or with false when the session gives the
        /// stream up first: it falls behind, closes, faults, is refused or connects elsewhere. A
        /// reader awaits it before it reads the next message, and so stops reading while the queue
        /// is full. Its continuation never runs inside Poll.
        /// </item>
        /// </list>
        /// </summary>
        public Task<bool> Add(ReadOnlySpan<byte> message)
        {
            byte[] copy = Rent(message.Length);
            message.CopyTo(copy);

            lock (_gate)
            {
                TimeSpan now = _clock();
                if (_released)
                {
                    Return(copy);
                    return Dropped;
                }

                if (_over || Behind(now))
                {
                    _over = true;
                    Return(copy);
                    return Dropped;
                }

                if (_held.Count == 0 && Fits(message.Length))
                {
                    Enqueue(copy, message.Length, now);
                    return Taken;
                }

                var room = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
                _held.Enqueue(new HeldBack(copy, message.Length, room));
                return room.Task;
            }
        }

        /// <summary>
        /// Hands over the oldest message. Its memory stays valid until the next call or until the
        /// queue is cleared.
        /// </summary>
        internal bool TryTake(out ReadOnlyMemory<byte> message)
        {
            lock (_gate)
            {
                ReturnHandedOver();
                if (_entries.Count == 0)
                {
                    message = default;
                    return false;
                }

                Entry entry = _entries.Dequeue();
                _bytes -= entry.Length;
                _handedOver = entry.Array;
                message = new ReadOnlyMemory<byte>(entry.Array, 0, entry.Length);

                // Room for what the reader held back.
                TimeSpan now = _clock();
                while (!_released && _held.Count > 0 && Fits(_held.Peek().Length))
                {
                    HeldBack held = _held.Dequeue();
                    Enqueue(held.Array, held.Length, now);
                    held.Room.TrySetResult(true);
                }

                return true;
            }
        }

        /// <summary>
        /// Drops everything that waits, for a session that has fallen behind, between two messages.
        /// </summary>
        internal void Clear()
        {
            lock (_gate)
            {
                _over = true;
                ReturnHandedOver();
                Release();
            }
        }

        /// <summary>
        /// Drops everything that waits, for a session that gave the stream up, and takes nothing
        /// more: a reader held back is told no. The message handed over last is left alone, since a
        /// handler may give the stream up while it is being applied.
        /// </summary>
        internal void Release()
        {
            lock (_gate)
            {
                _released = true;
                while (_entries.Count > 0)
                {
                    Return(_entries.Dequeue().Array);
                }

                while (_held.Count > 0)
                {
                    HeldBack held = _held.Dequeue();
                    Return(held.Array);
                    held.Room.TrySetResult(false);
                }

                _bytes = 0;
            }
        }

        private bool Behind() => Behind(_clock());

        private bool Behind(TimeSpan now) => _entries.Count > 0 && now - _entries.Peek().Arrived > _budget.MaxAge;

        private bool Fits(int length) => _entries.Count == 0 || _bytes + length <= _budget.MaxBytes;

        private void Enqueue(byte[] array, int length, TimeSpan now)
        {
            _entries.Enqueue(new Entry(array, length, now));
            _bytes += length;
        }

        private void ReturnHandedOver()
        {
            if (_handedOver != null)
            {
                Return(_handedOver);
                _handedOver = null;
            }
        }

        private static byte[] Rent(int length) => length == 0 ? Array.Empty<byte>() : ArrayPool<byte>.Shared.Rent(length);

        private static void Return(byte[] array)
        {
            if (array.Length > 0)
            {
                ArrayPool<byte>.Shared.Return(array);
            }
        }

        private readonly struct Entry
        {
            public Entry(byte[] array, int length, TimeSpan arrived)
            {
                Array = array;
                Length = length;
                Arrived = arrived;
            }

            public byte[] Array { get; }

            public int Length { get; }

            public TimeSpan Arrived { get; }
        }

        private readonly struct HeldBack
        {
            public HeldBack(byte[] array, int length, TaskCompletionSource<bool> room)
            {
                Array = array;
                Length = length;
                Room = room;
            }

            public byte[] Array { get; }

            public int Length { get; }

            public TaskCompletionSource<bool> Room { get; }
        }
    }
}
