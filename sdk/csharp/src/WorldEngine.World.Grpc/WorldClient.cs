using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Net.Http;
using System.Threading;
using System.Threading.Tasks;
using Grpc.Core;
using Grpc.Net.Client;

namespace WorldEngine.World.Grpc
{
    /// <summary>
    /// One signed-in account and a session per generated shard. Drive from one thread.
    /// Call Poll each frame, including while connecting. Channel factories return a
    /// new owned channel on each attempt and can select a region or pool instance.
    /// </summary>
    public sealed class WorldClient : IDisposable
    {
        private readonly WorldAuth _auth;
        private readonly Func<string, GrpcChannel> _channel;
        private readonly GrpcSessionMode _mode;
        private readonly List<Connection> _connections = new List<Connection>();
        private readonly Stopwatch _clock = Stopwatch.StartNew();
        private CancellationTokenSource _lifetime = new CancellationTokenSource();
        private Task<Grant>? _refresh;
        private Grant? _grant;
        private DateTimeOffset _retryRefresh;
        private bool _signingIn;
        private bool _disposed;
        private bool _polling;

        public WorldClient(WorldAuth auth, Func<string, GrpcChannel> channel,
            GrpcSessionMode mode = GrpcSessionMode.Bidirectional)
        {
            _auth = auth ?? throw new ArgumentNullException(nameof(auth));
            _channel = channel ?? throw new ArgumentNullException(nameof(channel));
            _mode = mode;
        }

        public WorldClient(WorldAuth auth, string address)
            : this(auth, _ => GrpcChannel.ForAddress(address, new GrpcChannelOptions { MaxReceiveMessageSize = null })) { }

        public WorldAccount? Account => _grant?.Account;
        /// <summary>Override the baseline and reply timeout of newly created sessions. Zero disables it.</summary>
        public TimeSpan? RequestTimeout { get; set; }
        /// <summary>Bindings currently managed by this client, including reconnecting sessions.</summary>
        public IEnumerable<IWorldShard> Shards
        {
            get
            {
                foreach (var connection in _connections) yield return connection.Shard;
            }
        }

        public event Action<string, SessionStatus>? StatusChanged;
        /// <summary>A terminal error after connection. Initial failures also fault ConnectAsync.</summary>
        public event Action<string, Exception>? ConnectionFailed;

        public async Task<WorldAccount> SignInAsync(CancellationToken ct = default)
        {
            CheckOpen();
            ct.ThrowIfCancellationRequested();
            if (_grant != null) return _grant.Account;
            if (_signingIn) throw new InvalidOperationException("Sign-in already in progress.");
            _signingIn = true;
            var lifetime = _lifetime;
            using var linked = CancellationTokenSource.CreateLinkedTokenSource(ct, lifetime.Token);
            try
            {
                var grant = await _auth.SignInAsync(linked.Token);
                linked.Token.ThrowIfCancellationRequested();
                _grant = grant;
                return grant.Account;
            }
            finally
            {
                if (lifetime == _lifetime) _signingIn = false;
            }
        }

        /// <summary>Completes only after the initial state has arrived. Repeated calls reuse the live binding.</summary>
        public async Task<T> ConnectAsync<T>(CancellationToken ct = default) where T : class, IWorldShard, new()
        {
            CheckOpen();
            ct.ThrowIfCancellationRequested();
            if (_grant == null) throw new InvalidOperationException("Call SignInAsync first.");
            foreach (var current in _connections)
            {
                if (current.Shard is T existing)
                {
                    if (existing.Session.Status == SessionStatus.Live) return existing;
                    throw new InvalidOperationException("This shard is already connecting or reconnecting.");
                }
            }

            var shard = new T();
            if (RequestTimeout.HasValue) shard.Session.RequestTimeout = RequestTimeout.Value;
            if (_auth.GameId.Length != 0 && shard.GameId.Length != 0 && _auth.GameId != shard.GameId)
                throw new InvalidOperationException("This shard belongs to a different game.");

            var connection = new Connection(shard, ct, StatusChangedForShard);
            _connections.Add(connection);
            await connection.Ready.Task;
            if (shard.Session.Status == SessionStatus.Closed) throw new OperationCanceledException();
            return shard;
        }

