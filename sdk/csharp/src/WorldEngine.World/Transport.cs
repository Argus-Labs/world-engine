using System;
using System.IO;
using System.IO.Compression;
using System.Net.WebSockets;
using System.Threading;
using System.Threading.Tasks;

namespace WorldEngine.World
{
    /// <summary>
    /// RFC 6455 and Slim v4 application WebSocket close codes (4001–4008) mapped 1-to-1 with <see cref="StreamEndKind"/>.
    /// </summary>
    public static class WebSocketCloseCodes
    {
        public const int Normal = 1000;
        public const int GoingAway = 1001;
        public const int Abnormal = 1006;

        /// <summary>Goodbye(REPLACED) -> Superseded (terminal).</summary>
        public const int Replaced = 4001;

        /// <summary>Goodbye(FLOODED) -> Failed (terminal).</summary>
        public const int Flooded = 4002;

        /// <summary>Hello(UNAUTHORIZED) -> Unauthorized (refresh token and retry).</summary>
        public const int Unauthorized = 4003;

        /// <summary>Hello(UPDATE_REQUIRED) -> UpdateRequired (terminal; never retry).</summary>
        public const int UpdateRequired = 4004;

        /// <summary>Goodbye(LAGGED) -> Unavailable (auto-reconnect).</summary>
        public const int Lagged = 4005;

        /// <summary>Goodbye(STOPPING) -> Unavailable (auto-reconnect).</summary>
        public const int Stopping = 4006;

        /// <summary>Hello(SERVER_OLDER) -> Unavailable (retry).</summary>
        public const int ServerOlder = 4007;

        /// <summary>Hello(REJECTED) -> Failed (terminal).</summary>
        public const int Rejected = 4008;
    }

    /// <summary>ServerHello status code on the Slim v4 wire.</summary>
    public enum HelloStatus : byte
    {
        Ok = 1,
        UpdateRequired = 2,
        Unauthorized = 3,
        Rejected = 4,
        ServerOlder = 5,
    }

    /// <summary>Goodbye reason code on the Slim v4 wire.</summary>
    public enum GoodbyeReason : byte
    {
        Replaced = 1,
        Flooded = 2,
        Lagged = 3,
        Stopping = 4,
    }

    /// <summary>Classifies why a session stream ended for client recovery logic.</summary>
    public enum StreamEndKind : byte
    {
        /// <summary>Unexpected socket/network close (1006/EOF) or normal client close. Auto-reconnect allowed.</summary>
        Closed = 0,

        /// <summary>Transient server end (Lagged 4005, Stopping 4006/1001, ServerOlder 4007). Auto-reconnect allowed.</summary>
        Unavailable = 1,

        /// <summary>Invalid or expired credentials (4003). Refresh token before retrying.</summary>
        Unauthorized = 2,

        /// <summary>Client schema is incompatible with the server (4004). Terminal; never retry.</summary>
        UpdateRequired = 3,

        /// <summary>A newer session of the same identity replaced this one (4001). Terminal; do not auto-reconnect.</summary>
        Superseded = 4,

        /// <summary>Permanent protocol or policy refusal (Flooded 4002, Rejected 4008, or malformed frame). Terminal.</summary>
        Failed = 5,
    }

