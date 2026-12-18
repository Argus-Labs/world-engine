using System;
using System.Buffers;
using System.Collections.Concurrent;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Core;

namespace WorldEngine.World.Grpc
{
    /// <summary>Which RPCs of SessionService carry a session.</summary>
    public enum GrpcSessionMode
    {
        /// <summary>
        /// <c>Open</c>: one bidirectional stream. It needs HTTP/2 end to end, which means a handler
        /// that speaks it under the channel.
        /// </summary>
        Bidirectional,

        /// <summary>
        /// <c>Subscribe</c> and <c>Send</c>: a server stream for what the shard sends, and unary
        /// calls for the commands. It is the same session, for a client that cannot send on a
        /// stream it is reading: gRPC-Web, and so HTTP/1.1, carries it.
        /// </summary>
        ServerStreamAndUnary,
    }

    /// <summary>
    /// A session's stream over gRPC: <c>worldengine.world.v3.SessionService</c>, as session.proto
    /// defines it, on any <see cref="CallInvoker"/>. The messages travel as the bytes the session
    /// reads and writes; nothing is decoded into message classes on the way, so the assembly needs
    /// no protobuf runtime.
    /// </summary>
    /// <remarks>
    /// <para>
    /// The session calls <see cref="Send"/> and takes from <see cref="Inbound"/> on the thread that
    /// drives it, and neither waits: the calls run on the thread pool, and what arrives waits in
    /// the session's <see cref="InboundQueue"/> for its next <see cref="ShardSession.Poll"/>; while
    /// that queue is full the transport stops reading. A transport is one stream:
    /// when it has ended, make a new one and hand it to <see cref="ShardSession.Connect"/>, unless
    /// <see cref="ShardSession.MayReconnect"/> says not to.
    /// </para>
    /// <para>
    /// The stream ends for the transport when the call ends. A peer that vanished without saying so
    /// ends it only when the HTTP handler notices, so configure the handler's keep-alive pings.
    /// </para>
    /// </remarks>
    public sealed class GrpcTransport : ITransport, IBacklogDrain, IDisposable
    {
        private const string Service = "worldengine.world.v3.SessionService";

        // SendRequest takes at most this many commands.
        private const int MaxBatch = 256;

        // How long a refused Send waits for the stream to say why it ended before the transport
        // gives up on it.
        private static readonly TimeSpan RefusalGrace = TimeSpan.FromSeconds(2);


        private static readonly Marshaller<Raw> Bytes = Marshallers.Create<Raw>(Raw.Serialize, Raw.Deserialize);

        private static readonly Method<Raw, Raw> OpenMethod =
            new Method<Raw, Raw>(MethodType.DuplexStreaming, Service, "Open", Bytes, Bytes);

        private static readonly Method<Raw, Raw> SubscribeMethod =
            new Method<Raw, Raw>(MethodType.ServerStreaming, Service, "Subscribe", Bytes, Bytes);

        private static readonly Method<Raw, Raw> SendMethod =
            new Method<Raw, Raw>(MethodType.Unary, Service, "Send", Bytes, Bytes);

        private readonly CallInvoker _invoker;
        private Metadata? _headers;
        private readonly CancellationTokenSource _cancel = new CancellationTokenSource();
        private readonly InboundQueue _incoming = new InboundQueue();
        private readonly ConcurrentQueue<Raw> _outgoing = new ConcurrentQueue<Raw>();
        private readonly SemaphoreSlim _wake = new SemaphoreSlim(0);
        private readonly object _gate = new object();

        // What follows is the sending task's alone.
        private readonly WireWriter _batch = new WireWriter();
        private IClientStreamWriter<Raw>? _requests;
        private Task? _receiving;
        private bool _started;

        private byte[] _token = Array.Empty<byte>();
        private StreamEnd _end;
        private Status _endStatus;
        private bool _ended;

