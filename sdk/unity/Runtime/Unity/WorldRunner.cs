#nullable enable
using System;
using System.Collections.Generic;
using System.Threading;
using System.Threading.Tasks;
using UnityEngine;

namespace WorldEngine.World.Unity
{
    /// <summary>One session managed by a <see cref="WorldRunner"/>.</summary>
    public readonly struct ManagedSession
    {
        public ManagedSession(string label, ShardSession session)
        {
            Label = label;
            Session = session;
        }

        public string Label { get; }
        public ShardSession Session { get; }
    }

    /// <summary>
    /// Drives Slim v4 <see cref="ShardSession"/> instances on the Unity main thread for the scene's
    /// lifetime: polls inbound frames in <c>Update</c>, flushes batched commands and updates scene
    /// views in <c>LateUpdate</c>, and disposes everything in <c>OnDestroy</c>.
    /// </summary>
    public sealed class WorldRunner : MonoBehaviour
    {
        private readonly List<ManagedSession> _sessions = new List<ManagedSession>();
        private readonly Dictionary<ShardSession, ITransport> _ownedTransports = new Dictionary<ShardSession, ITransport>();

        public IReadOnlyList<ManagedSession> Sessions => _sessions;

        internal event Action? RenderViews;
        internal event Action? DisposeViews;

        /// <summary>Registers <paramref name="session"/> so this runner polls, flushes, and disposes it.</summary>
        public void Register(ShardSession session, string? label = null)
        {
            if (session == null) throw new ArgumentNullException(nameof(session));

            for (int i = 0; i < _sessions.Count; i++)
            {
                if (ReferenceEquals(_sessions[i].Session, session))
                {
                    return;
                }
            }

            _sessions.Add(new ManagedSession(string.IsNullOrEmpty(label) ? "Shard" : label!, session));
        }

        /// <summary>
        /// Registers and connects <paramref name="session"/> to a Slim v4 WebSocket URL, selecting
        /// <see cref="UnityWebSocketTransport.Create"/> when no custom transport is provided.
        /// </summary>
        public Task ConnectAsync(
            ShardSession session,
            string url,
            ConnectOptions? options = null,
            string? label = null,
            CancellationToken ct = default)
        {
            if (string.IsNullOrEmpty(url)) throw new ArgumentNullException(nameof(url));
            return ConnectAsync(session, new Uri(url), options, label ?? url, ct);
        }

        /// <summary>
        /// Registers and connects <paramref name="session"/> to a Slim v4 WebSocket URI, selecting
        /// <see cref="UnityWebSocketTransport.Create"/> when no custom transport is provided.
        /// </summary>
        public Task ConnectAsync(
            ShardSession session,
            Uri uri,
            ConnectOptions? options = null,
            string? label = null,
            CancellationToken ct = default)
        {
            if (session == null) throw new ArgumentNullException(nameof(session));
            if (uri == null) throw new ArgumentNullException(nameof(uri));

            Register(session, label ?? uri.ToString());

            ConnectOptions opts = options ?? new ConnectOptions();
            if (opts.Transport == null)
            {
                if (_ownedTransports.TryGetValue(session, out ITransport prevTransport))
                {
                    _ownedTransports.Remove(session);
                    try { prevTransport.Dispose(); }
                    catch (Exception ex) { Debug.LogException(ex); }
                }

                ITransport created = UnityWebSocketTransport.Create();
                _ownedTransports[session] = created;
                opts = new ConnectOptions
                {
                    AuthToken = opts.AuthToken,
                    DevPlayer = opts.DevPlayer,
                    MaxInboundMessages = opts.MaxInboundMessages,
                    MaxInboundBytes = opts.MaxInboundBytes,
                    MaxMessagesPerPoll = opts.MaxMessagesPerPoll,
                    MaxCommandBatchSize = opts.MaxCommandBatchSize,
                    MaxPendingCommands = opts.MaxPendingCommands,
                    Transport = created,
                };
            }

            return session.ConnectAsync(uri, opts, ct);
        }

        /// <summary>Instantiate a prefab under this runner for each entry in <paramref name="map"/>.</summary>
        public EntityViews<T> Bind<T>(
            ShardSession session,
            SyncMap<ulong, T> map,
            GameObject prefab,
            Action<GameObject, T> update)
            where T : struct
        {
            if (!prefab) throw new ArgumentNullException(nameof(prefab));
            return Bind(session, map, _ => Instantiate(prefab, transform, false), update);
        }

        /// <summary>Build views with a factory. Supply release to return them to a pool instead of destroying them.</summary>
        public EntityViews<T> Bind<T>(
            ShardSession session,
            SyncMap<ulong, T> map,
            Func<ulong, GameObject> create,
            Action<GameObject, T> update,
            Action<GameObject>? release = null)
            where T : struct
        {
            if (session == null) throw new ArgumentNullException(nameof(session));
            if (map == null) throw new ArgumentNullException(nameof(map));
            return new EntityViews<T>(this, session, map, create, update, release ?? Destroy);
        }

        private void Update()
        {
            for (int i = 0; i < _sessions.Count; i++)
            {
                _sessions[i].Session.Poll();
            }
        }

        private void LateUpdate()
        {
            for (int i = 0; i < _sessions.Count; i++)
            {
                _sessions[i].Session.FlushCommands();
            }

            RenderViews?.Invoke();
        }

        private void OnDestroy()
        {
            try
            {
                DisposeViews?.Invoke();
            }
            finally
            {
                for (int i = 0; i < _sessions.Count; i++)
                {
                    ShardSession session = _sessions[i].Session;
                    try { session.Dispose(); }
                    catch (Exception ex) { Debug.LogException(ex); }

                    if (_ownedTransports.TryGetValue(session, out ITransport transport))
                    {
                        _ownedTransports.Remove(session);
                        try { transport.Dispose(); }
                        catch (Exception ex) { Debug.LogException(ex); }
                    }
                }

                foreach (ITransport transport in _ownedTransports.Values)
                {
                    try { transport.Dispose(); }
                    catch (Exception ex) { Debug.LogException(ex); }
                }

                _ownedTransports.Clear();

                _sessions.Clear();
            }
        }
    }
}
