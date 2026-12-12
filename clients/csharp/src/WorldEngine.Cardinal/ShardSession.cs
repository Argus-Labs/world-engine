using System;
using System.Collections.Generic;
using System.Runtime.ExceptionServices;
using System.Threading.Tasks;

namespace WorldEngine.Cardinal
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

        /// <summary>The stream ended. The state is kept; connect again to resume.</summary>
        Disconnected,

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
    /// A session is driven from one thread and starts none. <see cref="Poll"/> takes the messages
    /// the transport has and applies them, as many as its <see cref="InboundBudget"/> allows; every
    /// handler, and every continuation of an awaited command when there is no synchronization
    /// context, runs inside that call. A handler may send commands, watch and unwatch, and
    /// subscribe; it may not call <see cref="Poll"/> or <see cref="Receive"/>.
    /// <para>
    /// A handler that throws while a message is applied leaves the session
    /// <see cref="SessionStatus.Faulted"/>, and its exception comes out of the call that applied the
    /// message. Whatever a handler throws, every command that waits still gets its outcome: the
    /// session completes a command's task even when its <see cref="CommandCompleted"/> observer
    /// throws, and when it ends a stream it sets its status and fails every command that waits
    /// before it throws what <see cref="StatusChanged"/> and <see cref="CommandCompleted"/> observers
    /// threw on the way. Those observers do not stop the message they are called for or end the
    /// stream: a frame's other replies are still applied, and what they threw comes out once the
    /// message is whole. One exception comes out as it was thrown, more than one in an
    /// <see cref="AggregateException"/>, a handler's first.
    /// </para>
    /// </remarks>
    public sealed class ShardSession : IDisposable
    {
        private const uint HelloOk = 1;

        private static readonly Task<Result> NotConnected =
            Task.FromResult(new Result(ResultCode.NotConnected, "the session is not connected"));

        private readonly Dictionary<uint, EventStream> _events = new Dictionary<uint, EventStream>();
        private readonly Dictionary<ulong, TaskCompletionSource<Result>> _pending = new Dictionary<ulong, TaskCompletionSource<Result>>();
        private readonly WireWriter _writer = new WireWriter();

        private ITransport? _transport;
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
        private ulong _nextSeq = 1;
        private uint[] _indexes = new uint[64];
        private uint[] _generations = new uint[64];

        public ShardSession(Schema schema)
        {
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

        /// <summary>Why the session is <see cref="SessionStatus.Faulted"/>.</summary>
        public string FaultReason { get; private set; } = "";

        /// <summary>
        /// The stream epoch of the last accepted handshake: one unbroken history of the shard. Ticks,
        /// entity IDs and command sequence numbers mean something only inside it.
        /// </summary>
        public ulong StreamEpoch { get; private set; }

        /// <summary>The shard's tick rate, in ticks per second.</summary>
        public uint TickRate { get; private set; }

        /// <summary>The protocol epoch the shard reported.</summary>
        public uint ServerProtocolEpoch { get; private set; }

        /// <summary>
        /// Whether the shard's schema hash equals this client's. A shard serves a client whose
        /// hash is that of its own cardinal.lock or of one its lock descends from at the same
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
        /// as of the last frame applied. Connect again for a new baseline. <see cref="Connect"/>
        /// sets it false.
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
        /// Raised when the shard came back with a new stream epoch, after the state is dropped and the
        /// waiting commands have failed.
        /// </summary>
        public event Action? StreamEpochChanged;

        /// <summary>Raised for every event of a known type, before its typed handlers.</summary>
        public event EventObserver? EventReceived;

        /// <summary>
        /// Raised when a command gets its outcome, before its task completes. The task completes even
        /// when an observer throws.
        /// </summary>
        public event CommandObserver? CommandCompleted;

        /// <summary>Returns the stream of the events of one type.</summary>
        public EventStream<T> Events<T>(EventType<T> type)
            where T : struct
        {
            if (_events.TryGetValue(type.Id, out EventStream? stream) && stream is EventStream<T> typed)
            {
                return typed;
            }

            throw new ArgumentException(type.Name + " is not an event of this session's schema");
        }

        /// <summary>
        /// Starts a stream on the transport: gives its <see cref="ITransport.Inbound"/> queue the
        /// session's <see cref="InboundBudget"/> and sends the client's hello, with the stream epoch
        /// the session last saw. Any earlier transport is closed. Commands still waiting stay waiting
        /// until the shard's hello says whether their stream epoch survived.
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

            _transport = transport;
            _stream++;
            _helloSeen = false;
            _baselineOpen = false;
            FellBehind = false;
            transport.Inbound.Budget = _budget;

            WireWriter writer = RentWriter();
            try
            {
                int hello = writer.BeginMessage(1);
                writer.AppendUInt32(1, Schema.ProtocolEpoch);
                writer.AppendBytes(2, Schema.SchemaHash);
                writer.AppendUInt64(3, _haveStreamEpoch ? StreamEpoch : 0);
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
        /// applies none of what waits. It ends the stream and drops what waited, and the session
        /// is <see cref="SessionStatus.Disconnected"/>, with the state as of the last frame
        /// applied. The commands that wait fail with <see cref="ResultCode.Disconnected"/>, as for
        /// any stream that ended. Connect again for a new baseline.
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
            if (Open && inbound.Overflowed)
            {
                // Behind: the stream ends here, and is noticed below like any other that ended.
                FellBehind = true;
                transport.Close();
                inbound.Clear();
            }
            else
            {
                int budget = _budget.MaxMessagesPerPoll;
                while (applied < budget && ReferenceEquals(transport, _transport) && Open && inbound.TryTake(out ReadOnlyMemory<byte> message))
                {
                    Receive(message.Span);
                    applied++;
                }
            }

            if (ReferenceEquals(transport, _transport) && Open && transport.IsClosed)
            {
                EndStream(SessionStatus.Disconnected, ResultCode.Disconnected, "the stream ended before a reply arrived");
            }

            return applied;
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
        public Task<Result> Send<T>(CommandType<T> type, in T body)
            where T : struct
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            ITransport? transport = _transport;
            if (transport == null || (Status != SessionStatus.Syncing && Status != SessionStatus.Live))
            {
                return NotConnected;
            }

            WireWriter writer = RentWriter();
            try
            {
                ulong seq = _nextSeq;
                int command = writer.BeginMessage(2);
                writer.AppendUInt64(1, seq);
                writer.AppendUInt32(2, type.Id);
                int payload = writer.BeginMessage(3);
                type.Write(writer, in body);
                writer.EndField(3, payload);
                writer.EndMessage(command);

                return Dispatch(transport, writer, seq);
            }
            finally
            {
                ReturnWriter(writer);
            }
        }

        /// <summary>Sends a command whose body is already encoded.</summary>
        public Task<Result> SendEncoded(uint typeId, ReadOnlySpan<byte> payload)
        {
            ITransport? transport = _transport;
            if (transport == null || (Status != SessionStatus.Syncing && Status != SessionStatus.Live))
            {
                return NotConnected;
            }

            WireWriter writer = RentWriter();
            try
            {
                ulong seq = _nextSeq;
                int command = writer.BeginMessage(2);
                writer.AppendUInt64(1, seq);
                writer.AppendUInt32(2, typeId);
                writer.AppendBytes(3, payload);
                writer.EndMessage(command);

                return Dispatch(transport, writer, seq);
            }
            finally
            {
                ReturnWriter(writer);
            }
        }

        /// <summary>
        /// Decodes an encoded body of the command with the given type ID and sends it the way the
        /// generated API would: what a tool that replays recorded commands needs.
        /// </summary>
        public Task<Result> Resend(uint typeId, ReadOnlySpan<byte> payload)
        {
            if (!Schema.TryGet(typeId, out SchemaType type) || type.Kind != SchemaKind.Command)
            {
                throw new ArgumentException("the schema has no command with type ID " + typeId);
            }

            return type.SendPayload(this, payload);
        }

        private Task<Result> Dispatch(ITransport transport, WireWriter writer, ulong seq)
        {
            // The command is whole: only now is its sequence number spent.
            _nextSeq = seq + 1;
            var waiting = new TaskCompletionSource<Result>();
            _pending.Add(seq, waiting);
            transport.Send(writer.Written);
            return waiting.Task;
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
        private void FailPending(ResultCode code, string message, ref List<Exception>? errors)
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
                if (!_pending.Remove(seq, out TaskCompletionSource<Result>? waiting))
                {
                    continue;
                }

                try
                {
                    Complete(seq, waiting, result);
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
        private void Complete(ulong seq, TaskCompletionSource<Result> waiting, Result result)
        {
            try
            {
                CommandCompleted?.Invoke(seq, result);
            }
            finally
            {
                waiting.TrySetResult(result);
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
                if (reader.Field >= 1 && reader.Field <= 3)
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
                default:
                    // A kind of message this client does not know: skipped.
                    break;
            }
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

            bool epochChanged = _haveStreamEpoch && streamEpoch != StreamEpoch;
            StreamEpoch = streamEpoch;
            _haveStreamEpoch = true;
            TickRate = tickRate;

            if (epochChanged)
            {
                // Another history of the shard: nothing the client holds belongs to it. All of it
                // goes whatever a handler does on the way, so that nothing of the old epoch is left.
                State.Ready = false;
                State.Tick = 0;
                _nextSeq = 1;
                State.Clear();
                State.ForgetWatches();
                FailPending(ResultCode.StreamEpochChanged, "the shard came back with a new stream epoch", ref _deferred);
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
                stream.Dispatch(payload);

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

            if (!_pending.Remove(seq, out TaskCompletionSource<Result>? waiting))
            {
                return;
            }

            // An observer's error does not stop the frame: the other replies are its commands' only
            // answer. Receive throws it once the frame is whole, and the stream goes on.
            try
            {
                Complete(seq, waiting, new Result((ResultCode)code, text));
            }
            catch (Exception e)
            {
                Note(ref _deferred, e);
            }
        }
    }
}