        // The shard's goodbye, once it has arrived: written by the receiving task, under _gate.
        private Goodbye? _goodbye;
        private bool _saidGoodbye;
        private int _draining;

        /// <summary>
        /// Makes a transport for one stream. Nothing is sent until the session's hello, which
        /// <see cref="ShardSession.Connect"/> writes.
        /// </summary>
        /// <param name="invoker">Where the calls go: <c>channel.CreateCallInvoker()</c>.</param>
        /// <param name="mode">Which RPCs carry the session.</param>
        /// <param name="headers">
        /// The caller's credentials, sent with every call. Use <see cref="SessionHeaders.Bearer"/>
        /// or <see cref="SessionHeaders.DevPlayer"/> for the built-in providers.
        /// </param>
        public GrpcTransport(CallInvoker invoker, GrpcSessionMode mode = GrpcSessionMode.Bidirectional, Metadata? headers = null)
        {
            _invoker = invoker ?? throw new ArgumentNullException(nameof(invoker));
            _headers = headers;
            Mode = mode;

            // Off the caller's context: under Unity it is the main thread's, and the session's
            // stream must not wait for a frame of the game to get a message onto the wire.
            Task.Run(SendLoop);
        }

        /// <summary>Makes a transport for one stream on a channel.</summary>
        public GrpcTransport(ChannelBase channel, GrpcSessionMode mode = GrpcSessionMode.Bidirectional, Metadata? headers = null)
            : this((channel ?? throw new ArgumentNullException(nameof(channel))).CreateCallInvoker(), mode, headers)
        {
        }

        public GrpcSessionMode Mode { get; }

        public InboundQueue Inbound => _incoming;

        /// <summary>
        /// How long the stream may go on after the shard's goodbye before the transport ends it
        /// itself. A shard ends it as soon as the transport has closed its sending half, or a few
        /// seconds after the goodbye when that half stays open: this is for one that does neither.
        /// The session does not wait for it: it ends at the goodbye.
        /// </summary>
        public TimeSpan GoodbyeGrace { get; set; } = TimeSpan.FromSeconds(15);

        public bool IsClosed => Volatile.Read(ref _ended) && _incoming.IsEmpty;

        public StreamEnd End
        {
            get
            {
                if (!IsClosed)
                {
                    return StreamEnd.None;
                }

                lock (_gate)
                {
                    return _end;
                }
            }
        }

        /// <summary>
        /// The gRPC status the stream ended with. <see cref="End"/> is what a client acts on; this
        /// is what it shows or logs. After a stream the shard refused
        /// (<see cref="StreamEnd.Failed"/>) the status code says which refusal it was, for a game
        /// that asks for a new token after <see cref="StatusCode.Unauthenticated"/>, and
        /// <see cref="Status.Detail"/> is the reason the shard gave. It is the default status until
        /// the stream has ended.
        /// </summary>
        public Status EndStatus
        {
            get
            {
                lock (_gate)
                {
                    return _endStatus;
                }
            }
        }

        /// <summary>
        /// The shard's goodbye, once it has arrived: why the shard ended the session. When it is
        /// set, <see cref="End"/> is what it means once the stream has ended for the transport
        /// (<see cref="IsClosed"/>; until then End is <see cref="StreamEnd.None"/>, and the call
        /// can end after the session has read the goodbye), whatever the call ended with, and
        /// <see cref="EndStatus"/> is still that status, for a log.
        /// </summary>
        /// <remarks>
        /// <para>
        /// The transport keeps a goodbye as soon as it reads it, and acts on it once the session's
        /// queue has taken it, before the session polls: it sends nothing more, drops what waits to
        /// be sent, and on <c>Open</c> closes its half of the stream, after the message it may be
        /// writing. The shard ends the stream when that half is closed, so the end has nothing in
        /// it to reset.
        /// </para>
        /// <para>
        /// While the queue is full the transport holds the message it read until Poll makes room,
        /// a goodbye too, and goes on sending meanwhile. A session that falls behind instead drops
        /// that message: a goodbye it drops is still here and in <see cref="End"/>, and never
        /// reaches the session, whose <see cref="ShardSession.LastGoodbye"/> stays null. The
        /// session ends as <see cref="StreamEnd.Unavailable"/> then, as any session that fell
        /// behind, unless the goodbye said a newer session replaced it: a replaced session ends as
        /// <see cref="StreamEnd.Superseded"/> all the same, and does not come back by itself.
        /// </para>
        /// </remarks>
        public Goodbye? Goodbye
        {
            get
            {
                lock (_gate)
                {
                    return _goodbye;
                }
            }
        }

