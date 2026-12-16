using System;
using System.Collections.Generic;
using System.Runtime.ExceptionServices;
using System.Threading.Tasks;

namespace WorldEngine.World
{
    /// <summary>Where a session is in the life of its stream.</summary>
    public enum SessionStatus
    {
        /// <summary>No stream yet.</summary>
        Idle,

        /// <summary>The client's hello is sent and the shard's has not arrived.</summary>
        Connecting,

        /// <summary>The shard accepted the session; the baseline has not fully arrived.</summary>
        Syncing,

        /// <summary>The state is complete and tick frames keep it up to date.</summary>
        Live,

        /// <summary>
        /// The stream ended. The state and the commands that wait for a reply are kept; connect
        /// again to resume. <see cref="ShardSession.LastStreamEnd"/> says what the transport knows
        /// of why.
        /// </summary>
        Disconnected,

        /// <summary>
        /// The shard ended the stream because a newer session of the same identity replaced this
        /// one: another device, or another instance of the application. The commands that waited
        /// have failed. Do not connect again without the user asking for it: two instances that
        /// both did would replace each other for ever.
        /// </summary>
        Superseded,

        /// <summary>The shard refused the session. See <see cref="ShardSession.HelloStatus"/>.</summary>
        Refused,

        /// <summary>
        /// The stream was closed because a message was malformed or broke the protocol, or because a
        /// handler threw while a message was being applied. See <see cref="ShardSession.FaultReason"/>.
        /// </summary>
        Faulted,

        /// <summary>The application closed the session.</summary>
        Closed,
    }

    /// <summary>What one applied tick frame was.</summary>
    public readonly struct FrameInfo
    {
        internal FrameInfo(ulong tick, ulong previousTick, bool reset)
        {
            Tick = tick;
            PreviousTick = previousTick;
            Reset = reset;
        }

        /// <summary>The tick the frame describes.</summary>
        public ulong Tick { get; }

        /// <summary>The tick the state was as of before the frame.</summary>
        public ulong PreviousTick { get; }

        /// <summary>Whether the tick committed a reset of the run.</summary>
        public bool Reset { get; }

        /// <summary>
        /// How many ticks passed without a frame for this session. A gap is normal: not every tick
        /// changes something a session may see.
        /// </summary>
        public ulong TicksSkipped => Tick - PreviousTick - 1;
    }

    /// <summary>Hears about a command that got its outcome.</summary>
    public delegate void CommandObserver(ulong seq, Result result);

    /// <summary>
    /// One client's session with a shard: the handshake, the state mirror the frames keep up to
    /// date, the events, and the commands waiting for a reply. It follows FRAME.md.
    /// </summary>
    /// <remarks>
    /// <para>
    /// A session is driven from one thread and starts none. <see cref="Poll"/> takes the messages
    /// the transport has and applies them, as many as its <see cref="InboundBudget"/> allows; every
    /// handler, and every continuation of an awaited command when there is no synchronization
    /// context, runs inside that call. A handler may send commands, watch and unwatch, and
    /// subscribe; it may not call <see cref="Poll"/> or <see cref="Receive"/>.
    /// </para>
    /// <para>
    /// A command waits for its reply across the end of its stream. When the next stream's hello
    /// shows the stream epoch and the reconnect token the session held, the shard still remembers
    /// the session's sequence numbers: the session sends every waiting command again, oldest
    /// first, under the number it had, and the shard runs the ones it never took and answers the
    /// others from memory. So a command runs at most once and gets exactly one outcome, however
    /// often the stream breaks. Another token in the same stream epoch fails the waiting commands
    /// (<see cref="ResultCode.SequenceLost"/>): the shard cannot say whether they ran.
    /// </para>
    /// <para>
    /// A new stream epoch is a shard that started again. The session drops its state, whatever the
    /// token, and the baseline that follows is the state the shard's journal kept. When the
    /// shard's hello shows the token the session held, the journal kept the session's numbers too:
    /// the waiting commands go again as above, and the numbers go on. With any other token, or
    /// none, the waiting commands fail (<see cref="ResultCode.StreamEpochChanged"/>) and the
    /// numbers start at 1 again.
    /// </para>
    /// <para>
    /// The shard sends frames before its journal syncs. After a crash the new baseline can
    /// have a lower tick than the last frame, even one that acknowledged a command. The session
    /// replaces its state and resends only commands that still await a reply.
    /// </para>
    /// <para>
    /// A handler that throws while a message is applied leaves the session
    /// <see cref="SessionStatus.Faulted"/>, and its exception comes out of the call that applied the
    /// message. Whatever a handler throws, every command still gets its outcome: the session
    /// completes a command's task even when its <see cref="CommandCompleted"/> observer throws, and
    /// when it fails the commands that wait (it closes, faults, is refused or superseded, or the
    /// shard forgot their numbers) it sets its status and fails every one of them before it throws
    /// what <see cref="StatusChanged"/> and <see cref="CommandCompleted"/> observers threw on the
    /// way. Those observers do not stop the message they are called for or end the stream: a
    /// frame's other replies are still applied, and what they threw comes out once the message is
    /// whole. One exception comes out as it was thrown, more than one in an
    /// <see cref="AggregateException"/>, a handler's first.
    /// </para>
    /// </remarks>
    public sealed class ShardSession : IDisposable
    {
        /// <summary>
        /// How far the session's sequence numbers may run ahead of its oldest command without a
        /// reply. A shard remembers that many numbers back, so a session that keeps inside the
        /// window can always send a waiting command again and be told its outcome. A command that
        /// would step outside is not sent: see <see cref="ResultCode.Backlog"/>.
        /// </summary>
        public const int Window = 128;

        private const uint HelloOk = 1;

        private static readonly Task<Result> NotConnected =
            Task.FromResult(new Result(ResultCode.NotConnected, "the session is not connected"));

        private static readonly Task<Result> Backlogged =
            Task.FromResult(new Result(ResultCode.Backlog, "too many commands wait for a reply"));

        private readonly Dictionary<uint, EventStream> _events = new Dictionary<uint, EventStream>();
        private readonly Dictionary<ulong, Pending> _pending = new Dictionary<ulong, Pending>();
        private readonly Stack<byte[]> _buffers = new Stack<byte[]>();
        private readonly WireWriter _writer = new WireWriter();

        private ITransport? _transport;
        private double _connectingSince;
        private TimeSpan _requestTimeout = TimeSpan.FromSeconds(15);
        private SimulatedLatency? _latency;
        private InboundBudget _budget = InboundBudget.Default;
        private bool _writerBusy;
        private bool _applying;

        // What observers threw while the message being applied went on: a CommandCompleted observer
        // of a reply, those of a refusal or of a new stream epoch. Thrown once the message is whole.
        private List<Exception>? _deferred;
        private bool _helloSeen;
        private bool _baselineOpen;