    /// <summary>Structured session end carrying kind, WebSocket close code, and message.</summary>
    public readonly struct StreamEnd
    {
        public StreamEnd(StreamEndKind kind, int closeCode = 0, string? message = null)
        {
            Kind = kind;
            CloseCode = closeCode;
            Message = message ?? string.Empty;
        }

        public StreamEndKind Kind { get; }
        public int CloseCode { get; }
        public string Message { get; }

        /// <summary>True for UpdateRequired, Superseded, and Failed; callers must not auto-reconnect.</summary>
        public bool IsTerminal =>
            Kind == StreamEndKind.UpdateRequired ||
            Kind == StreamEndKind.Superseded ||
            Kind == StreamEndKind.Failed;

        /// <summary>True for Closed and Unavailable; callers may auto-reconnect with the same credentials.</summary>
        public bool MayReconnect =>
            Kind == StreamEndKind.Closed ||
            Kind == StreamEndKind.Unavailable;

        public static StreamEndKind FromCloseCode(int code)
        {
            switch (code)
            {
                case WebSocketCloseCodes.Replaced:
                    return StreamEndKind.Superseded;
                case WebSocketCloseCodes.Flooded:
                case WebSocketCloseCodes.Rejected:
                    return StreamEndKind.Failed;
                case WebSocketCloseCodes.Unauthorized:
                    return StreamEndKind.Unauthorized;
                case WebSocketCloseCodes.UpdateRequired:
                    return StreamEndKind.UpdateRequired;
                case WebSocketCloseCodes.Lagged:
                case WebSocketCloseCodes.Stopping:
                case WebSocketCloseCodes.ServerOlder:
                case WebSocketCloseCodes.GoingAway:
                    return StreamEndKind.Unavailable;
                default:
                    return StreamEndKind.Closed;
            }
        }

        public static StreamEnd FromClose(int code, string? message = null)
            => new StreamEnd(FromCloseCode(code), code, message);

        public static StreamEnd FromHelloStatus(HelloStatus status, string? message = null)
        {
            switch (status)
            {
                case HelloStatus.UpdateRequired:
                    return new StreamEnd(StreamEndKind.UpdateRequired, WebSocketCloseCodes.UpdateRequired, message);
                case HelloStatus.Unauthorized:
                    return new StreamEnd(StreamEndKind.Unauthorized, WebSocketCloseCodes.Unauthorized, message);
                case HelloStatus.ServerOlder:
                    return new StreamEnd(StreamEndKind.Unavailable, WebSocketCloseCodes.ServerOlder, message);
                case HelloStatus.Rejected:
                default:
                    return new StreamEnd(StreamEndKind.Failed, WebSocketCloseCodes.Rejected, message);
            }
        }

        public static StreamEnd FromGoodbye(GoodbyeReason reason, string? message = null)
        {
            switch (reason)
            {
                case GoodbyeReason.Replaced:
                    return new StreamEnd(StreamEndKind.Superseded, WebSocketCloseCodes.Replaced, message);
                case GoodbyeReason.Flooded:
                    return new StreamEnd(StreamEndKind.Failed, WebSocketCloseCodes.Flooded, message);
                case GoodbyeReason.Lagged:
                    return new StreamEnd(StreamEndKind.Unavailable, WebSocketCloseCodes.Lagged, message);
                case GoodbyeReason.Stopping:
                    return new StreamEnd(StreamEndKind.Unavailable, WebSocketCloseCodes.Stopping, message);
                default:
                    return new StreamEnd(StreamEndKind.Failed, 0, message);
            }
        }

        public override string ToString()
            => string.IsNullOrEmpty(Message)
                ? Kind + " (" + CloseCode + ")"
                : Kind + " (" + CloseCode + "): " + Message;
    }

    /// <summary>
    /// Binary message transport for <see cref="ShardSession"/>.
    /// Implementations deliver whole binary frames through <see cref="MessageReceived"/> and signal
    /// termination through <see cref="Closed"/>. Callbacks may fire from background I/O threads;
    /// <see cref="ShardSession"/> queues them for main-thread <see cref="ShardSession.Poll"/>.
    /// </summary>
    public interface ITransport : IDisposable
    {
        event Action<byte[]>? MessageReceived;
        event Action<StreamEnd>? Closed;

        Task ConnectAsync(Uri uri, CancellationToken ct = default);
        Task SendAsync(ReadOnlyMemory<byte> payload, CancellationToken ct = default);
        Task CloseAsync(int code = WebSocketCloseCodes.Normal, string reason = "", CancellationToken ct = default);
    }

    /// <summary>
    /// Raw RFC 1951 DEFLATE helper matching Go's <c>compress/flate</c> for <c>CompressedBaseline</c> (frame kind 5).
    /// </summary>
    internal static class DeflateCodec
    {
        public const int MaxDecompressedBaseline = 64 * 1024 * 1024;

        public static byte[] CompressRaw(ReadOnlySpan<byte> source)
        {
            using var output = new MemoryStream();
            using (var deflate = new DeflateStream(output, CompressionLevel.Fastest, leaveOpen: true))
            {
                if (source.Length > 0)
                {
                    byte[] copy = source.ToArray();
                    deflate.Write(copy, 0, copy.Length);
                }
            }

            return output.ToArray();
        }