        public void Send(ReadOnlySpan<byte> message)
        {
            if (Volatile.Read(ref _ended) || Volatile.Read(ref _saidGoodbye) || Volatile.Read(ref _draining) != 0)
            {
                return;
            }

            _outgoing.Enqueue(Raw.CopyOf(message));
            _wake.Release();
        }

        /// <summary>Ends the stream. What has arrived can still be received.</summary>
        public void Close() => Finish(StreamEnd.Closed, new Status(StatusCode.Cancelled, "the client closed the stream"));

        public void Dispose() => Close();

        void IBacklogDrain.DrainAfterOverflow() => DrainAfterOverflow();

        private void DrainAfterOverflow()
        {
            if (Goodbye.HasValue)
            {
                Close();
            }
            else if (Interlocked.Exchange(ref _draining, 1) == 0 && !Volatile.Read(ref _ended))
            {
                // Give buffered frames a chance to yield a replacement notice. A live stream
                // may never send one. Cancellation also releases a blocked MoveNext.
                _cancel.CancelAfter(TimeSpan.FromMilliseconds(250));
            }
        }

        internal void UpdateHeaders(Metadata headers) => Volatile.Write(ref _headers, headers);

        private CallOptions Options => new CallOptions(Volatile.Read(ref _headers), cancellationToken: _cancel.Token);

        /// <summary>
        /// Records why the stream ended, the first time, and stops both tasks. After a goodbye the
        /// goodbye says why, whoever ends the stream and however.
        /// </summary>
        private void Finish(StreamEnd end, Status status)
        {
            lock (_gate)
            {
                if (_end == StreamEnd.None)
                {
                    _end = _goodbye?.End ?? end;
                    _endStatus = status;
                }
            }

            Volatile.Write(ref _ended, true);

            try
            {
                _cancel.Cancel();
            }
            catch (AggregateException)
            {
                // A call that fails to dispose has nothing more to tell.
            }
        }

        private async Task SendLoop()
        {
            try
            {
                while (true)
                {
                    await _wake.WaitAsync(_cancel.Token).ConfigureAwait(false);

                    while (!Volatile.Read(ref _ended) && !_cancel.IsCancellationRequested
                        && Volatile.Read(ref _draining) == 0 && !Volatile.Read(ref _saidGoodbye)
                        && _outgoing.TryDequeue(out Raw? message))
                    {
                        if (!_started)
                        {
                            _started = true;
                            await StartAsync(message).ConfigureAwait(false);
                        }
                        else if (Mode == GrpcSessionMode.Bidirectional)
                        {
                            await _requests!.WriteAsync(message).ConfigureAwait(false);
                            message.Return();
                        }
                        else
                        {
                            await SendCommandsAsync(message).ConfigureAwait(false);
                        }
                    }

                    if (Volatile.Read(ref _saidGoodbye))
                    {
                        await AnswerGoodbyeAsync().ConfigureAwait(false);
                        return;
                    }
                }
            }
            catch (OperationCanceledException)
            {
                // The stream has ended, and whoever ended it said why.
            }
            catch (Exception e) when (e is RpcException || e is InvalidOperationException || e is System.IO.IOException)
            {
                // A write on a call that is over. The receiving task ends with the call's status;
                // when there is none yet, the stream never started.
                if (_receiving == null)
                {
                    Finish(StreamEnd.Closed, new Status(StatusCode.Unknown, e.Message));
                }
            }
        }