        // _stream counts the streams the session has started and ended, and _applied is its value
        // when the message being applied arrived. A handler may close the session or connect it
        // again; the rest of that message then belongs to a stream that is gone.
        private int _stream;
        private int _applied;
        private bool _haveStreamEpoch;
        private byte[] _token = Array.Empty<byte>();
        private ulong _reconnectAttempt;
        private ulong _nextSeq = 1;

        // No command with a number below _oldest waits for a reply. It only ever lags behind the
        // oldest one that does, and Backlog moves it up.
        private ulong _oldest = 1;
        private uint[] _indexes = new uint[64];
        private uint[] _generations = new uint[64];

        /// <summary>A command that waits for its reply: who awaits it, and the message that carried it.</summary>
        private struct Pending
        {
            public TaskCompletionSource<Result> Waiting;
            public byte[] Message;
            public int Length;
            public double Sent;
            public bool Retry;
        }

        public ShardSession(Schema schema) : this(schema, null) { }

        /// <summary>Supply a monotonic millisecond clock for reproducible playback.</summary>
        public ShardSession(Schema schema, Func<double>? milliseconds)
        {
            Clock = new NetworkClock(milliseconds);
            Schema = schema ?? throw new ArgumentNullException(nameof(schema));
            State = new StateMirror(schema);

            foreach (SchemaType type in schema.Types)
            {
                if (type.Kind == SchemaKind.Event)
                {
                    _events.Add(type.Id, type.CreateStream());
                }
            }
        }

        /// <summary>The schema the session's code was generated from.</summary>
        public Schema Schema { get; }

        /// <summary>The state this session may see.</summary>
        public StateMirror State { get; }

        public SessionStatus Status { get; private set; }

        public NetworkClock Clock { get; }

        /// <summary>Bytes of inbound protocol messages before decoding, excluding transport headers.</summary>
        public long ReceivedBytes { get; private set; }

        /// <summary>Encoded command bytes including retries, excluding transport headers.</summary>
        public long CommandBytes { get; private set; }

        /// <summary>Why the session is <see cref="SessionStatus.Faulted"/>.</summary>
        public string FaultReason { get; private set; } = "";

        /// <summary>
        /// The stream epoch of the last accepted handshake: one process of the shard, from its start
        /// to its stop. The state the session holds is of one stream epoch. Command sequence
        /// numbers go on into the next one only when the shard kept the session's sequence space
        /// across its restart: see <see cref="StreamEpochChanged"/>.
        /// </summary>
        public ulong StreamEpoch { get; private set; }

        /// <summary>The shard's tick rate, in ticks per second.</summary>
        public uint TickRate { get; private set; }

        /// <summary>The protocol epoch the shard reported.</summary>
        public uint ServerProtocolEpoch { get; private set; }

        /// <summary>
        /// Whether the shard's schema hash equals this client's. A shard serves a client whose
        /// hash is that of its own world.lock or of one its lock descends from at the same
        /// protocol epoch, so a different hash on an accepted session means the client was
        /// generated from an ancestor of the shard's lock: the shard has what the client knows,
        /// and may have more.
        /// </summary>
        public bool SchemaMatches { get; private set; }

        /// <summary>
        /// The status of the last ServerHello, as it travelled: 1 is OK, 2 is "update required".
        /// Anything but 1 is a refusal, known or not.
        /// </summary>
        public int HelloStatus { get; private set; }

        /// <summary>The shard's explanation of a refusal. Not for parsing.</summary>
        public string HelloMessage { get; private set; } = "";

        /// <summary>
        /// Whether the shard refused the session as one it cannot serve: the client's protocol
        /// epoch or schema hash is not one the shard accepts. The client must be updated, or the
        /// shard when the client is the newer of the two; <see cref="HelloMessage"/> says which.
        /// </summary>
        public bool UpdateRequired => Status == SessionStatus.Refused && HelloStatus == 2;

        /// <summary>
        /// The reconnect token of the last accepted handshake: the shard's name for the sequence
        /// space this session's commands are counted in. It means nothing to a client beyond
        /// being equal or not to the one before.
        /// </summary>
        public ReadOnlySpan<byte> ReconnectToken => _token;

        /// <summary>
        /// Why the last stream ended, as far as its transport could tell:
        /// <see cref="StreamEnd.None"/> while a stream is open or before the first.
        /// </summary>
        public StreamEnd LastStreamEnd { get; private set; }

        /// <summary>
        /// What the shard said when it ended the last stream, if it said goodbye: why it ended the
        /// session. Null while a stream is open, before the first, and after a stream the shard
        /// ended without one (it refused the session, or the client ended it) or that the network
        /// ended. Null too after a session that fell behind (<see cref="FellBehind"/>): it drops what
        /// waited, a goodbye among it, unread. When it is set, <see cref="LastStreamEnd"/> is what it
        /// means, whatever the transport reported.
        /// </summary>
        public Goodbye? LastGoodbye { get; private set; }

        /// <summary>
        /// Whether the stream ended in a way a new stream may cure, so that the application can open
        /// one without asking anybody: the network failed, the shard stopped or found the client too
        /// far behind. It is false for a session a newer one replaced, which must not come back by
        /// itself, and for one the shard turned away for who it is or what it sent.
        /// </summary>
        public bool MayReconnect =>
            Status == SessionStatus.Disconnected
            && LastStreamEnd is StreamEnd.Closed or StreamEnd.Unavailable or StreamEnd.TimedOut;

        /// <summary>
        /// Maximum wait for the complete baseline or a command reply on one stream.
        /// Poll checks after applying queued messages. Idle play has no deadline.
        /// Defaults to 15 seconds. Use TimeSpan.Zero to disable.
        /// </summary>
        public TimeSpan RequestTimeout
        {
            get => _requestTimeout;
            set => _requestTimeout = value >= TimeSpan.Zero ? value : throw new ArgumentOutOfRangeException(nameof(value));
        }

        /// <summary>How many commands are waiting for a reply.</summary>
        public int PendingCommands => _pending.Count;

        /// <summary>
        /// The limits on what a stream may leave waiting for <see cref="Poll"/>. Every transport the
        /// session connects takes it, the current one at once.
        /// </summary>
        public InboundBudget InboundBudget
        {
            get => _budget;
            set
            {
                _budget = value ?? throw new ArgumentNullException(nameof(value));
                if (_transport != null)
                {
                    _transport.Inbound.Budget = value;
                }
            }
        }

        /// <summary>
        /// Whether the session ended the last stream because it fell behind it: a message waited
        /// longer than <see cref="InboundBudget"/> allows. What waited was dropped, and the state is
        /// as of the last frame applied. Connect again for a new baseline, unless the session is
        /// <see cref="SessionStatus.Superseded"/>: the shard had ended the stream for a newer session
        /// as well. <see cref="Connect"/> sets it false.
        /// </summary>
        public bool FellBehind { get; private set; }