        public static byte[] DecompressRaw(ReadOnlySpan<byte> compressed, int maxBytes = MaxDecompressedBaseline)
        {
            if (maxBytes <= 0)
            {
                maxBytes = MaxDecompressedBaseline;
            }

            using var input = new MemoryStream(compressed.ToArray(), writable: false);
            using var deflate = new DeflateStream(input, CompressionMode.Decompress, leaveOpen: true);
            using var output = new MemoryStream();

            var chunk = new byte[8192];
            long total = 0;
            while (true)
            {
                int read = deflate.Read(chunk, 0, chunk.Length);
                if (read == 0)
                {
                    break;
                }

                total += read;
                if (total > maxBytes)
                {
                    throw new InvalidDataException("Decompressed baseline exceeds maximum limit of " + maxBytes + " bytes.");
                }

                output.Write(chunk, 0, read);
            }

            return output.ToArray();
        }
    }

    /// <summary>
    /// Pure-BCL WebSocket transport backed by <see cref="ClientWebSocket"/>.
    /// Supports fragmented binary frames and maps RFC 6455 close codes 4001–4008, 1001, and 1006
    /// directly to <see cref="StreamEnd"/>.
    /// </summary>
    public sealed class WebSocketTransport : ITransport
    {
        public const int DefaultMaxMessageBytes = DeflateCodec.MaxDecompressedBaseline;

        private readonly ClientWebSocket _ws = new ClientWebSocket();
        private readonly SemaphoreSlim _sendLock = new SemaphoreSlim(1, 1);
        private readonly CancellationTokenSource _cts = new CancellationTokenSource();
        private readonly int _maxMessageBytes;

        private Task? _receiveTask;
        private int _closedRaised;
        private int _disposed;

        public WebSocketTransport(int maxMessageBytes = DefaultMaxMessageBytes)
        {
            if (maxMessageBytes <= 0)
            {
                throw new ArgumentOutOfRangeException(nameof(maxMessageBytes));
            }

            _maxMessageBytes = maxMessageBytes;
        }

        public event Action<byte[]>? MessageReceived;
        public event Action<StreamEnd>? Closed;

        public async Task ConnectAsync(Uri uri, CancellationToken ct = default)
        {
            if (uri == null)
            {
                throw new ArgumentNullException(nameof(uri));
            }

            if (Volatile.Read(ref _disposed) != 0)
            {
                throw new ObjectDisposedException(nameof(WebSocketTransport));
            }

            await _ws.ConnectAsync(uri, ct).ConfigureAwait(false);
            _receiveTask = Task.Run(() => ReceiveLoopAsync(_cts.Token));
        }

        public async Task SendAsync(ReadOnlyMemory<byte> payload, CancellationToken ct = default)
        {
            if (Volatile.Read(ref _disposed) != 0)
            {
                throw new ObjectDisposedException(nameof(WebSocketTransport));
            }

            using var linked = CancellationTokenSource.CreateLinkedTokenSource(ct, _cts.Token);
            await _sendLock.WaitAsync(linked.Token).ConfigureAwait(false);
            try
            {
                if (_ws.State != WebSocketState.Open)
                {
                    throw new IOException("WebSocket is not open.");
                }

                await _ws.SendAsync(payload, WebSocketMessageType.Binary, endOfMessage: true, linked.Token).ConfigureAwait(false);
            }
            finally
            {
                _sendLock.Release();
            }
        }

        public async Task CloseAsync(int code = WebSocketCloseCodes.Normal, string reason = "", CancellationToken ct = default)
        {
            if (Volatile.Read(ref _disposed) != 0)
            {
                return;
            }

            try
            {
                if (_ws.State == WebSocketState.Open || _ws.State == WebSocketState.CloseReceived)
                {
                    await _sendLock.WaitAsync(ct).ConfigureAwait(false);
                    try
                    {
                        if (_ws.State == WebSocketState.Open || _ws.State == WebSocketState.CloseReceived)
                        {
                            await _ws.CloseOutputAsync((WebSocketCloseStatus)code, reason ?? string.Empty, ct).ConfigureAwait(false);
                        }
                    }
                    finally
                    {
                        _sendLock.Release();
                    }
                }
            }
            catch (Exception)
            {
                // Socket may already be closed or aborted.
            }

            CancelLoop();
            RaiseClosed(StreamEnd.FromClose(code, reason));
        }

