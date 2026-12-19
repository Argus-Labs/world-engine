using System;
using System.Collections.Generic;
using System.IO;
using System.Threading;
using System.Threading.Tasks;

namespace WorldEngine.World
{
    /// <summary>Lifecycle state of a <see cref="ShardSession"/>.</summary>
    public enum SessionStatus
    {
        /// <summary>Not connected yet.</summary>
        Idle,

        /// <summary>Transport connected and ClientHello sent; waiting for ServerHello.</summary>
        Connecting,

        /// <summary>ServerHello(OK) accepted; waiting for the initial Baseline frame.</summary>
        Syncing,

        /// <summary>Baseline applied and state is live.</summary>
        Live,

        /// <summary>Connection ended with a recoverable or auth-refreshable end.</summary>
        Disconnected,

        /// <summary>Server rejected the client schema (4004). Terminal; never reconnect with this build.</summary>
        UpdateRequired,

        /// <summary>A newer session of the same identity replaced this one (4001). Terminal.</summary>
        Superseded,

        /// <summary>Permanent protocol/policy failure (4002/4008/malformed frame). Terminal.</summary>
        Failed,

        /// <summary>Session was explicitly closed or disposed.</summary>
        Closed,
    }

    /// <summary>Metadata about one applied Tick frame.</summary>
    public readonly struct FrameInfo
    {
        internal FrameInfo(ulong tick, ulong previousTick, bool reset)
        {
            Tick = tick;
            PreviousTick = previousTick;
            Reset = reset;
        }

        /// <summary>Tick number of this frame.</summary>
        public ulong Tick { get; }

        /// <summary>Previous tick number before this frame was applied.</summary>
        public ulong PreviousTick { get; }

        /// <summary>True if the run reset on this tick.</summary>
        public bool Reset { get; }

        /// <summary>Number of silent ticks omitted between <see cref="PreviousTick"/> and <see cref="Tick"/>.</summary>
        public ulong TicksSkipped => Tick > PreviousTick ? Tick - PreviousTick - 1 : 0;
    }

    /// <summary>Options for <see cref="ShardSession.ConnectAsync(Uri, ConnectOptions?, CancellationToken)"/>.</summary>
    public sealed class ConnectOptions
    {
        /// <summary>Bearer/JWT authentication token sent in ClientHello.</summary>
        public string AuthToken { get; set; } = string.Empty;

        /// <summary>Development player identity used when connecting to a <c>--dev</c> shard.</summary>
        public string DevPlayer { get; set; } = string.Empty;

        /// <summary>Maximum number of inbound frames buffered before triggering lag disconnect.</summary>
        public int MaxInboundMessages { get; set; } = 1024;

        /// <summary>Maximum inbound buffered bytes before triggering lag disconnect.</summary>
        public long MaxInboundBytes { get; set; } = 32 * 1024 * 1024;

        /// <summary>Maximum inbound frames applied during a single <see cref="ShardSession.Poll"/> call.</summary>
        public int MaxMessagesPerPoll { get; set; } = 64;

        /// <summary>Maximum commands packed into a single CommandBatch wire frame (1..256).</summary>
        public int MaxCommandBatchSize { get; set; } = 256;

        /// <summary>Maximum unacknowledged commands permitted in flight.</summary>
        public int MaxPendingCommands { get; set; } = ShardSession.Window;

        /// <summary>Optional custom transport (for tests or Unity WebGL). Defaults to <see cref="WebSocketTransport"/>.</summary>
        public ITransport? Transport { get; set; }
    }

    /// <summary>
    /// Slim v4 client session speaking binary MessagePack over WebSocket.
    /// Frames received on background transport threads are queued in a bounded buffer and applied
    /// strictly on the caller's thread during <see cref="Poll"/>.
    /// </summary>
    public sealed class ShardSession : IDisposable
    {
        /// <summary>Default maximum in-flight unacknowledged command window.</summary>
        public const int Window = 128;

        private const byte ClientFrameHello = 1;
        private const byte ClientFrameCommandBatch = 2;

        private const byte ServerFrameHello = 1;
        private const byte ServerFrameBaseline = 2;
        private const byte ServerFrameTick = 3;
        private const byte ServerFrameGoodbye = 4;
        private const byte ServerFrameCompressedBaseline = 5;

        private static readonly Task<Result> NotConnectedResult =
            Task.FromResult(new Result(ReplyCode.Disconnected, "session is not connected"));

        private static readonly Task<Result> BacklogResult =
            Task.FromResult(new Result(ReplyCode.Disconnected, "too many pending commands"));

        private readonly Dictionary<uint, ISyncMapStore> _maps = new Dictionary<uint, ISyncMapStore>();
        private readonly Dictionary<uint, ISyncVarStore> _vars = new Dictionary<uint, ISyncVarStore>();
        private readonly Dictionary<uint, ISyncPlayerStore> _playerVars = new Dictionary<uint, ISyncPlayerStore>();
        private readonly Dictionary<uint, IEventDispatcher> _events = new Dictionary<uint, IEventDispatcher>();
        private readonly Action<Exception> _onHandlerError;
        private bool _statusNotifyPending;
        private SessionStatus _statusNotifyValue;

        private readonly Dictionary<ulong, PendingCommand> _pending = new Dictionary<ulong, PendingCommand>();
        private readonly List<OutboundCommand> _outboundBatch = new List<OutboundCommand>();
        private sealed class OutboundConnection
        {
            public readonly SemaphoreSlim Gate = new SemaphoreSlim(1, 1);
            // Guarded by _outboundBatch, including requests waiting for Gate.
            public int FlushRequests;
        }
        private OutboundConnection _outboundConnection = new OutboundConnection();
        private long _commandBytes;
        private readonly MsgPackWriter _cmdBodyWriter = new MsgPackWriter(256);
        private readonly MsgPackWriter _frameWriter = new MsgPackWriter(512);