        /// <summary>How many messages have arrived on the stream and wait for <see cref="Poll"/>.</summary>
        public int InboundMessages => _transport?.Inbound.Count ?? 0;

        /// <summary>How many bytes the messages that wait for <see cref="Poll"/> hold.</summary>
        public long InboundBytes => _transport?.Inbound.Bytes ?? 0;

        /// <summary>How long the oldest message that waits for <see cref="Poll"/> has waited.</summary>
        public TimeSpan InboundAge => _transport?.Inbound.OldestAge ?? TimeSpan.Zero;

        /// <summary>Raised when <see cref="Status"/> changes.</summary>
        public event Action<SessionStatus>? StatusChanged;

        /// <summary>Raised when a baseline is complete: the state is whole again.</summary>
        public event Action? BaselineApplied;

        /// <summary>Raised when a tick frame has been applied in full.</summary>
        public event Action<FrameInfo>? FrameApplied;

        /// <summary>
        /// Raised when a tick frame carried a reset of the run, after its deletes and replies. Entity
        /// IDs start again: forget whatever is kept per entity.
        /// </summary>
        public event Action? RunReset;

        /// <summary>
        /// Raised when the shard says goodbye: it ends the session, and says why. The session takes
        /// the goodbye for how its stream ended (<see cref="LastGoodbye"/>,
        /// <see cref="LastStreamEnd"/>), and right after the handlers return its status changes and
        /// the commands that wait are dealt with as for any end of that kind. Nothing more is
        /// applied from the stream, and nothing more is sent on it. A handler that throws changes
        /// none of that: the goodbye carries no state to leave half applied, so the session ends
        /// the stream by the goodbye all the same, and the exception comes out of the call that
        /// applied the goodbye afterwards, with what the observers of that end threw.
        /// </summary>
        public event Action<Goodbye>? GoodbyeReceived;

        /// <summary>
        /// Raised when the shard came back with a new stream epoch: it started again. The state is
        /// dropped by then. The waiting commands have failed, unless the shard kept the session's
        /// sequence space: then they still wait, and go again right after the handlers return
        /// (<see cref="CommandResent"/>).
        /// </summary>
        public event Action? StreamEpochChanged;

        /// <summary>
        /// Raised when the shard started another sequence space for this session inside the same
        /// stream epoch, after the waiting commands have failed. The state is kept: only the
        /// sequence numbers start again.
        /// </summary>
        public event Action? SequenceSpaceChanged;

        internal int EventBytes { get; private set; } = -1;

        /// <summary>Merge typed events by game-defined order after each complete frame.
        /// The receiver gets the projected event and its encoded payload size in bytes.</summary>
        public OrderedEvents<T> Ordered<T>(Action<T, int> receive) => new(this, receive);

        /// <summary>Raised for every event of a known type, before its typed handlers.</summary>
        public event EventObserver? EventReceived;

        /// <summary>
        /// Raised when a command gets its outcome, before its task completes. The task completes even
        /// when an observer throws.
        /// </summary>
        public event CommandObserver? CommandCompleted;

        /// <summary>
        /// Raised when the session has sent a waiting command again on a new stream, with the
        /// command's sequence number.
        /// </summary>
        public event Action<ulong>? CommandResent;

        /// <summary>Returns the stream of the events of one type.</summary>
        public EventStream<T> Events<T>(EventType<T> type)
            where T : struct
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            if (_events.TryGetValue(type.Id, out EventStream? stream) && stream is EventStream<T> typed &&
                ReferenceEquals(stream.Type, type))
            {
                return typed;
            }

            throw new ArgumentException(type.Name + " is not an event of this session's schema");
        }

        /// <summary>
        /// Starts a stream on the transport: gives its <see cref="ITransport.Inbound"/> queue the
        /// session's <see cref="InboundBudget"/> and sends the client's hello, with the stream epoch
        /// and the reconnect token the session last saw. A session that has seen none sends the
        /// token field with no bytes in it, which asks the shard for a sequence space of its own.
        /// When the shard ends the session it says why in a last message, a goodbye, and the
        /// session answers it: it sends nothing more on the stream, whose transport closes its
        /// sending half (see <see cref="GoodbyeReceived"/>). Any earlier transport is closed.
        /// Commands still waiting stay waiting until the shard's hello says whether it still knows
        /// their numbers.
        /// </summary>
        public void Connect(ITransport transport)
        {
            if (transport == null)
            {
                throw new ArgumentNullException(nameof(transport));
            }

            if (Status == SessionStatus.Closed)
            {
                throw new ObjectDisposedException(nameof(ShardSession));
            }

            if (_transport != null && !ReferenceEquals(_transport, transport))
            {
                GiveUp(_transport);
            }

            _latency?.Clear();
            _transport = transport;
            _connectingSince = Clock.Now;
            _stream++;
            _helloSeen = false;
            _baselineOpen = false;
            FellBehind = false;
            LastStreamEnd = StreamEnd.None;
            LastGoodbye = null;
            transport.Inbound.Budget = _budget;

            WireWriter writer = RentWriter();
            try
            {
                int hello = writer.BeginMessage(1);
                writer.AppendUInt32(1, Schema.ProtocolEpoch);
                writer.AppendBytes(2, Schema.SchemaHash);
                writer.AppendUInt64(3, _haveStreamEpoch ? StreamEpoch : 0);

                // The token the session holds, or the field with no bytes in it.
                writer.PutBytes(4, _token);
                if (_token.Length != 0) writer.AppendUInt64(5, ++_reconnectAttempt);
                writer.EndMessage(hello);
                transport.Send(writer.Written);
            }
            finally
            {
                ReturnWriter(writer);
            }

            SetStatus(SessionStatus.Connecting);
        }