        public void Dispose()
        {
            if (Interlocked.Exchange(ref _disposed, 1) != 0)
            {
                return;
            }

            CancelLoop();
            try { _ws.Dispose(); } catch (Exception) { }
            try { _cts.Dispose(); } catch (Exception) { }
            try { _sendLock.Dispose(); } catch (Exception) { }
        }

        private void CancelLoop()
        {
            try
            {
                if (!_cts.IsCancellationRequested)
                {
                    _cts.Cancel();
                }
            }
            catch (ObjectDisposedException)
            {
            }
        }

        private async Task ReceiveLoopAsync(CancellationToken ct)
        {
            var chunk = new byte[8192];
            MemoryStream? fragment = null;

            try
            {
                while (!ct.IsCancellationRequested && _ws.State == WebSocketState.Open)
                {
                    ValueWebSocketReceiveResult result = await _ws.ReceiveAsync(new Memory<byte>(chunk), ct).ConfigureAwait(false);

                    if (result.MessageType == WebSocketMessageType.Close)
                    {
                        int code = _ws.CloseStatus.HasValue
                            ? (int)_ws.CloseStatus.Value
                            : WebSocketCloseCodes.Abnormal;
                        string desc = _ws.CloseStatusDescription ?? string.Empty;

                        try
                        {
                            if (_ws.State == WebSocketState.CloseReceived)
                            {
                                await _ws.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, string.Empty, CancellationToken.None).ConfigureAwait(false);
                            }
                        }
                        catch (Exception)
                        {
                        }

                        RaiseClosed(StreamEnd.FromClose(code, desc));
                        return;
                    }

                    if (result.MessageType != WebSocketMessageType.Binary)
                    {
                        if (result.EndOfMessage)
                        {
                            fragment?.SetLength(0);
                        }

                        continue;
                    }

                    if (result.EndOfMessage && (fragment == null || fragment.Length == 0))
                    {
                        if (result.Count > _maxMessageBytes)
                        {
                            RaiseClosed(new StreamEnd(StreamEndKind.Failed, WebSocketCloseCodes.Flooded, "inbound message exceeds size limit"));
                            return;
                        }

                        byte[] payload = result.Count == 0 ? Array.Empty<byte>() : new byte[result.Count];
                        if (result.Count > 0)
                        {
                            Buffer.BlockCopy(chunk, 0, payload, 0, result.Count);
                        }

                        MessageReceived?.Invoke(payload);
                    }
                    else
                    {
                        fragment ??= new MemoryStream(Math.Max(8192, result.Count * 2));
                        if (fragment.Length + result.Count > _maxMessageBytes)
                        {
                            RaiseClosed(new StreamEnd(StreamEndKind.Failed, WebSocketCloseCodes.Flooded, "inbound message exceeds size limit"));
                            return;
                        }

                        if (result.Count > 0)
                        {
                            fragment.Write(chunk, 0, result.Count);
                        }

                        if (result.EndOfMessage)
                        {
                            byte[] payload = fragment.ToArray();
                            fragment.SetLength(0);
                            MessageReceived?.Invoke(payload);
                        }
                    }
                }
            }
            catch (OperationCanceledException)
            {
            }
            catch (Exception ex)
            {
                int code = _ws.CloseStatus.HasValue
                    ? (int)_ws.CloseStatus.Value
                    : WebSocketCloseCodes.Abnormal;
                string desc = !string.IsNullOrEmpty(_ws.CloseStatusDescription)
                    ? _ws.CloseStatusDescription!
                    : ex.Message;
                RaiseClosed(StreamEnd.FromClose(code, desc));
                return;
            }
            finally
            {
                fragment?.Dispose();
            }

            int finalCode = _ws.CloseStatus.HasValue
                ? (int)_ws.CloseStatus.Value
                : WebSocketCloseCodes.Abnormal;
            RaiseClosed(StreamEnd.FromClose(finalCode, _ws.CloseStatusDescription));
        }

        private void RaiseClosed(StreamEnd end)
        {
            if (Interlocked.Exchange(ref _closedRaised, 1) == 0)
            {
                Closed?.Invoke(end);
            }
        }
    }
}