        /// <summary>
        /// Does what a client does once the shard has said goodbye, on the sending task, which is
        /// the one that writes: what waits to be sent is dropped, and the request half of an
        /// <c>Open</c> stream is closed. It is closed after the message being written, never inside
        /// one, and the call is left to end by itself: disposing it now would reset the stream.
        /// </summary>
        private async Task AnswerGoodbyeAsync()
        {
            while (_outgoing.TryDequeue(out Raw? dropped))
            {
                dropped.Return();
            }

            if (Mode != GrpcSessionMode.Bidirectional || _requests == null)
            {
                return;
            }

            try
            {
                await _requests.CompleteAsync().ConfigureAwait(false);
            }
            catch (Exception e) when (e is RpcException || e is InvalidOperationException || e is System.IO.IOException)
            {
                // The call ended first: the receiving task has its status.
            }
        }

        /// <summary>Starts the call with the session's first message, its hello.</summary>
        private async Task StartAsync(Raw hello)
        {
            if (Mode == GrpcSessionMode.Bidirectional)
            {
                AsyncDuplexStreamingCall<Raw, Raw> call = _invoker.AsyncDuplexStreamingCall(OpenMethod, null, Options);
                _cancel.Token.Register(call.Dispose);
                _requests = call.RequestStream;
                _receiving = Task.Run(() => ReceiveLoop(call.ResponseStream));
                await _requests.WriteAsync(hello).ConfigureAwait(false);
                return;
            }

            // SubscribeRequest holds the hello under field 1, as ClientMessage does: the session's
            // first message is the request as it stands.
            AsyncServerStreamingCall<Raw> stream = _invoker.AsyncServerStreamingCall(SubscribeMethod, null, Options, hello);
            _cancel.Token.Register(stream.Dispose);
            _receiving = Task.Run(() => ReceiveLoop(stream.ResponseStream));
        }

        /// <summary>
        /// Sends the command the message holds, and the ones queued behind it, in one SendRequest:
        /// one call at a time, so that the shard takes the commands in the session's order.
        /// </summary>
        private async Task SendCommandsAsync(Raw first)
        {
            Raw? request = Batch(first);
            if (request == null)
            {
                return;
            }

            try
            {
                await _invoker.AsyncUnaryCall(SendMethod, null, Options, request).ResponseAsync.ConfigureAwait(false);
            }
            catch (Exception) when (_cancel.IsCancellationRequested)
            {
                // Local shutdown already owns the end, including backlog-drain cancellation.
            }
            catch (RpcException e)
            {
                // Send and Subscribe are independent calls: even Cancelled need not mean that
                // Subscribe ended. A failed Send must end this transport so the session retries.
                await SendRefusedAsync(e.Status).ConfigureAwait(false);
            }
            catch (Exception e) when (e is InvalidOperationException || e is System.IO.IOException || e is OperationCanceledException)
            {
                await SendRefusedAsync(new Status(StatusCode.Unknown, e.Message)).ConfigureAwait(false);
            }
            finally
            {
                request.Return();
            }
        }

        /// <summary>
        /// Writes a SendRequest with the command the message holds and the ones queued behind it, or
        /// returns null when they hold none.
        /// </summary>
        private Raw? Batch(Raw first)
        {
            _batch.Reset();

            int count = 0;
            for (Raw? message = first; message != null; message = count < MaxBatch && _outgoing.TryDequeue(out Raw? more) ? more : null)
            {
                // ClientMessage.command is field 2; SendRequest.commands is field 1.
                var reader = new WireReader(message.Memory.Span);
                while (reader.Next())
                {
                    if (reader.Field == 2)
                    {
                        _batch.PutBytes(1, reader.ReadSpan());
                        count++;
                    }
                    else
                    {
                        reader.Skip();
                    }
                }

                message.Return();
            }

            if (count == 0)
            {
                return null;
            }

            // The session of this identity the commands are numbered for: a shard that holds
            // another's refuses them.
            _batch.AppendBytes(2, Volatile.Read(ref _token));

            return Raw.CopyOf(_batch.Written);
        }