        private void StatusChangedForShard(string id, SessionStatus status) => StatusChanged?.Invoke(id, status);

        public void Poll()
        {
            if (_disposed) return;
            if (_polling) throw new InvalidOperationException("Poll is already running.");
            _polling = true;
            try
            {
                if (_grant == null) return;
                UpdateLogin();
                // A status callback can close the client, sign out, or add another shard.
                for (int i = _connections.Count - 1; i >= 0 && i < _connections.Count; i--)
                {
                    var connection = _connections[i];
                    try { Advance(connection); }
                    catch (Exception error) { Stop(connection, error); }
                }
            }
            finally { _polling = false; }
        }

        private void UpdateLogin()
        {
            if (!_auth.CanRefresh || _grant == null) return;
            var now = DateTimeOffset.UtcNow;
            if (now >= _grant.RenewAt && now >= _retryRefresh)
                _refresh ??= _auth.RefreshAsync(_lifetime.Token);
            if (now >= _grant.Expires && (_refresh == null || !_refresh.IsCompletedSuccessfully))
            {
                EndLogin(new UnauthorizedAccessException("Game access expired. Sign in again."));
                return;
            }
            if (_refresh == null || !_refresh.IsCompleted) return;

            try
            {
                var grant = _refresh.GetAwaiter().GetResult();
                if (grant.Account.Id != _grant.Account.Id)
                    throw new UnauthorizedAccessException("The signed-in account changed.");
                _grant = grant;
                _retryRefresh = default;
                foreach (var connection in _connections)
                {
                    connection.WaitingForRenewal = false;
                    connection.Transport?.UpdateHeaders(grant.Headers);
                }
            }
            catch (Exception error) when ((error is HttpRequestException || error is TaskCanceledException)
                && now < _grant.Expires)
            {
                // A transient provider failure must not end a still-valid game session.
                _retryRefresh = now.AddSeconds(5);
            }
            catch (Exception error)
            {
                EndLogin(error);
            }
            finally { _refresh = null; }
        }

        private void Advance(Connection c)
        {
            if (!c.Ready.Task.IsCompleted) c.Cancellation.ThrowIfCancellationRequested();
            var session = c.Shard.Session;
            if (c.Transport == null)
            {
                if (_refresh != null || _grant == null || _clock.ElapsedMilliseconds < c.RetryAt) return;
                if (c.WaitingForRenewal)
                {
                    if (DateTimeOffset.UtcNow >= _retryRefresh) _refresh = _auth.RefreshAsync(_lifetime.Token);
                    return;
                }
                c.Channel = _channel(c.Shard.ShardId);
                c.Transport = new GrpcTransport(c.Channel, _mode, _grant.Headers);
                session.Connect(c.Transport);
            }

            session.Poll();
            if (c.Transport == null) return;
            switch (session.Status)
            {
                case SessionStatus.Live:
                    // Resume on the very next poll after an isolated interruption.
                    // Repeated short-lived streams must still back off.
                    if (c.StableAt == 0) c.StableAt = _clock.ElapsedMilliseconds + 1000;
                    if (!c.Ready.Task.IsCompleted || _clock.ElapsedMilliseconds >= c.StableAt)
                        c.RetryDelay = 0;
                    // A successful Subscribe doesn't prove that the retried unary Send worked.
                    if (session.PendingCommands == 0) c.Renewed = false;
                    c.Ready.TrySetResult(true);
                    return;
                case SessionStatus.Connecting:
                case SessionStatus.Syncing:
                    return;
                case SessionStatus.Disconnected:
                    if (!c.Ready.Task.IsCompleted && session.LastStreamEnd == StreamEnd.TimedOut)
                        throw new TimeoutException("Timed out waiting for the initial World baseline.");
                    if (session.MayReconnect)
                    {
                        c.Release();
                        c.RetryAt = _clock.ElapsedMilliseconds + c.RetryDelay;
                        c.RetryDelay = c.RetryDelay == 0 ? 250 : Math.Min(c.RetryDelay * 2, 10000);
                        return;
                    }
                    if (c.Transport.EndStatus.StatusCode == StatusCode.Unauthenticated && _auth.CanRefresh)
                    {
                        if (c.Renewed)
                        {
                            EndLogin(new UnauthorizedAccessException("Sign in again to continue."));
                            return;
                        }

                        c.Renewed = true;
                        c.WaitingForRenewal = true;
                        c.Release();
                        _refresh ??= _auth.RefreshAsync(_lifetime.Token);
                        return;
                    }
                    break;
            }

            throw new InvalidOperationException("the session is " + session.Status + " (" +
                session.FaultReason + session.HelloMessage + "), the stream ended with " +
                c.Transport.End + " (" + c.Transport.EndStatus + ")");
        }