        private readonly object _inboundLock = new object();
        private readonly Queue<InboundFrame> _inbound = new Queue<InboundFrame>();
        private long _inboundBytes;
        private bool _inboundOverflow;
        private StreamEnd? _pendingEnd;

        private ITransport? _transport;
        private Action<byte[]>? _onTransportMessage;
        private Action<StreamEnd>? _onTransportClosed;
        private bool _ownsTransport;
        private int _connGen;
        private ulong _nextSeq = 1;
        private bool _polling;
        private bool _disposed;

        private int _maxInboundMessages = 1024;
        private long _maxInboundBytes = 32 * 1024 * 1024;
        private int _maxMessagesPerPoll = 64;
        private int _maxCommandBatchSize = 256;
        private int _maxPendingCommands = Window;

        private SimulatedLatency? _latency;

        private readonly struct InboundFrame
        {
            public readonly byte[] Payload;
            public readonly double EnqueuedMs;

            public InboundFrame(byte[] payload, double enqueuedMs)
            {
                Payload = payload;
                EnqueuedMs = enqueuedMs;
            }
        }

        private readonly struct OutboundCommand
        {
            public readonly ulong Seq;
            public readonly uint TypeId;
            public readonly byte[] Payload;

            public OutboundCommand(ulong seq, uint typeId, byte[] payload)
            {
                Seq = seq;
                TypeId = typeId;
                Payload = payload;
            }
        }

        private readonly struct PendingCommand
        {
            public readonly TaskCompletionSource<Result> Tcs;
            public readonly double SentMs;

            public PendingCommand(TaskCompletionSource<Result> tcs, double sentMs)
            {
                Tcs = tcs;
                SentMs = sentMs;
            }
        }

        private ref struct EventCursor
        {
            public bool HasItem;
            public uint OrderIdx;
            public uint TypeId;
            public ReadOnlySpan<byte> Payload;
        }

        public ShardSession(WorldSchema schema)
            : this(schema, null)
        {
        }

        public ShardSession(WorldSchema schema, Func<double>? milliseconds)
        {
            Schema = schema ?? throw new ArgumentNullException(nameof(schema));
            Clock = new NetworkClock(milliseconds);
            _onHandlerError = ReportHandlerError;

            for (int i = 0; i < schema.Descriptors.Count; i++)
            {
                ITypeDescriptor desc = schema.Descriptors[i];
                if (desc is ISyncMapDescriptor mapDesc)
                {
                    _maps.Add(desc.TypeId, mapDesc.CreateStore());
                }
                else if (desc is ISyncVarDescriptor varDesc)
                {
                    _vars.Add(desc.TypeId, varDesc.CreateStore());
                }
                else if (desc is ISyncPlayerDescriptor playerDesc)
                {
                    _playerVars.Add(desc.TypeId, playerDesc.CreateStore());
                }
                else if (desc is IEventDescriptor eventDesc)
                {
                    _events.Add(desc.TypeId, eventDesc.CreateStream());
                }
            }
        }

        public WorldSchema Schema { get; }
        public NetworkClock Clock { get; }
        public SessionStatus Status { get; private set; }
        public bool Ready { get; private set; }
        public ulong Tick { get; private set; }
        public uint TickRate { get; private set; }
        public string SessionId { get; private set; } = string.Empty;
        public string ServerSchemaHash { get; private set; } = string.Empty;
        public ulong ServerSchemaRevision { get; private set; }
        public StreamEnd? LastEnd { get; private set; }
        public bool MayReconnect => Status == SessionStatus.Disconnected && LastEnd.HasValue && LastEnd.Value.MayReconnect;
        public int PendingCommands => _pending.Count;
        public long ReceivedBytes { get; private set; }
        public long CommandBytes => Interlocked.Read(ref _commandBytes);

        public int InboundMessages
        {
            get
            {
                lock (_inboundLock)
                {
                    return _inbound.Count;
                }
            }
        }

        public TimeSpan InboundAge
        {
            get
            {
                lock (_inboundLock)
                {
                    if (_inbound.Count == 0)
                    {
                        return TimeSpan.Zero;
                    }

                    double ageMs = Math.Max(0, Clock.Now - _inbound.Peek().EnqueuedMs);
                    return TimeSpan.FromMilliseconds(ageMs);
                }
            }
        }

        public event Action<SessionStatus>? StatusChanged;
        public event Action<FrameInfo>? FrameApplied;
        public event Action? BaselineApplied;
        public event Action? RunReset;
        public event Action<StreamEnd>? Ended;
        /// <summary>Raised when a user callback throws during <see cref="Poll"/> without aborting the tick.</summary>
        public event Action<Exception>? HandlerError;

        public SyncMap<TKey, TValue> Map<TKey, TValue>(SyncMapType<TKey, TValue> type)
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            if (_maps.TryGetValue(type.TypeId, out ISyncMapStore? store) &&
                store is SyncMap<TKey, TValue> typed &&
                ReferenceEquals(store.Descriptor, type))
            {
                return typed;
            }

            throw new ArgumentException(type.Name + " is not a SyncMap of this session's schema.", nameof(type));
        }

        public SyncVar<T> Var<T>(SyncVarType<T> type)
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            if (_vars.TryGetValue(type.TypeId, out ISyncVarStore? store) &&
                store is SyncVar<T> typed &&
                ReferenceEquals(store.Descriptor, type))
            {
                return typed;
            }