        /// <summary>
        /// The shard did not take the commands. They are still the session's, to send again on its
        /// next stream; this stream is of no more use to it.
        /// </summary>
        private async Task SendRefusedAsync(Status status)
        {
            switch (status.StatusCode)
            {
                case StatusCode.FailedPrecondition:
                case StatusCode.Aborted:
                case StatusCode.ResourceExhausted:
                case StatusCode.Unavailable:
                    if (_receiving == null)
                    {
                        break;
                    }

                    // The session is over, or there is none of ours: the stream is ending or has
                    // ended, and its goodbye and its status say why (a replaced session ends
                    // "aborted"). They are waited for, so that the session reads the goodbye that
                    // is on its way. A Send that fails "failed precondition" says nothing itself.
                    try
                    {
                        await Task.WhenAny(_receiving, Task.Delay(RefusalGrace, _cancel.Token)).ConfigureAwait(false);
                    }
                    catch (OperationCanceledException)
                    {
                    }

                    Finish(status.StatusCode == StatusCode.FailedPrecondition ? StreamEnd.Closed : Map(status.StatusCode), status);
                    return;
            }

            Finish(Map(status.StatusCode), status);
        }

        private async Task ReceiveLoop(IAsyncStreamReader<Raw> stream)
        {
            StreamEnd end = StreamEnd.Closed;
            Status status = Status.DefaultSuccess;

            try
            {
                while (await stream.MoveNext(_cancel.Token).ConfigureAwait(false))
                {
                    Raw message = stream.Current;
                    if (Volatile.Read(ref _saidGoodbye))
                    {
                        // The goodbye is the last message: a shard sends nothing after it.
                        message.Return();
                        continue;
                    }

                    if (Mode == GrpcSessionMode.ServerStreamAndUnary)
                    {
                        NoteToken(message.Memory.Span);
                    }

                    // A goodbye is kept before it is queued: if the session falls behind and
                    // drops it, it still says why the stream ended (End).
                    bool goodbye = NoteGoodbye(message.Memory.Span);
                    Task<bool>? added = Volatile.Read(ref _draining) == 0 ? _incoming.Add(message.Memory.Span) : null;
                    message.Return();
                    if (added == null || !await added.ConfigureAwait(false))
                    {
                        if (!goodbye && _incoming.Overflowed && !_cancel.IsCancellationRequested)
                        {
                            DrainAfterOverflow();
                            continue;
                        }

                        status = new Status(StatusCode.Cancelled, "the client fell behind the stream");
                        break;
                    }

                    if (goodbye)
                    {
                        // The session has the goodbye in its queue. The sending task answers it,
                        // between two messages.
                        Volatile.Write(ref _saidGoodbye, true);
                        _wake.Release();
                        _ = EndAfterGoodbyeAsync();
                    }
                }
            }
            catch (RpcException e)
            {
                status = e.Status;
                end = Map(e.StatusCode);
            }
            catch (OperationCanceledException)
            {
                status = new Status(StatusCode.Cancelled, "the stream was cancelled");
            }
            catch (Exception e) when (e is InvalidOperationException || e is System.IO.IOException)
            {
                status = new Status(StatusCode.Unknown, e.Message);
            }

            Finish(end, status);
        }

        /// <summary>
        /// Keeps the shard's goodbye, when the message is one, and reports whether it was. From then
        /// on the goodbye is why the stream ended.
        /// </summary>
        private bool NoteGoodbye(ReadOnlySpan<byte> message)
        {
            if (!World.Goodbye.TryRead(message, out Goodbye goodbye))
            {
                return false;
            }

            lock (_gate)
            {
                _goodbye = goodbye;
            }

            return true;
        }