        private void Stop(Connection c, Exception error)
        {
            if (!_connections.Remove(c)) return;
            c.Close(error);
            if (!(error is OperationCanceledException)) ConnectionFailed?.Invoke(c.Shard.ShardId, error);
        }

        public void SignOut()
        {
            CheckOpen();
            try { _auth.SignOut(); }
            finally { EndLogin(new OperationCanceledException()); }
        }

        private void EndLogin(Exception error)
        {
            var old = _lifetime;
            if (!_disposed) _lifetime = new CancellationTokenSource();
            _signingIn = false;
            _retryRefresh = default;
            _grant = null;
            _refresh = null;
            var connections = _connections.ToArray();
            _connections.Clear();
            List<Exception>? failures = null;
            try { old.Cancel(); }
            catch (Exception e) { failures = new List<Exception> { e }; }
            finally { old.Dispose(); }
            foreach (var connection in connections)
            {
                try { connection.Close(error); }
                catch (Exception e) { (failures ??= new List<Exception>()).Add(e); }
            }
            if (failures != null) throw new AggregateException(failures);
            if (!(error is OperationCanceledException))
                foreach (var connection in connections) ConnectionFailed?.Invoke(connection.Shard.ShardId, error);
        }

        private void CheckOpen()
        {
            if (_disposed) throw new ObjectDisposedException(nameof(WorldClient));
        }

        /// <summary>Disconnects without erasing an optional saved login.</summary>
        public void Dispose()
        {
            if (_disposed) return;
            _disposed = true;
            EndLogin(new OperationCanceledException());
        }

        private sealed class Connection
        {
            internal readonly IWorldShard Shard;
            internal readonly CancellationToken Cancellation;
            internal readonly TaskCompletionSource<bool> Ready =
                new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
            internal GrpcChannel? Channel;
            internal GrpcTransport? Transport;
            internal long RetryAt;
            internal long StableAt;
            internal int RetryDelay = 250;
            internal bool Renewed;
            internal bool WaitingForRenewal;
            private readonly Action<string, SessionStatus> _notify;

            internal Connection(IWorldShard shard, CancellationToken cancellation, Action<string, SessionStatus> notify)
            {
                Shard = shard;
                Cancellation = cancellation;
                _notify = notify;
                Shard.Session.StatusChanged += Report;
            }

            private void Report(SessionStatus state) => _notify(Shard.ShardId, state);

            internal void Release()
            {
                StableAt = 0;
                Transport?.Dispose();
                Transport = null;
                Channel?.Dispose();
                Channel = null;
            }

            internal void Close(Exception error)
            {
                Shard.Session.StatusChanged -= Report;
                if (error is OperationCanceledException) Ready.TrySetCanceled();
                else Ready.TrySetException(error);
                try { Shard.Session.Forget(); }
                finally { Release(); }
            }
        }
    }
}