        /// <summary>
        /// Applies the messages that have arrived, in order, at most
        /// <see cref="InboundBudget.MaxMessagesPerPoll"/> of them, and notices the end of the stream
        /// once nothing is left. What it does not apply waits for the next call. Call it once per
        /// frame of the game. It returns how many messages it applied.
        /// </summary>
        /// <remarks>
        /// A session whose oldest waiting message has waited longer than
        /// <see cref="InboundBudget.MaxAge"/> has fallen behind (<see cref="FellBehind"/>): Poll
        /// applies none of what waits. It drops what waited. A transport implementing
        /// <see cref="IBacklogDrain"/> can take further polls to finish checking for replacement.
        /// Once the stream ends the session
        /// is <see cref="SessionStatus.Disconnected"/>, with <see cref="LastStreamEnd"/>
        /// <see cref="StreamEnd.Unavailable"/> and the state as of the last frame applied. The
        /// commands that wait keep waiting for the next stream, as for any stream that ended.
        /// Connect again for a new baseline. A stream the transport already knew the shard ended
        /// for a newer session of the same identity, by its status or by a goodbye the transport
        /// read and the session dropped, ends as <see cref="SessionStatus.Superseded"/> all the
        /// same, behind or not, and fails the commands that wait.
        /// </remarks>
        public int Poll()
        {
            ITransport? transport = _transport;
            if (transport == null)
            {
                return 0;
            }

            InboundQueue inbound = transport.Inbound;
            int applied = 0;
            if (Open && !FellBehind && inbound.Overflowed)
            {
                FellBehind = true;
                if (transport is IBacklogDrain drain)
                {
                    drain.DrainAfterOverflow();
                }
                else
                {
                    transport.Close();
                }

                inbound.Clear();
            }
            else if (!FellBehind)
            {
                if (_latency != null && Open) FlushCommands(transport, _latency, Clock.Now);
                int budget = _budget.MaxMessagesPerPoll;
                while (applied < budget && ReferenceEquals(transport, _transport) && Open
                    && (_latency == null || _latency.Ready(inbound)) && inbound.TryTake(out ReadOnlyMemory<byte> message))
                {
                    Receive(message.Span);
                    applied++;
                }
            }

            if (ReferenceEquals(transport, _transport) && Open)
            {
                if (transport.IsClosed) StreamEnded(transport.End);
                else if (!FellBehind && RequestExpired() && inbound.IsEmpty)
                {
                    // A frame already queued behind the poll budget may hold the answer.
                    // Also preserve a terminal status racing the deadline.
                    transport.Close();
                    if (inbound.IsEmpty)
                    {
                        var end = transport.End;
                        StreamEnded(end is StreamEnd.Superseded or StreamEnd.Failed ? end : StreamEnd.TimedOut);
                    }
                }
            }

            return applied;
        }

        private bool RequestExpired()
        {
            if (_requestTimeout == TimeSpan.Zero) return false;
            if (Status != SessionStatus.Live) return Clock.Now - _connectingSince >= _requestTimeout.TotalMilliseconds;
            if (_pending.Count == 0) return false;
            return Clock.Now - _pending[OldestPending()].Sent >= _requestTimeout.TotalMilliseconds;
        }

        /// <summary>
        /// Notices the end of the stream. The commands that wait go on waiting for the next stream,
        /// unless the shard ended this one for a newer session of the same identity: the session
        /// will not open another by itself then, so nothing would ever answer them. A session that
        /// fell behind ended the stream itself and dropped what came after, the shard's reason with
        /// it: the stream ended as <see cref="StreamEnd.Unavailable"/>, which a new stream cures.
        /// When the transport already knew that the shard had ended the stream for a newer session,
        /// that stands, behind or not: a replaced session must not come back by itself.
        /// </summary>
        private void StreamEnded(StreamEnd end)
        {
            List<Exception>? errors = null;
            StreamEnded(end, ref errors);
            Rethrow(errors);
        }

        /// <summary>
        /// <see cref="StreamEnded(StreamEnd)"/>, for a caller that throws what the observers threw
        /// itself, once it is done: it adds them to <paramref name="errors"/>.
        /// </summary>
        private void StreamEnded(StreamEnd end, ref List<Exception>? errors)
        {
            if (end == StreamEnd.None)
            {
                end = StreamEnd.Closed;
            }

            LastStreamEnd = FellBehind && end != StreamEnd.Superseded ? StreamEnd.Unavailable : end;

            if (LastStreamEnd != StreamEnd.Superseded)
            {
                try
                {
                    SetStatus(SessionStatus.Disconnected);
                }
                catch (Exception e)
                {
                    Note(ref errors, e);
                }

                if (Status == SessionStatus.Disconnected)
                    FailPending(ResultCode.Disconnected, "input expired on disconnect", ref errors, transientOnly: true);
                return;
            }

            EndStream(SessionStatus.Superseded, ResultCode.Superseded, "a newer session of the same identity replaced this one", ref errors);
        }

        private bool Open =>
            Status == SessionStatus.Connecting || Status == SessionStatus.Syncing || Status == SessionStatus.Live;

        /// <summary>
        /// Applies one <c>ServerMessage</c>. <see cref="Poll"/> calls it; a host that gets its
        /// messages some other way may call it directly, and then keeps its own budget:
        /// <see cref="InboundBudget"/> holds for the transport and Poll only. A malformed message,
        /// or one that breaks the protocol, closes the stream and leaves the session
        /// <see cref="SessionStatus.Faulted"/>.
        /// </summary>
        public void Receive(ReadOnlySpan<byte> message)
        {
            if (_applying)
            {
                throw new InvalidOperationException("a handler called back into the session while it applies a message");
            }

            if (!Open)
            {
                return;
            }

            ReceivedBytes += message.Length;
            _applying = true;
            _applied = _stream;
            _deferred = null;
            List<Exception>? errors = null;
            try
            {
                Apply(message);
            }
            catch (WireException e)
            {
                if (Open)
                {
                    errors = Fault(e.Message);
                }
            }
            catch (Exception e)
            {
                // The message is half applied, so the state can no longer be trusted. A stream that has
                // already ended (a handler closed the session, or the shard refused it) stays as it is.
                List<Exception>? drained = Open ? Fault("a handler threw while a message was being applied") : null;
                if (drained == null && _deferred == null)
                {
                    throw;
                }

                var all = new List<Exception> { e };
                List<Exception>? earlier = TakeDeferred();
                if (earlier != null)
                {
                    all.AddRange(earlier);
                }

                if (drained != null)
                {
                    all.AddRange(drained);
                }

                throw new AggregateException(all);
            }
            finally
            {
                _applying = false;
            }

            List<Exception>? deferred = TakeDeferred();
            Add(ref deferred, errors);
            Rethrow(deferred);
        }

        private List<Exception>? TakeDeferred()
        {
            List<Exception>? deferred = _deferred;
            _deferred = null;
            return deferred;
        }

        /// <summary>
        /// Sends a command. The task completes when the shard's reply arrives in a tick frame, after
        /// that frame's state changes are applied, or when the session learns no reply will come.
        /// It never faults: a failure is a <see cref="Result"/> that is not <see cref="Result.Ok"/>.
        /// </summary>
        /// <remarks>
        /// Two results mean the command was not sent and its sequence number not spent:
        /// <see cref="ResultCode.NotConnected"/> before the shard has accepted the session, and
        /// <see cref="ResultCode.Backlog"/> when <see cref="Window"/> numbers have gone out since
        /// the oldest command that still waits.
        /// </remarks>
        public Task<Result> Send<T>(CommandType<T> type, in T body)
            where T : struct => Send(type, in body, retryOnReconnect: true);