            throw new ArgumentException(type.Name + " is not a SyncVar of this session's schema.", nameof(type));
        }

        public SyncPlayer<T> PlayerVar<T>(SyncPlayerType<T> type)
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            if (_playerVars.TryGetValue(type.TypeId, out ISyncPlayerStore? store) &&
                store is SyncPlayer<T> typed &&
                ReferenceEquals(store.Descriptor, type))
            {
                return typed;
            }

            throw new ArgumentException(type.Name + " is not a SyncPlayer of this session's schema.", nameof(type));
        }

        public EventStream<T> Events<T>(EventType<T> type)
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            if (_events.TryGetValue(type.TypeId, out IEventDispatcher? stream) &&
                stream is EventStream<T> typed &&
                ReferenceEquals(stream.Descriptor, type))
            {
                return typed;
            }

            throw new ArgumentException(type.Name + " is not an Event of this session's schema.", nameof(type));
        }

        public Task ConnectAsync(string url, ConnectOptions? options = null, CancellationToken ct = default)
        {
            if (string.IsNullOrEmpty(url))
            {
                throw new ArgumentNullException(nameof(url));
            }

            return ConnectAsync(new Uri(url), options, ct);
        }

        public async Task ConnectAsync(Uri uri, ConnectOptions? options = null, CancellationToken ct = default)
        {
            if (uri == null)
            {
                throw new ArgumentNullException(nameof(uri));
            }

            if (_disposed || Status == SessionStatus.Closed)
            {
                throw new ObjectDisposedException(nameof(ShardSession));
            }

            if (Status == SessionStatus.UpdateRequired)
            {
                throw new InvalidOperationException("Client update required; cannot reconnect with an incompatible schema.");
            }

            ConnectOptions opts = options ?? new ConnectOptions();
            _maxInboundMessages = Math.Max(1, opts.MaxInboundMessages);
            _maxInboundBytes = Math.Max(1024, opts.MaxInboundBytes);
            _maxMessagesPerPoll = Math.Max(1, opts.MaxMessagesPerPoll);
            _maxCommandBatchSize = Math.Clamp(opts.MaxCommandBatchSize, 1, 256);
            _maxPendingCommands = Math.Max(1, opts.MaxPendingCommands);

            DetachCurrentTransport(dispose: true);
            FailPendingCommands("reconnecting");
            ClearInboundQueue();
            lock (_outboundBatch) { _outboundBatch.Clear(); }
            _latency?.Clear();
            _nextSeq = 1;
            Ready = false;
            LastEnd = null;
            SessionId = string.Empty;

            bool ownsTransport = opts.Transport == null;
            ITransport transport = opts.Transport ?? new WebSocketTransport();
            int gen = ++_connGen;

            _outboundConnection = new OutboundConnection();
            _transport = transport;
            _ownsTransport = ownsTransport;
            _onTransportMessage = payload => OnTransportMessage(gen, payload);
            _onTransportClosed = end => OnTransportClosed(gen, end);

            transport.MessageReceived += _onTransportMessage;
            transport.Closed += _onTransportClosed;

            try
            {
                await transport.ConnectAsync(uri, ct).ConfigureAwait(false);
                byte[] hello = EncodeClientHello(opts.AuthToken ?? string.Empty, opts.DevPlayer ?? string.Empty);
                await transport.SendAsync(hello, ct).ConfigureAwait(false);
            }
            catch
            {
                if (_connGen == gen)
                {
                    DetachCurrentTransport(dispose: true);
                    SetStatus(SessionStatus.Disconnected, deferNotify: true);
                }

                throw;
            }

            if (_connGen == gen)
            {
                SetStatus(SessionStatus.Connecting, deferNotify: true);
            }
        }

        /// <summary>
        /// Enqueues a typed command into the session's outbound command batch.
        /// Batched commands are sent on <see cref="FlushCommands"/>, <see cref="Poll"/>, or automatically
        /// when the batch reaches <see cref="ConnectOptions.MaxCommandBatchSize"/>.
        /// </summary>
        public Task<Result> Send<T>(CommandType<T> type, in T body)
        {
            if (type == null)
            {
                throw new ArgumentNullException(nameof(type));
            }

            if (!Schema.TryGetDescriptor(type.TypeId, out ITypeDescriptor desc) || !ReferenceEquals(desc, type))
            {
                throw new ArgumentException(type.Name + " is not a Command of this session's schema.", nameof(type));
            }

            if (_transport == null || (Status != SessionStatus.Syncing && Status != SessionStatus.Live))
            {
                return NotConnectedResult;
            }

            if (_pending.Count >= _maxPendingCommands)
            {
                return BacklogResult;
            }

            _cmdBodyWriter.Reset();
            type.WriteValue(_cmdBodyWriter, in body);
            byte[] payload = _cmdBodyWriter.ToArray();

            ulong seq = _nextSeq++;
            var tcs = new TaskCompletionSource<Result>();
            double now = Clock.Now;
            _pending.Add(seq, new PendingCommand(tcs, now));

            if (_latency != null)
            {
                _latency.Queue(seq, type.TypeId, payload, now);
            }
            else
            {
                bool automatic;
                ITransport? transport;
                int generation;
                OutboundConnection connection;
                lock (_outboundBatch)
                {
                    _outboundBatch.Add(new OutboundCommand(seq, type.TypeId, payload));
                    automatic = TryReserveAutoFlush(out transport, out generation, out connection);
                }
                if (automatic)
                {
                    _ = SendOutboundBatchesAsync(transport!, generation, connection, CancellationToken.None, automatic: true);
                }
            }

            return tcs.Task;
        }

        /// <summary>Flushes any queued outbound commands as one or more CommandBatch frames.</summary>
        public void FlushCommands()
        {
            _ = FlushCommandsAsync(CancellationToken.None);
        }

        /// <summary>
        /// Flushes queued outbound commands as CommandBatch frames. Caller cancellation leaves
        /// the canceled chunk queued for a later flush while the transport remains live.
        /// Transport termination and pending command failure are processed by Poll.
        /// </summary>
        public Task FlushCommandsAsync(CancellationToken ct = default)
        {
            if (ct.IsCancellationRequested) return Task.FromCanceled(ct);

            ITransport? transport = _transport;
            if (transport == null || (Status != SessionStatus.Syncing && Status != SessionStatus.Live))
            {
                return Task.CompletedTask;
            }

            if (_latency != null)
            {
                double now = Clock.Now;
                while (_latency.TryDequeueDue(now, out ulong seq, out uint typeId, out byte[] payload))
                {
                    if (_pending.ContainsKey(seq))
                    {
                        lock (_outboundBatch) { _outboundBatch.Add(new OutboundCommand(seq, typeId, payload)); }
                    }
                }
            }

            int generation;
            OutboundConnection connection;
            lock (_outboundBatch)
            {
                if (_outboundBatch.Count == 0) return Task.CompletedTask;
                generation = _connGen;
                connection = _outboundConnection;
                connection.FlushRequests++;
            }

            return SendOutboundBatchesAsync(transport, generation, connection, ct, automatic: false);
        }

        /// <summary>
        /// Flushes outbound command batches, drains and applies up to <see cref="ConnectOptions.MaxMessagesPerPoll"/>
        /// inbound frames on the caller's thread, and processes any pending stream termination.
        /// Returns the number of inbound frames applied.
        /// </summary>
        public int Poll()
        {
            if (_polling)
            {
                throw new InvalidOperationException("Cannot call Poll recursively from a session callback.");
            }

            if (_disposed)
            {
                return 0;
            }

            FlushPendingStatusNotification();

            if (_transport == null)
            {
                return 0;
            }

            _polling = true;
            int applied = 0;
            int gen = _connGen;

            try
            {
                FlushCommands();

                while (applied < _maxMessagesPerPoll && gen == _connGen && IsOpen)
                {
                    byte[]? payload = null;
                    bool overflow = false;

                    lock (_inboundLock)
                    {
                        if (_inboundOverflow)
                        {
                            overflow = true;
                            _inbound.Clear();
                            _inboundBytes = 0;
                            _inboundOverflow = false;
                        }
                        else if (_inbound.Count > 0)
                        {
                            if (_latency != null)
                            {
                                double oldestAge = Math.Max(0, Clock.Now - _inbound.Peek().EnqueuedMs);
                                if (!_latency.Ready(hasInbound: true, oldestAge))
                                {
                                    break;
                                }
                            }

                            InboundFrame frame = _inbound.Dequeue();
                            _inboundBytes -= frame.Payload.Length;
                            payload = frame.Payload;
                        }
                    }

                    if (overflow)
                    {
                        FinishSession(new StreamEnd(StreamEndKind.Unavailable, WebSocketCloseCodes.Lagged, "inbound queue overflow"));
                        return applied;
                    }

                    if (payload == null)
                    {
                        break;
                    }

                    ApplyRawFrame(payload);
                    applied++;
                }

                if (gen == _connGen && IsOpen)
                {
                    FlushCommands();

                    StreamEnd? endToDeliver = null;
                    lock (_inboundLock)
                    {
                        if (_inboundOverflow)
                        {
                            _inbound.Clear();
                            _inboundBytes = 0;
                            _inboundOverflow = false;
                            endToDeliver = new StreamEnd(StreamEndKind.Unavailable, WebSocketCloseCodes.Lagged, "inbound queue overflow");
                        }
                        else if (_inbound.Count == 0 && _pendingEnd.HasValue)
                        {
                            endToDeliver = _pendingEnd;
                            _pendingEnd = null;
                        }
                    }

                    if (endToDeliver.HasValue)
                    {
                        FinishSession(endToDeliver.Value);
                    }
                }
            }
            finally
            {
                _polling = false;
            }

            return applied;
        }

        /// <summary>Configures artificial network delay for local playtesting and editor tooling. Zero disables.</summary>
        public void SimulateLatency(int uploadMs, int downloadMs, int jitterMs = 0, uint seed = 1)
        {
            if (uploadMs < 0) throw new ArgumentOutOfRangeException(nameof(uploadMs));
            if (downloadMs < 0) throw new ArgumentOutOfRangeException(nameof(downloadMs));
            if (jitterMs < 0) throw new ArgumentOutOfRangeException(nameof(jitterMs));

            if (_latency != null)
            {
                while (_latency.TryDequeueAny(out ulong seq, out uint typeId, out byte[] payload))
                {
                    if (_pending.ContainsKey(seq))
                    {
                        lock (_outboundBatch) { _outboundBatch.Add(new OutboundCommand(seq, typeId, payload)); }
                    }
                }
            }

            _latency = uploadMs == 0 && downloadMs == 0 && jitterMs == 0
                ? null
                : new SimulatedLatency(uploadMs, downloadMs, jitterMs, seed);

            if (_latency == null)
            {
                FlushCommands();
            }
        }

        /// <summary>Simulates an abrupt network disconnect for local testing and editor tooling.</summary>
        public void SimulateDisconnect()
        {
            if (!IsOpen)
            {
                return;
            }

            OnTransportClosed(_connGen, new StreamEnd(StreamEndKind.Closed, WebSocketCloseCodes.Abnormal, "simulated disconnect"));
        }

        public async Task CloseAsync(int code = WebSocketCloseCodes.Normal, string reason = "", CancellationToken ct = default)
        {
            if (Status == SessionStatus.Closed)
            {
                return;
            }

            ITransport? transport = _transport;
            Action<byte[]>? onMsg = _onTransportMessage;
            Action<StreamEnd>? onClosed = _onTransportClosed;
            bool owns = _ownsTransport;
            _connGen++;
            _transport = null;
            _onTransportMessage = null;
            _onTransportClosed = null;
            _ownsTransport = false;

            if (transport != null)
            {
                if (onMsg != null) transport.MessageReceived -= onMsg;
                if (onClosed != null) transport.Closed -= onClosed;
            }

            ClearInboundQueue();
            lock (_outboundBatch) { _outboundBatch.Clear(); }
            _latency?.Clear();
            Ready = false;
            SetStatus(SessionStatus.Closed);
            FailPendingCommands("session closed");

            if (transport != null)
            {
                try
                {
                    await transport.CloseAsync(code, reason, ct).ConfigureAwait(false);
                }
                catch (Exception)
                {
                }
                finally
                {
                    if (owns)
                    {
                        transport.Dispose();
                    }
                }
            }
        }

        public void Dispose()
        {
            if (_disposed)
            {
                return;
            }

            _disposed = true;
            DetachCurrentTransport(dispose: true);
            ClearInboundQueue();
            lock (_outboundBatch) { _outboundBatch.Clear(); }
            _latency?.Clear();
            Ready = false;
            SetStatus(SessionStatus.Closed);
            FailPendingCommands("session disposed");
        }

        private bool IsOpen =>
            Status == SessionStatus.Connecting ||
            Status == SessionStatus.Syncing ||
            Status == SessionStatus.Live;

        private void OnTransportMessage(int gen, byte[] payload)
        {
            lock (_inboundLock)
            {
                if (gen != _connGen)
                {
                    return;
                }

                if (_inboundOverflow)
                {
                    return;
                }

                if (_inbound.Count >= _maxInboundMessages || _inboundBytes + payload.Length > _maxInboundBytes)
                {
                    _inboundOverflow = true;
                    return;
                }

                _inbound.Enqueue(new InboundFrame(payload, Clock.Now));
                _inboundBytes += payload.Length;
            }
        }

        private void OnTransportClosed(int gen, StreamEnd end)
        {
            lock (_inboundLock)
            {
                if (gen != _connGen)
                {
                    return;
                }

                if (!_pendingEnd.HasValue)
                {
                    _pendingEnd = end;
                }
            }
        }

        private byte[] EncodeClientHello(string authToken, string devPlayer)
        {
            var writer = new MsgPackWriter(256);
            writer.WriteArrayHeader(2);
            writer.WriteUInt64(ClientFrameHello);
            writer.WriteArrayHeader(6);
            writer.WriteUInt64(Schema.ProtocolVersion);
            writer.WriteString(Schema.SchemaHash);
            writer.WriteUInt64(Schema.SchemaRevision);

            string[] accepted = Schema.AcceptedHashesArray;
            writer.WriteArrayHeader(accepted.Length);
            for (int i = 0; i < accepted.Length; i++)
            {
                writer.WriteString(accepted[i]);
            }

            writer.WriteString(authToken);
            writer.WriteString(devPlayer);
            return writer.ToArray();
        }

        // Called with _outboundBatch locked. Reserve here, but invoke the sender only
        // after releasing the lock: transport code may coordinate with another thread.
        private bool TryReserveAutoFlush(out ITransport? transport, out int generation,
            out OutboundConnection connection)
        {
            transport = _transport;
            generation = _connGen;
            connection = _outboundConnection;
            if (transport == null || connection.FlushRequests != 0 ||
                _outboundBatch.Count < _maxCommandBatchSize) return false;
            connection.FlushRequests++;
            return true;
        }

        private async Task SendOutboundBatchesAsync(ITransport transport, int generation,
            OutboundConnection connection, CancellationToken ct, bool automatic)
        {
            bool acquired = false;
            bool completed = false;
            try
            {
                await connection.Gate.WaitAsync(ct).ConfigureAwait(false);
                acquired = true;
                int remaining;
                lock (_outboundBatch)
                {
                    remaining = _outboundBatch.Count;
                    if (automatic) remaining -= remaining % _maxCommandBatchSize;
                }
                while (remaining > 0)
                {
                    ct.ThrowIfCancellationRequested();
                    byte[] raw;
                    int chunk;
                    lock (_outboundBatch)
                    {
                        if (generation != _connGen || transport != _transport) return;
                        chunk = Math.Min(_maxCommandBatchSize, Math.Min(remaining, _outboundBatch.Count));
                        if (chunk == 0) return;
                        _frameWriter.Reset();
                        _frameWriter.WriteArrayHeader(2);
                        _frameWriter.WriteUInt64(ClientFrameCommandBatch);
                        _frameWriter.WriteArrayHeader(chunk);
                        for (int i = 0; i < chunk; i++)
                        {
                            OutboundCommand cmd = _outboundBatch[i];
                            _frameWriter.WriteArrayHeader(3);
                            _frameWriter.WriteUInt64(cmd.Seq);
                            _frameWriter.WriteUInt64(cmd.TypeId);
                            _frameWriter.WriteBytes(cmd.Payload);
                        }
                        raw = _frameWriter.ToArray();
                    }

                    try
                    {
                        ct.ThrowIfCancellationRequested();
                        await transport.SendAsync(raw, ct).ConfigureAwait(false);
                    }
                    catch (Exception) when (ct.IsCancellationRequested)
                    {
                        // Normalize transport-linked cancellation to the caller's token.
                        ct.ThrowIfCancellationRequested();
                    }
                    catch (Exception)
                    {
                        // Leave unsent chunks intact. Closed/Poll handles transport termination.
                        return;
                    }
                    lock (_outboundBatch)
                    {
                        if (generation != _connGen || transport != _transport) return;
                        _outboundBatch.RemoveRange(0, chunk);
                        Interlocked.Add(ref _commandBytes, raw.Length);
                    }
                    remaining -= chunk;
                }
                completed = true;
            }
            finally
            {
                if (acquired) connection.Gate.Release();
                bool automaticFlush = false;
                ITransport? nextTransport = null;
                int nextGeneration = 0;
                OutboundConnection nextConnection = connection;
                lock (_outboundBatch)
                {
                    connection.FlushRequests--;
                    if (completed && generation == _connGen && transport == _transport)
                    {
                        automaticFlush = TryReserveAutoFlush(out nextTransport, out nextGeneration, out nextConnection);
                    }
                }
                if (automaticFlush)
                {
                    _ = SendOutboundBatchesAsync(nextTransport!, nextGeneration, nextConnection, CancellationToken.None, automatic: true);
                }
            }
        }

        private void ApplyRawFrame(byte[] raw)
        {
            ReceivedBytes += raw.Length;

            try
            {
                var r = new MsgPackReader(raw);
                int envLen = r.ReadArrayHeader();
                if (envLen < 2)
                {
                    throw new InvalidDataException("Expected at least 2-element server frame envelope, got " + envLen + ".");
                }

                uint kind = r.ReadUInt32();
                switch (kind)
                {
                    case ServerFrameHello:
                        ApplyServerHello(ref r);
                        for (int i = 2; i < envLen; i++) r.Skip();
                        break;
                    case ServerFrameBaseline:
                        ApplyBaselineBody(ref r);
                        for (int i = 2; i < envLen; i++) r.Skip();
                        break;
                    case ServerFrameCompressedBaseline:
                        ApplyCompressedBaseline(ref r);
                        for (int i = 2; i < envLen; i++) r.Skip();
                        break;
                    case ServerFrameTick:
                        ApplyTickBody(ref r);
                        for (int i = 2; i < envLen; i++) r.Skip();
                        break;
                    case ServerFrameGoodbye:
                        ApplyGoodbye(ref r);
                        for (int i = 2; i < envLen; i++) r.Skip();
                        break;
                    default:
                        // Forward-compatible: skip unknown server frame kinds cleanly.
                        for (int i = 1; i < envLen; i++) r.Skip();
                        break;
                }
            }
            catch (InvalidDataException ex)
            {
                FinishSession(new StreamEnd(StreamEndKind.Failed, 0, ex.Message));
            }
        }

        private void ApplyServerHello(ref MsgPackReader r)
        {
            if (Status != SessionStatus.Connecting)
            {
                throw new InvalidDataException("Unexpected ServerHello in state " + Status + ".");
            }

            int fields = r.ReadArrayHeader();
            if (fields < 6)
            {
                throw new InvalidDataException("ServerHello requires at least 6 fields, got " + fields + ".");
            }

            HelloStatus status = (HelloStatus)r.ReadByte();
            string serverHash = r.ReadString();
            ulong serverRev = r.ReadUInt64();
            uint tickRateHz = r.ReadUInt32();
            string sessionId = r.ReadString();
            string message = r.ReadString();

            for (int i = 6; i < fields; i++)
            {
                r.Skip();
            }

            ServerSchemaHash = serverHash;
            ServerSchemaRevision = serverRev;
            TickRate = tickRateHz;
            SessionId = sessionId;

            if (status != HelloStatus.Ok)
            {
                FinishSession(StreamEnd.FromHelloStatus(status, message));
                return;
            }

            SetStatus(SessionStatus.Syncing);
        }

        private void ApplyCompressedBaseline(ref MsgPackReader r)
        {
            int fields = r.ReadArrayHeader();
            if (fields < 1)
            {
                throw new InvalidDataException("CompressedBaseline requires at least 1 field.");
            }

            ReadOnlySpan<byte> compressed = r.ReadBytesSpan();
            for (int i = 1; i < fields; i++)
            {
                r.Skip();
            }

            byte[] plain = DeflateCodec.DecompressRaw(compressed, DeflateCodec.MaxDecompressedBaseline);
            var inner = new MsgPackReader(plain);
            ApplyBaselineBody(ref inner);
        }

        private void ApplyBaselineBody(ref MsgPackReader r)
        {
            if (Status != SessionStatus.Syncing && Status != SessionStatus.Live)
            {
                throw new InvalidDataException("Unexpected Baseline in state " + Status + ".");
            }

            int fields = r.ReadArrayHeader();
            if (fields < 5)
            {
                throw new InvalidDataException("Baseline requires at least 5 fields, got " + fields + ".");
            }

            ulong tick = r.ReadUInt64();
            _ = r.ReadBool(); // reset flag (always false on initial baseline)

            ClearAllStores(notify: true);
            Tick = tick;
            Clock.Reset(tick, TickRate);

            ApplyMapUpsertSections(ref r);
            ApplyVarSections(ref r);
            ApplyPlayerUpsertSections(ref r);

            for (int i = 5; i < fields; i++)
            {
                r.Skip();
            }

            Ready = true;
            SetStatus(SessionStatus.Live);
            SafeInvoke(BaselineApplied);
        }

        private void ApplyTickBody(ref MsgPackReader r)
        {
            if (Status != SessionStatus.Live)
            {
                throw new InvalidDataException("Unexpected Tick frame before Baseline.");
            }

            int fields = r.ReadArrayHeader();
            if (fields < 4)
            {
                throw new InvalidDataException("Tick frame requires at least 4 fields, got " + fields + ".");
            }

            ulong tick = r.ReadUInt64();
            bool reset = r.ReadBool();
            ReadOnlySpan<byte> sharedBytes = r.ReadBytesSpan();
            ReadOnlySpan<byte> ownBytes = r.ReadBytesSpan();

            for (int i = 4; i < fields; i++)
            {
                r.Skip();
            }

            int gen = _connGen;
            ulong prevTick = Tick;
            if (reset)
            {
                ClearAllStores(notify: true);
            }

            if (gen != _connGen)
            {
                return;
            }

            Tick = tick;
            Clock.Frame(tick);

            // Step 1: Apply all state changes in sharedBlock up to broadcastEvents.
            var br = new MsgPackReader(sharedBytes);
            int sharedExtra = 0;
            int bRem = 0;
            if (sharedBytes.Length > 0)
            {
                int sf = br.ReadArrayHeader();
                if (sf < 4)
                {
                    throw new InvalidDataException("Tick sharedBlock requires at least 4 fields, got " + sf + ".");
                }

                sharedExtra = sf - 4;
                ApplyMapUpsertSections(ref br);
                ApplyMapDeleteSections(ref br);
                ApplyVarSections(ref br);
                bRem = br.ReadArrayHeader();
            }

            // Step 2: Apply all private player state changes in ownBlock up to toEvents.
            var tr = new MsgPackReader(ownBytes);
            int ownExtra = 0;
            int tRem = 0;
            bool hasOwn = ownBytes.Length > 0;
            if (hasOwn)
            {
                int of = tr.ReadArrayHeader();
                if (of < 4)
                {
                    throw new InvalidDataException("Tick ownBlock requires at least 4 fields, got " + of + ".");
                }

                ownExtra = of - 4;
                ApplyPlayerUpsertSections(ref tr);
                ApplyPlayerDeletes(ref tr);
                tRem = tr.ReadArrayHeader();
            }

            if (gen != _connGen)
            {
                return;
            }

            // Step 3: Merge broadcastEvents + toEvents by orderIdx in-place without allocating per-event byte[].
            DispatchMergedEvents(ref br, bRem, ref tr, tRem, tick);

            for (int i = 0; i < sharedExtra; i++)
            {
                br.Skip();
            }

            if (gen != _connGen)
            {
                return;
            }

            // Step 4: Apply command replies from ownBlock (tr is positioned right at replies).
            if (hasOwn)
            {
                ApplyReplies(ref tr);
                for (int i = 0; i < ownExtra; i++)
                {
                    tr.Skip();
                }
            }

            if (gen != _connGen)
            {
                return;
            }

            if (reset)
            {
                SafeInvoke(RunReset);
            }

            if (gen != _connGen)
            {
                return;
            }

            SafeInvoke(FrameApplied, new FrameInfo(tick, prevTick, reset));
        }

        private void ApplyGoodbye(ref MsgPackReader r)
        {
            int fields = r.ReadArrayHeader();
            if (fields < 2)
            {
                throw new InvalidDataException("Goodbye requires at least 2 fields, got " + fields + ".");
            }

            GoodbyeReason reason = (GoodbyeReason)r.ReadByte();
            string message = r.ReadString();
            for (int i = 2; i < fields; i++)
            {
                r.Skip();
            }

            FinishSession(StreamEnd.FromGoodbye(reason, message));
        }

        private void ApplyMapUpsertSections(ref MsgPackReader r)
        {
            int count = r.ReadArrayHeader();
            for (int i = 0; i < count; i++)
            {
                int pair = r.ReadArrayHeader();
                if (pair < 2)
                {
                    throw new InvalidDataException("Map section must be [typeId, sectionBytes].");
                }

                uint typeId = r.ReadUInt32();
                ReadOnlySpan<byte> section = r.ReadBytesSpan();
                for (int extra = 2; extra < pair; extra++)
                {
                    r.Skip();
                }

                if (_maps.TryGetValue(typeId, out ISyncMapStore? store))
                {
                    store.ApplyUpserts(section, _onHandlerError);
                }
            }
        }

        private void ApplyMapDeleteSections(ref MsgPackReader r)
        {
            int count = r.ReadArrayHeader();
            for (int i = 0; i < count; i++)
            {
                int pair = r.ReadArrayHeader();
                if (pair < 2)
                {
                    throw new InvalidDataException("Map delete section must be [typeId, sectionBytes].");
                }

                uint typeId = r.ReadUInt32();
                ReadOnlySpan<byte> section = r.ReadBytesSpan();
                for (int extra = 2; extra < pair; extra++)
                {
                    r.Skip();
                }

                if (_maps.TryGetValue(typeId, out ISyncMapStore? store))
                {
                    store.ApplyDeletes(section, _onHandlerError);
                }
            }
        }

        private void ApplyVarSections(ref MsgPackReader r)
        {
            int count = r.ReadArrayHeader();
            for (int i = 0; i < count; i++)
            {
                int pair = r.ReadArrayHeader();
                if (pair < 2)
                {
                    throw new InvalidDataException("Var section must be [typeId, valueBytes].");
                }

                uint typeId = r.ReadUInt32();
                ReadOnlySpan<byte> valueBytes = r.ReadBytesSpan();
                for (int extra = 2; extra < pair; extra++)
                {
                    r.Skip();
                }

                if (_vars.TryGetValue(typeId, out ISyncVarStore? store))
                {
                    store.ApplyValue(valueBytes, _onHandlerError);
                }
            }
        }

        private void ApplyPlayerUpsertSections(ref MsgPackReader r)
        {
            int count = r.ReadArrayHeader();
            for (int i = 0; i < count; i++)
            {
                int pair = r.ReadArrayHeader();
                if (pair < 2)
                {
                    throw new InvalidDataException("Player section must be [typeId, valueBytes].");
                }

                uint typeId = r.ReadUInt32();
                ReadOnlySpan<byte> valueBytes = r.ReadBytesSpan();
                for (int extra = 2; extra < pair; extra++)
                {
                    r.Skip();
                }

                if (_playerVars.TryGetValue(typeId, out ISyncPlayerStore? store))
                {
                    store.ApplyValue(valueBytes, _onHandlerError);
                }
            }
        }

        private void ApplyPlayerDeletes(ref MsgPackReader r)
        {
            int count = r.ReadArrayHeader();
            for (int i = 0; i < count; i++)
            {
                uint typeId = r.ReadUInt32();
                if (_playerVars.TryGetValue(typeId, out ISyncPlayerStore? store))
                {
                    store.Delete(_onHandlerError);
                }
            }
        }

        private void DispatchMergedEvents(
            ref MsgPackReader br, int bRem,
            ref MsgPackReader tr, int tRem,
            ulong tick)
        {
            EventCursor bHead = default;
            EventCursor tHead = default;

            if (bRem > 0)
            {
                ReadNextEvent(ref br, ref bHead);
                bRem--;
            }

            if (tRem > 0)
            {
                ReadNextEvent(ref tr, ref tHead);
                tRem--;
            }

            while (bHead.HasItem || tHead.HasItem)
            {
                bool takeBroadcast = !tHead.HasItem || (bHead.HasItem && bHead.OrderIdx <= tHead.OrderIdx);
                if (takeBroadcast)
                {
                    if (_events.TryGetValue(bHead.TypeId, out IEventDispatcher? stream))
                    {
                        stream.Dispatch(bHead.Payload, tick, _onHandlerError);
                    }

                    if (bRem > 0)
                    {
                        ReadNextEvent(ref br, ref bHead);
                        bRem--;
                    }
                    else
                    {
                        bHead = default;
                    }
                }
                else
                {
                    if (_events.TryGetValue(tHead.TypeId, out IEventDispatcher? stream))
                    {
                        stream.Dispatch(tHead.Payload, tick, _onHandlerError);
                    }

                    if (tRem > 0)
                    {
                        ReadNextEvent(ref tr, ref tHead);
                        tRem--;
                    }
                    else
                    {
                        tHead = default;
                    }
                }
            }
        }

        private static void ReadNextEvent(ref MsgPackReader r, ref EventCursor dst)
        {
            int fields = r.ReadArrayHeader();
            if (fields < 3)
            {
                throw new InvalidDataException("Event tuple requires at least 3 fields, got " + fields + ".");
            }

            uint orderIdx = r.ReadUInt32();
            uint typeId = r.ReadUInt32();
            ReadOnlySpan<byte> payload = r.ReadBytesSpan();
            for (int i = 3; i < fields; i++)
            {
                r.Skip();
            }

            dst.HasItem = true;
            dst.OrderIdx = orderIdx;
            dst.TypeId = typeId;
            dst.Payload = payload;
        }

        private void ApplyReplies(ref MsgPackReader r)
        {
            int count = r.ReadArrayHeader();
            for (int i = 0; i < count; i++)
            {
                int fields = r.ReadArrayHeader();
                if (fields < 3)
                {
                    throw new InvalidDataException("Reply tuple requires at least 3 fields, got " + fields + ".");
                }

                ulong seq = r.ReadUInt64();
                ReplyCode code = (ReplyCode)r.ReadByte();
                string message = r.ReadString();
                for (int extra = 3; extra < fields; extra++)
                {
                    r.Skip();
                }

                if (_pending.TryGetValue(seq, out PendingCommand pending))
                {
                    _pending.Remove(seq);
                    Clock.Reply(pending.SentMs);
                    pending.Tcs.TrySetResult(new Result(code, message));
                }
            }
        }

        private void ClearAllStores(bool notify)
        {
            foreach (ISyncMapStore store in _maps.Values)
            {
                store.Clear(notify, _onHandlerError);
            }

            foreach (ISyncVarStore store in _vars.Values)
            {
                store.Clear();
            }

            foreach (ISyncPlayerStore store in _playerVars.Values)
            {
                store.Clear(notify, _onHandlerError);
            }
        }

        private void FinishSession(StreamEnd end)
        {
            DetachCurrentTransport(dispose: true);
            ClearInboundQueue();
            lock (_outboundBatch) { _outboundBatch.Clear(); }
            _latency?.Clear();
            Ready = false;
            LastEnd = end;

            SessionStatus nextStatus;
            switch (end.Kind)
            {
                case StreamEndKind.UpdateRequired:
                    nextStatus = SessionStatus.UpdateRequired;
                    break;
                case StreamEndKind.Superseded:
                    nextStatus = SessionStatus.Superseded;
                    break;
                case StreamEndKind.Failed:
                    nextStatus = SessionStatus.Failed;
                    break;
                default:
                    nextStatus = SessionStatus.Disconnected;
                    break;
            }

            SetStatus(nextStatus);
            FailPendingCommands(string.IsNullOrEmpty(end.Message) ? end.Kind.ToString() : end.Message);
            SafeInvoke(Ended, end);
        }

        private void SetStatus(SessionStatus status, bool deferNotify = false)
        {
            if (Status == status)
            {
                return;
            }

            Status = status;
            if (deferNotify)
            {
                lock (_inboundLock)
                {
                    _statusNotifyPending = true;
                    _statusNotifyValue = status;
                }

                return;
            }

            lock (_inboundLock)
            {
                _statusNotifyPending = false;
            }

            SafeInvoke(StatusChanged, status);
        }

        private void FlushPendingStatusNotification()
        {
            SessionStatus pendingStatus;
            lock (_inboundLock)
            {
                if (!_statusNotifyPending)
                {
                    return;
                }

                _statusNotifyPending = false;
                pendingStatus = _statusNotifyValue;
            }

            SafeInvoke(StatusChanged, pendingStatus);
        }

        private void ReportHandlerError(Exception ex)
        {
            Action<Exception>? handler = HandlerError;
            if (handler == null)
            {
                return;
            }

            try
            {
                handler(ex);
            }
            catch (Exception)
            {
                // Never allow HandlerError itself to abort Poll.
            }
        }

        private void SafeInvoke(Action? handler)
        {
            if (handler == null)
            {
                return;
            }

            try
            {
                handler();
            }
            catch (Exception ex)
            {
                ReportHandlerError(ex);
            }
        }

        private void SafeInvoke<TArg>(Action<TArg>? handler, TArg arg)
        {
            if (handler == null)
            {
                return;
            }

            try
            {
                handler(arg);
            }
            catch (Exception ex)
            {
                ReportHandlerError(ex);
            }
        }

        private void FailPendingCommands(string reason)
        {
            if (_pending.Count == 0)
            {
                return;
            }

            var toFail = new List<TaskCompletionSource<Result>>(_pending.Count);
            foreach (PendingCommand pending in _pending.Values)
            {
                toFail.Add(pending.Tcs);
            }

            _pending.Clear();
            var result = new Result(ReplyCode.Disconnected, reason);
            for (int i = 0; i < toFail.Count; i++)
            {
                toFail[i].TrySetResult(result);
            }
        }

        private void ClearInboundQueue()
        {
            lock (_inboundLock)
            {
                _inbound.Clear();
                _inboundBytes = 0;
                _inboundOverflow = false;
                _pendingEnd = null;
            }
        }

        private void DetachCurrentTransport(bool dispose)
        {
            _connGen++;
            ITransport? transport = _transport;
            Action<byte[]>? onMsg = _onTransportMessage;
            Action<StreamEnd>? onClosed = _onTransportClosed;
            bool owns = _ownsTransport;
            _transport = null;
            _onTransportMessage = null;
            _onTransportClosed = null;
            _ownsTransport = false;

            if (transport != null)
            {
                if (onMsg != null) transport.MessageReceived -= onMsg;
                if (onClosed != null) transport.Closed -= onClosed;
                if (dispose && owns)
                {
                    try { transport.Dispose(); } catch (Exception) { }
                }
            }
        }
    }
}