        /// <summary>
        /// Ends the stream after the goodbye if the shard does not: a shard ends it when the
        /// sending half closes, or a few seconds after its goodbye when that half stays open.
        /// </summary>
        private async Task EndAfterGoodbyeAsync()
        {
            try
            {
                await Task.Delay(GoodbyeGrace, _cancel.Token).ConfigureAwait(false);
            }
            catch (OperationCanceledException)
            {
                return;
            }

            Finish(StreamEnd.Closed, new Status(StatusCode.Cancelled, "the shard said goodbye and did not end the stream"));
        }

        /// <summary>
        /// Keeps the reconnect token of the shard's hello, which SendRequest names. A message that
        /// does not parse is the session's to refuse.
        /// </summary>
        private void NoteToken(ReadOnlySpan<byte> message)
        {
            if (message.Length == 0 || message[0] != 0x0a)
            {
                return;
            }

            try
            {
                var outer = new WireReader(message);
                while (outer.Next())
                {
                    if (outer.Field != 1)
                    {
                        outer.Skip();
                        continue;
                    }

                    byte[] token = Array.Empty<byte>();
                    WireReader hello = outer.ReadMessage();
                    while (hello.Next())
                    {
                        if (hello.Field == 8)
                        {
                            token = hello.ReadSpan().ToArray();
                        }
                        else
                        {
                            hello.Skip();
                        }
                    }

                    Volatile.Write(ref _token, token);
                }
            }
            catch (WireException)
            {
            }
        }

        /// <summary>What the status a call ended with means for the session.</summary>
        private static StreamEnd Map(StatusCode code)
        {
            switch (code)
            {
                case StatusCode.Aborted:
                    return StreamEnd.Superseded;
                case StatusCode.Unavailable:
                    return StreamEnd.Unavailable;
                case StatusCode.Unauthenticated:
                case StatusCode.PermissionDenied:
                case StatusCode.ResourceExhausted:
                case StatusCode.InvalidArgument:
                case StatusCode.FailedPrecondition:
                case StatusCode.NotFound:
                case StatusCode.Unimplemented:
                    return StreamEnd.Failed;
                default:
                    // A deadline, a cancellation, a connection that broke: nothing a new stream may
                    // not cure.
                    return StreamEnd.Closed;
            }
        }

        /// <summary>
        /// One message as its bytes, in an array of the shared pool. It is a class, not a struct, so
        /// that an ahead-of-time compiler (IL2CPP) shares one instantiation of gRPC's generic call
        /// types for it instead of needing one per value type.
        /// </summary>
        private sealed class Raw
        {
            private byte[]? _array;
            private int _length;

            public ReadOnlyMemory<byte> Memory => new ReadOnlyMemory<byte>(_array, 0, _length);

            public static Raw CopyOf(ReadOnlySpan<byte> bytes)
            {
                byte[] array = ArrayPool<byte>.Shared.Rent(bytes.Length);
                bytes.CopyTo(array);
                return new Raw { _array = array, _length = bytes.Length };
            }

            /// <summary>Gives the array back. The message must not be read after.</summary>
            public void Return()
            {
                byte[]? array = Interlocked.Exchange(ref _array, null);
                if (array != null)
                {
                    ArrayPool<byte>.Shared.Return(array);
                }
            }

            public static void Serialize(Raw message, SerializationContext context)
            {
                context.SetPayloadLength(message._length);
                IBufferWriter<byte> writer = context.GetBufferWriter();
                writer.Write(message.Memory.Span);
                context.Complete();
            }

            public static Raw Deserialize(DeserializationContext context)
            {
                int length = context.PayloadLength;
                byte[] array = ArrayPool<byte>.Shared.Rent(length);
                context.PayloadAsReadOnlySequence().CopyTo(array);
                return new Raw { _array = array, _length = length };
            }
        }
    }
}