        /// <summary>
        /// Set retryOnReconnect to false for controls superseded by the next baseline.
        /// A disconnected command may already have run. Check the input cursor on resume.
        /// </summary>
        public Task<Result> Send<T>(CommandType<T> type, in T body, bool retryOnReconnect)
            where T : struct
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            if (!Schema.TryGet(type.Id, out SchemaType registered) || !ReferenceEquals(type, registered))
            {
                throw new ArgumentException(type.Name + " is not a command of this session's schema", nameof(type));
            }

            return SendCommand(type.Id, type, in body, default, retryOnReconnect);
        }

        /// <summary>Sends an encoded command payload unchanged, without decoding it.</summary>
        public Task<Result> SendEncoded(uint typeId, ReadOnlySpan<byte> payload)
        {
            RequireCommand(typeId);
            return SendCommand<byte>(typeId, null, 0, payload, true);
        }

        /// <summary>
        /// Decodes a recorded command and sends it through the generated encoder as a new command.
        /// Unlike a reconnect retry, this spends a new sequence number.
        /// </summary>
        public Task<Result> Resend(uint typeId, ReadOnlySpan<byte> payload)
            => RequireCommand(typeId).SendPayload(this, payload);

        private SchemaType RequireCommand(uint typeId)
        {
            if (!Schema.TryGet(typeId, out SchemaType type) || type.Kind != SchemaKind.Command)
            {
                throw new ArgumentException("the schema has no command with type ID " + typeId, nameof(typeId));
            }

            return type;
        }

        private Task<Result> SendCommand<T>(uint typeId, CommandType<T>? type, in T body, ReadOnlySpan<byte> encoded, bool retry)
            where T : struct
        {
            ITransport? transport = _transport;
            if (transport == null || FellBehind || (Status != SessionStatus.Syncing && Status != SessionStatus.Live))
            {
                return NotConnected;
            }

            if (Backlog())
            {
                return Backlogged;
            }

            WireWriter writer = RentWriter();
            try
            {
                ulong seq = _nextSeq;
                int command = writer.BeginMessage(2);
                writer.AppendUInt64(1, seq);
                writer.AppendUInt32(2, typeId);
                if (type == null)
                {
                    writer.AppendBytes(3, encoded);
                }
                else
                {
                    int payload = writer.BeginMessage(3);
                    type.Write(writer, in body);
                    writer.EndField(3, payload);
                }

                writer.EndMessage(command);
                return Dispatch(transport, writer, seq, retry);
            }
            finally
            {
                ReturnWriter(writer);
            }
        }

        private Task<Result> Dispatch(ITransport transport, WireWriter writer, ulong seq, bool retry)
        {
            // The command is whole: only now is its sequence number spent.
            _nextSeq = seq + 1;

            // The message is kept until the command has its outcome, to go again on the next stream.
            ReadOnlySpan<byte> message = writer.Written;
            byte[] kept = RentBuffer(message.Length);
            message.CopyTo(kept);

            var waiting = new TaskCompletionSource<Result>();
            _pending.Add(seq, new Pending { Waiting = waiting, Message = kept, Length = message.Length, Sent = Clock.Now, Retry = retry });
            if (_latency != null) _latency.Queue(seq, Clock.Now);
            else
            {
                CommandBytes += message.Length;
                transport.Send(message);
            }
            return waiting.Task;
        }

        /// <summary>
        /// Whether the next sequence number is <see cref="Window"/> or more above that of the oldest
        /// command without a reply.
        /// </summary>
        private bool Backlog() => _nextSeq - OldestPending() >= Window;

        private ulong OldestPending()
        {
            while (_oldest < _nextSeq && !_pending.ContainsKey(_oldest))
            {
                _oldest++;
            }

            return _oldest;
        }

        private byte[] RentBuffer(int length)
        {
            if (_buffers.Count > 0)
            {
                byte[] buffer = _buffers.Pop();
                if (buffer.Length >= length)
                {
                    return buffer;
                }
            }

            int size = 64;
            while (size < length)
            {
                size *= 2;
            }

            return new byte[size];
        }

        /// <summary>
        /// Sends every command that waits for a reply again, oldest first, under the number it had:
        /// the shard has just said it still knows this session's numbers.
        /// </summary>
        private void ResendPending()
        {
            ITransport? transport = _transport;
            if (transport == null || _pending.Count == 0)
            {
                return;
            }

            var seqs = new ulong[_pending.Count];
            _pending.Keys.CopyTo(seqs, 0);
            Array.Sort(seqs);

            foreach (ulong seq in seqs)
            {
                if (Interrupted)
                {
                    return;
                }

                if (_pending.TryGetValue(seq, out Pending pending))
                {
                    // Connect may directly replace a transport before Poll observes its end.
                    if (!pending.Retry)
                    {
                        _pending.Remove(seq);
                        try { Complete(seq, pending, new Result(ResultCode.Disconnected, "input expired on reconnect")); }
                        catch (Exception e) { Note(ref _deferred, e); }
                        continue;
                    }
                    pending.Sent = Clock.Now;
                    _pending[seq] = pending;
                    CommandBytes += pending.Length;
                    transport.Send(new ReadOnlySpan<byte>(pending.Message, 0, pending.Length));
                    CommandResent?.Invoke(seq);
                }
            }
        }

        /// <summary>
        /// Gives up every command that waits for a reply: each fails with
        /// <see cref="ResultCode.Disconnected"/>, and none is sent again. It is what an application
        /// does that will not wait for the next stream. A command given up may still have run.
        /// </summary>
        /// <remarks>
        /// Every command fails whatever a <see cref="CommandCompleted"/> observer throws; what they
        /// threw comes out afterwards.
        /// </remarks>
        public void AbandonPending()
        {
            _latency?.Clear();
            List<Exception>? errors = null;
            FailPending(ResultCode.Disconnected, "the application gave the command up", ref errors);
            Rethrow(errors);
        }

        /// <summary>
        /// For playtests, delay outgoing commands and inbound polling with seeded jitter.
        /// Keep polling normally. All-zero delays disable simulation. Changing the profile
        /// releases queued sends first. Handshake and reconnect resends remain immediate.
        /// </summary>
        public void SimulateLatency(int uploadMs, int downloadMs, int jitterMs = 0, uint seed = 1)
        {
            if (uploadMs < 0 || uploadMs > 60000) throw new ArgumentOutOfRangeException(nameof(uploadMs));
            if (downloadMs < 0 || downloadMs > 60000) throw new ArgumentOutOfRangeException(nameof(downloadMs));
            if (jitterMs < 0 || jitterMs > 60000) throw new ArgumentOutOfRangeException(nameof(jitterMs));
            if (_latency != null && _transport != null && Open) FlushCommands(_transport, _latency, double.PositiveInfinity);
            _latency = uploadMs == 0 && downloadMs == 0 && jitterMs == 0
                ? null : new SimulatedLatency(uploadMs, downloadMs, jitterMs, seed);
        }

        /// <summary>End only the current transport for a playtest. Normal reconnect rules apply.</summary>
        public void SimulateDisconnect() => _transport?.Close();

        private void FlushCommands(ITransport transport, SimulatedLatency latency, double now)
        {
            while (latency.Due(now, out ulong sequence))
            {
                if (!_pending.TryGetValue(sequence, out var pending)) continue;
                CommandBytes += pending.Length;
                transport.Send(pending.Message.AsSpan(0, pending.Length));
            }
        }

        /// <summary>Closes the stream and fails the commands still waiting. The state is kept.</summary>
        public void Close()
        {
            if (Status == SessionStatus.Closed)
            {
                return;
            }

            _stream++;
            GiveUp(_transport);
            EndStream(SessionStatus.Closed, ResultCode.Closed, "the session was closed");
        }

        /// <summary>
        /// Whether a handler closed the session or connected it again while the current message was
        /// being applied. What is left of the message is then dropped: it is of a stream that is
        /// gone, and the state it was changing is the application's to replace or to leave.
        /// </summary>
        private bool Interrupted => _stream != _applied;

        /// <summary>Ends a login and drops its state, watches and reconnect token.</summary>
        public void Forget()
        {
            try { Close(); }
            finally
            {
                _transport = null;
                _token = Array.Empty<byte>();
                _reconnectAttempt = 0;
                _buffers.Clear();
                State.Ready = false;
                State.Tick = 0;
                Clock.Reset(0, 0);
                ReceivedBytes = CommandBytes = 0;
                _latency = null;
                State.ForgetWatches();
                State.Clear(notify: false);
            }
        }

        public void Dispose() => Close();

        private WireWriter RentWriter()
        {
            // A handler that sends from inside a send finds the session's writer taken.
            if (_writerBusy)
            {
                return new WireWriter();
            }

            _writerBusy = true;
            _writer.Reset();
            return _writer;
        }

        private void ReturnWriter(WireWriter writer)
        {
            if (ReferenceEquals(writer, _writer))
            {
                _writerBusy = false;
            }
        }

        /// <summary>
        /// Closes a transport the session is done with and drops what waits in its queue, so that a
        /// reader held back by a full queue is let go.
        /// </summary>
        private static void GiveUp(ITransport? transport)
        {
            if (transport == null)
            {
                return;
            }

            transport.Close();
            transport.Inbound.Release();
        }

        private void SetStatus(SessionStatus status)
        {
            if (Status == status)
            {
                return;
            }

            Status = status;
            StatusChanged?.Invoke(status);
        }

        /// <summary>
        /// Closes the stream for a malformed message or a handler's exception, and returns what
        /// observers threw on the way, for the caller to throw.
        /// </summary>
        private List<Exception>? Fault(string reason)
        {
            FaultReason = reason;
            GiveUp(_transport);
            List<Exception>? errors = null;
            EndStream(SessionStatus.Faulted, ResultCode.Disconnected, "the stream was closed: " + reason, ref errors);
            return errors;
        }

        /// <summary>
        /// Sets the status a stream ended with and fails every command that waits, whatever the
        /// observers throw on the way, then throws what they threw.
        /// </summary>
        private void EndStream(SessionStatus status, ResultCode code, string message)
        {
            List<Exception>? errors = null;
            EndStream(status, code, message, ref errors);
            Rethrow(errors);
        }

        private void EndStream(SessionStatus status, ResultCode code, string message, ref List<Exception>? errors)
        {
            try
            {
                SetStatus(status);
            }
            catch (Exception e)
            {
                Note(ref errors, e);
            }

            FailPending(code, message, ref errors);
        }

        /// <summary>
        /// Fails every command that waits, oldest first. Each task completes, and each observer is
        /// called, whatever an observer before it threw: what they throw is added to
        /// <paramref name="errors"/>.
        /// </summary>
        private void FailPending(ResultCode code, string message, ref List<Exception>? errors, bool transientOnly = false)
        {
            if (_pending.Count == 0)
            {
                return;
            }

            var seqs = new ulong[_pending.Count];
            _pending.Keys.CopyTo(seqs, 0);
            Array.Sort(seqs);

            var result = new Result(code, message);
            foreach (ulong seq in seqs)
            {
                if (transientOnly && _pending.TryGetValue(seq, out var candidate) && candidate.Retry) continue;
                if (!_pending.Remove(seq, out Pending pending))
                {
                    continue;
                }

                try
                {
                    Complete(seq, pending, result);
                }
                catch (Exception e)
                {
                    Note(ref errors, e);
                }
            }
        }

        /// <summary>
        /// Tells the observers a command's outcome and completes its task. The task completes even
        /// when an observer throws; the exception then goes on to the caller.
        /// </summary>
        private void Complete(ulong seq, Pending pending, Result result)
        {
            _buffers.Push(pending.Message);
            try
            {
                CommandCompleted?.Invoke(seq, result);
            }
            finally
            {
                pending.Waiting.TrySetResult(result);
            }
        }

        private static void Note(ref List<Exception>? errors, Exception e)
        {
            errors ??= new List<Exception>();
            errors.Add(e);
        }

        private static void Add(ref List<Exception>? errors, List<Exception>? more)
        {
            if (more == null)
            {
                return;
            }

            errors ??= new List<Exception>();
            errors.AddRange(more);
        }

        /// <summary>Throws what observers threw: one exception as it was thrown, more in an AggregateException.</summary>
        private static void Rethrow(List<Exception>? errors)
        {
            if (errors == null)
            {
                return;
            }

            if (errors.Count == 1)
            {
                ExceptionDispatchInfo.Capture(errors[0]).Throw();
            }

            throw new AggregateException(errors);
        }

        private void Apply(ReadOnlySpan<byte> message)
        {
            // ServerMessage is a oneof: the last member on the wire is the one that is set.
            uint kind = 0;
            ReadOnlySpan<byte> body = default;

            var reader = new WireReader(message);
            while (reader.Next())
            {
                if ((reader.Field >= 1 && reader.Field <= 3) || reader.Field == 5)
                {
                    kind = reader.Field;
                    body = reader.ReadSpan();
                }
                else
                {
                    reader.Skip();
                }
            }

            switch (kind)
            {
                case 1:
                    ApplyHello(body);
                    break;
                case 2:
                    ApplyBaseline(body);
                    break;
                case 3:
                    ApplyTick(body);
                    break;
                case 5:
                    ApplyGoodbye(body);
                    break;
                default:
                    // A kind of message this client does not know: skipped.
                    break;
            }
        }

        /// <summary>
        /// The shard ends the session and says why. The goodbye is the verdict on the stream: the
        /// session ends it here, by the goodbye's reason, and whatever the transport reports
        /// afterwards changes nothing. The transport is left to finish the stream: one that holds a
        /// sending half has seen the goodbye go by and closes the half itself, which lets the shard
        /// end the stream with no reset.
        /// </summary>
        private void ApplyGoodbye(ReadOnlySpan<byte> body)
        {
            Goodbye goodbye = Goodbye.Read(body);
            LastGoodbye = goodbye;
            try
            {
                GoodbyeReceived?.Invoke(goodbye);
            }
            catch (Exception e)
            {
                // The stream ends by the goodbye whatever a handler does: Receive throws this once
                // the session is done with it.
                Note(ref _deferred, e);
            }

            if (Interrupted)
            {
                // A handler connected again, or closed the session: the end is the application's.
                return;
            }

            StreamEnded(goodbye.End, ref _deferred);
        }

        private void ApplyHello(ReadOnlySpan<byte> hello)
        {
            if (_helloSeen)
            {
                throw new WireException("the shard sent a second hello on one stream");
            }

            uint protocolEpoch = 0;
            ulong streamEpoch = 0;
            int status = 0;
            uint tickRate = 0;
            string text = "";
            ReadOnlySpan<byte> hash = default;
            ReadOnlySpan<byte> token = default;

            var reader = new WireReader(hello);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        protocolEpoch = reader.ReadUInt32();
                        break;
                    case 2:
                        hash = reader.ReadSpan();
                        break;
                    case 3:
                        streamEpoch = reader.ReadUInt64();
                        break;
                    case 4:
                        status = unchecked((int)reader.ReadUInt64());
                        break;
                    case 5:
                        text = reader.ReadString();
                        break;
                    case 6:
                        tickRate = reader.ReadUInt32();
                        break;
                    case 8:
                        token = reader.ReadSpan();
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            _helloSeen = true;
            ServerProtocolEpoch = protocolEpoch;
            SchemaMatches = hash.SequenceEqual(Schema.SchemaHash);
            HelloStatus = status;
            HelloMessage = text;

            if (status != HelloOk)
            {
                // Any status but OK is a refusal, whether this client knows it or not.
                GiveUp(_transport);
                EndStream(SessionStatus.Refused, ResultCode.Refused, text, ref _deferred);
                return;
            }

            if (protocolEpoch != Schema.ProtocolEpoch)
            {
                throw new WireException(
                    "the shard accepted the session at protocol epoch " + protocolEpoch + ", and this client is at " + Schema.ProtocolEpoch);
            }

            // The rows of the table under "Reconnecting" in FRAME.md. A session that held nothing
            // is in none of them: it has no state to drop and no command that waits.
            bool held = _haveStreamEpoch;
            bool sameEpoch = held && streamEpoch == StreamEpoch;
            bool sameToken = held && token.SequenceEqual(_token);

            // The shard goes on in the sequence space the session was in: under the stream epoch
            // the session held, or under another one when the token has bytes in it. A token with
            // no bytes names no space that outlives a process.
            bool spaceKept = sameToken && (sameEpoch || _token.Length != 0);
            StreamEpoch = streamEpoch;
            _haveStreamEpoch = true;
            TickRate = tickRate;

            if (!token.SequenceEqual(_token))
            {
                _reconnectAttempt = 0;
                _token = token.ToArray();
            }

            if (held && !sameEpoch)
            {
                // Another process of the shard: it stopped or was killed, and started from its
                // journal. The state goes whatever the token, and the baseline that follows is what
                // the journal kept. Without the session's sequence space the waiting commands go
                // too. All of it goes whatever a handler does on the way, so that nothing of the
                // old epoch is left.
                State.Ready = false;
                State.Tick = 0;
                if (!spaceKept)
                {
                    _nextSeq = 1;
                    _oldest = 1;
                }

                State.Clear();
                State.ForgetWatches();
                if (!spaceKept)
                {
                    FailPending(ResultCode.StreamEpochChanged, "the shard started again and no longer remembers the command's sequence number", ref _deferred);
                }

                if (Interrupted)
                {
                    return;
                }

                StreamEpochChanged?.Invoke();
                if (Interrupted)
                {
                    return;
                }
            }
            else if (held && !spaceKept)
            {
                // Another sequence space: the shard does not remember this session's numbers. The
                // state is still of this stream epoch, and the baseline that follows replaces it as
                // ever.
                _nextSeq = 1;
                _oldest = 1;
                FailPending(ResultCode.SequenceLost, "the shard no longer remembers the command's sequence number", ref _deferred);
                if (Interrupted)
                {
                    return;
                }

                SequenceSpaceChanged?.Invoke();
                if (Interrupted)
                {
                    return;
                }
            }

            // The shard remembers the numbers of the commands that still wait, or there are none.
            // They go again before the session reports that it can send, so that no new command of a
            // handler gets ahead of them.
            ResendPending();
            if (Interrupted)
            {
                return;
            }

            SetStatus(SessionStatus.Syncing);
        }

        private void ApplyBaseline(ReadOnlySpan<byte> baseline)
        {
            if (Status != SessionStatus.Syncing && Status != SessionStatus.Live)
            {
                throw new WireException("the shard sent a baseline before its hello");
            }

            ulong tick = 0;
            bool more = false;

            var reader = new WireReader(baseline);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        tick = reader.ReadUInt64();
                        break;
                    case 2:
                    case 3:
                        reader.ReadSpan();
                        break;
                    case 4:
                        more = reader.ReadBool();
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            bool first = !_baselineOpen;
            if (!first && tick != State.Tick)
            {
                throw new WireException(
                    "a baseline has a part of tick " + State.Tick + " and one of tick " + tick + ": its parts are of one tick");
            }

            _baselineOpen = true;
            State.Ready = false;
            State.Tick = tick;

            if (first)
            {
                State.Clear();
            }

            if (Interrupted)
            {
                return;
            }

            SetStatus(SessionStatus.Syncing);

            if (Interrupted || !ApplySection(baseline, 2) || !ApplySection(baseline, 3) || more)
            {
                return;
            }

            _baselineOpen = false;
            State.Ready = true;
            Clock.Reset(tick, TickRate);
            SetStatus(SessionStatus.Live);
            if (Interrupted)
            {
                return;
            }

            BaselineApplied?.Invoke();
        }

        private void ApplyTick(ReadOnlySpan<byte> frame)
        {
            if (Status != SessionStatus.Live)
            {
                throw new WireException("the shard sent a tick frame before a complete baseline");
            }

            ulong tick = 0;
            bool reset = false;

            var reader = new WireReader(frame);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        tick = reader.ReadUInt64();
                        break;
                    case 2:
                    case 3:
                    case 4:
                    case 5:
                    case 6:
                        reader.ReadSpan();
                        break;
                    case 7:
                        reset = reader.ReadBool();
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            ulong previous = State.Tick;
            if (tick <= previous)
            {
                throw new WireException("tick " + tick + " does not come after tick " + previous);
            }

            State.Tick = tick;
            if (reset) Clock.Reset(tick, TickRate);
            else Clock.Frame(tick);

            // Sections apply in field-number order, whatever order they arrived in.
            for (uint section = 2; section <= 6; section++)
            {
                if (!ApplySection(frame, section))
                {
                    return;
                }
            }

            if (reset)
            {
                State.ForgetWatches();
                RunReset?.Invoke();
                if (Interrupted)
                {
                    return;
                }
            }

            FrameApplied?.Invoke(new FrameInfo(tick, previous, reset));
        }

        /// <summary>
        /// Applies every entry of one repeated field of a baseline or tick frame, in wire order. The
        /// two messages number their upserts (2) and singletons (3) alike. It returns false when a
        /// handler ended the stream the message came on, and the rest of it is to be dropped.
        /// </summary>
        private bool ApplySection(ReadOnlySpan<byte> message, uint section)
        {
            var reader = new WireReader(message);
            while (reader.Next())
            {
                if (Interrupted)
                {
                    return false;
                }

                if (reader.Field != section)
                {
                    reader.Skip();
                    continue;
                }

                ReadOnlySpan<byte> entry = reader.ReadSpan();
                switch (section)
                {
                    case 2:
                        ApplyUpserts(entry);
                        break;
                    case 3:
                        ApplySingleton(entry);
                        break;
                    case 4:
                        ApplyEvents(entry);
                        break;
                    case 5:
                        ApplyDeletes(entry);
                        break;
                    default:
                        ApplyReply(entry);
                        break;
                }
            }

            return !Interrupted;
        }

        private void ApplyUpserts(ReadOnlySpan<byte> upserts)
        {
            uint typeId = 0;
            int indexes = 0;
            int generations = 0;
            int rows = 0;

            var reader = new WireReader(upserts);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        typeId = reader.ReadUInt32();
                        break;
                    case 2:
                        ReadColumn(ref reader, ref _indexes, ref indexes);
                        break;
                    case 3:
                        ReadColumn(ref reader, ref _generations, ref generations);
                        break;
                    case 4:
                        reader.ReadSpan();
                        rows++;
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            if (indexes != rows || generations != rows)
            {
                throw new WireException(
                    "upserts of type " + typeId + " hold " + indexes + " indexes, " + generations + " generations and " + rows + " rows");
            }

            if (!State.TryGetTable(typeId, out Table table))
            {
                // A type this client has no table for: skipped.
                return;
            }

            int row = 0;
            reader = new WireReader(upserts);
            while (reader.Next())
            {
                if (reader.Field != 4)
                {
                    reader.Skip();
                    continue;
                }

                if (_generations[row] == 0)
                {
                    // Generations start at 1: a key with generation 0 names no entity.
                    throw new WireException("a row of type " + typeId + " has a key with generation 0");
                }

                var payload = new WireReader(reader.ReadSpan());
                table.Upsert(new Entity(_indexes[row], _generations[row]), ref payload);
                row++;

                if (Interrupted)
                {
                    return;
                }
            }
        }

        private void ApplyDeletes(ReadOnlySpan<byte> deletes)
        {
            uint typeId = 0;
            int indexes = 0;
            int generations = 0;

            var reader = new WireReader(deletes);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        typeId = reader.ReadUInt32();
                        break;
                    case 2:
                        ReadColumn(ref reader, ref _indexes, ref indexes);
                        break;
                    case 3:
                        ReadColumn(ref reader, ref _generations, ref generations);
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            if (indexes != generations)
            {
                throw new WireException("deletes of type " + typeId + " hold " + indexes + " indexes and " + generations + " generations");
            }

            if (!State.TryGetTable(typeId, out Table table))
            {
                return;
            }

            for (int i = 0; i < indexes && !Interrupted; i++)
            {
                table.Remove(new Entity(_indexes[i], _generations[i]));
            }
        }

        /// <summary>Reads what the current field adds to a column of entity indexes or generations, packed or not.</summary>
        private static void ReadColumn(ref WireReader reader, ref uint[] column, ref int count)
        {
            WireReader probe = reader;
            int needed = count + probe.CountVarints();
            if (needed > column.Length)
            {
                Array.Resize(ref column, Math.Max(needed, column.Length * 2));
            }

            reader.ReadUInt32s(column, ref count);
        }

        private void ApplySingleton(ReadOnlySpan<byte> upsert)
        {
            uint typeId = 0;
            ReadOnlySpan<byte> value = default;

            var reader = new WireReader(upsert);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        typeId = reader.ReadUInt32();
                        break;
                    case 2:
                        value = reader.ReadSpan();
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            if (State.TryGetSingleton(typeId, out Singleton singleton))
            {
                var payload = new WireReader(value);
                singleton.Set(ref payload);
            }
        }

        private void ApplyEvents(ReadOnlySpan<byte> batch)
        {
            uint typeId = 0;

            var reader = new WireReader(batch);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        typeId = reader.ReadUInt32();
                        break;
                    case 2:
                        reader.ReadSpan();
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            if (!_events.TryGetValue(typeId, out EventStream? stream))
            {
                return;
            }

            reader = new WireReader(batch);
            while (reader.Next())
            {
                if (reader.Field != 2)
                {
                    reader.Skip();
                    continue;
                }

                ReadOnlySpan<byte> payload = reader.ReadSpan();
                EventReceived?.Invoke(stream.Type, payload);
                EventBytes = payload.Length;
                try { stream.Dispatch(payload); }
                finally { EventBytes = -1; }

                if (Interrupted)
                {
                    return;
                }
            }
        }

        private void ApplyReply(ReadOnlySpan<byte> reply)
        {
            ulong seq = 0;
            int code = 0;
            string text = "";

            var reader = new WireReader(reply);
            while (reader.Next())
            {
                switch (reader.Field)
                {
                    case 1:
                        seq = reader.ReadUInt64();
                        break;
                    case 2:
                        code = unchecked((int)reader.ReadUInt64());
                        break;
                    case 3:
                        text = reader.ReadString();
                        break;
                    default:
                        reader.Skip();
                        break;
                }
            }

            // The negative codes are the client's own and never travel.
            if (code < 0)
            {
                code = (int)ResultCode.Unspecified;
            }

            // Replies are told apart by their sequence number, whatever order they come in. One
            // nobody waits for is the second answer to a command that went out on two streams.
            if (!_pending.Remove(seq, out Pending pending))
            {
                return;
            }

            Clock.Reply(pending.Sent);

            // An observer's error does not stop the frame: the other replies are its commands' only
            // answer. Receive throws it once the frame is whole, and the stream goes on.
            try
            {
                Complete(seq, pending, new Result((ResultCode)code, text));
            }
            catch (Exception e)
            {
                Note(ref _deferred, e);
            }
        }
    }
}
