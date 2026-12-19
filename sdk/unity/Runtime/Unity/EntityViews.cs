#nullable enable
using System;
using System.Collections.Generic;
using UnityEngine;

namespace WorldEngine.World.Unity
{
    /// <summary>
    /// One GameObject per visible <c>world.ID</c> (<c>ulong</c>) in a <see cref="SyncMap{TKey, TValue}"/>.
    /// Bind through <see cref="WorldRunner"/>. A ready map is drawn immediately, then changes are
    /// applied in <c>LateUpdate</c> after polling. Dispose to unbind early; the runner also disposes
    /// its bindings on destruction.
    /// </summary>
    public sealed class EntityViews<T> : IDisposable where T : struct
    {
        private sealed class View
        {
            public readonly GameObject Object;
            public bool? Owned;
            public View(GameObject obj) => Object = obj;
        }

        private readonly WorldRunner _owner;
        private readonly ShardSession _session;
        private readonly SyncMap<ulong, T> _map;
        private readonly Func<ulong, GameObject> _create;
        private readonly Action<GameObject, T> _update;
        private readonly Action<GameObject> _release;
        private readonly Dictionary<ulong, View> _views = new Dictionary<ulong, View>();
        private readonly HashSet<ulong> _dirty = new HashSet<ulong>();
        private readonly Dictionary<ulong, MotionBuffer<T>> _motion = new Dictionary<ulong, MotionBuffer<T>>();
        private int _delay;
        private double _frameTime;
        private bool _clear;
        private Action? _unsubscribeOwners;
        private Func<ulong, bool>? _isOwner;
        private Action<GameObject, bool>? _ownership;
        private Action<GameObject, T, T, float>? _interpolate;
        private bool _disposed;

        internal EntityViews(
            WorldRunner owner,
            ShardSession session,
            SyncMap<ulong, T> map,
            Func<ulong, GameObject> create,
            Action<GameObject, T> update,
            Action<GameObject> release)
        {
            _owner = owner;
            _session = session;
            _map = map;
            _create = create ?? throw new ArgumentNullException(nameof(create));
            _update = update ?? throw new ArgumentNullException(nameof(update));
            _release = release;

            _map.Changed += Changed;
            _session.RunReset += Invalidate;
            _session.BaselineApplied += Baseline;
            _session.FrameApplied += Frame;
            _owner.RenderViews += Draw;
            _owner.DisposeViews += Dispose;

            foreach (ulong entityId in _map.Keys)
            {
                _dirty.Add(entityId);
            }

            try
            {
                Sync();
            }
            catch
            {
                Dispose();
                throw;
            }
        }

        /// <summary>Optional per-frame callback with the view, previous row, current row and blend weight.</summary>
        public Action<GameObject, T, T, float>? Interpolate
        {
            get => _interpolate;
            set
            {
                bool toggled = (_interpolate == null) != (value == null);
                _interpolate = value;
                if (toggled) Reseed();
            }
        }

        /// <summary>
        /// Use a <see cref="SyncMap{TKey, TValue}"/> whose keys name locally owned entities.
        /// The callback runs on binding and ownership changes. Local views skip interpolation.
        /// </summary>
        public void TrackOwnership<TMarker>(SyncMap<ulong, TMarker> owners, Action<GameObject, bool> changed)
        {
            if (_disposed) throw new ObjectDisposedException(nameof(EntityViews<T>));
            if (_unsubscribeOwners != null) throw new InvalidOperationException("Already tracking ownership.");
            if (owners == null) throw new ArgumentNullException(nameof(owners));

            _ownership = changed ?? throw new ArgumentNullException(nameof(changed));
            _isOwner = entityId => owners.ContainsKey(entityId);

            Action<ulong, RowChange> onOwnerChange = (entityId, _) => _dirty.Add(entityId);
            owners.Changed += onOwnerChange;
            _unsubscribeOwners = () => owners.Changed -= onOwnerChange;

            foreach (ulong entityId in _map.Keys)
            {
                _dirty.Add(entityId);
            }
        }

        /// <summary>
        /// Use a private <see cref="SyncPlayer{T}"/> holding this player's entity ID to identify the
        /// local avatar. Local views skip interpolation.
        /// </summary>
        public void TrackOwnership(SyncPlayer<ulong> localEntityId, Action<GameObject, bool> changed)
        {
            TrackOwnership(localEntityId, static id => id, changed);
        }

        /// <summary>
        /// Use a private <see cref="SyncPlayer{TMarker}"/> with an ID selector to identify the
        /// local avatar. Local views skip interpolation.
        /// </summary>
        public void TrackOwnership<TMarker>(
            SyncPlayer<TMarker> localMarker,
            Func<TMarker, ulong> selectId,
            Action<GameObject, bool> changed)
        {
            if (_disposed) throw new ObjectDisposedException(nameof(EntityViews<T>));
            if (_unsubscribeOwners != null) throw new InvalidOperationException("Already tracking ownership.");
            if (localMarker == null) throw new ArgumentNullException(nameof(localMarker));
            if (selectId == null) throw new ArgumentNullException(nameof(selectId));

            _ownership = changed ?? throw new ArgumentNullException(nameof(changed));
            _isOwner = entityId => localMarker.TryGet(out TMarker mine) && selectId(mine) == entityId;

            Action<bool> onPlayerChange = _ =>
            {
                foreach (ulong entityId in _map.Keys)
                {
                    _dirty.Add(entityId);
                }

                foreach (ulong entityId in _views.Keys)
                {
                    _dirty.Add(entityId);
                }
            };

            localMarker.Changed += onPlayerChange;
            _unsubscribeOwners = () => localMarker.Changed -= onPlayerChange;

            foreach (ulong entityId in _map.Keys)
            {
                _dirty.Add(entityId);
            }
        }

        public bool IsOwner(ulong entityId) => _isOwner?.Invoke(entityId) == true;

        /// <summary>Render a local avatar each frame using its latest confirmed row.</summary>
        public Action<GameObject, T>? RenderOwner { get; set; }

        public int Count => _views.Count;

        /// <summary>The object for a visible entity ID, or null if there is no view.</summary>
        public GameObject? Get(ulong entityId) => _views.TryGetValue(entityId, out View? view) ? view.Object : null;

        /// <summary>Set 1–30 ticks of delay. Zero uses the source interval and measured jitter.</summary>
        public int DelayTicks
        {
            get => _delay;
            set
            {
                if (value < 0 || value > 30) throw new ArgumentOutOfRangeException(nameof(value));
                if (_delay == value) return;
                _delay = value;
                Reseed();
            }
        }

        /// <summary>Snap a teleported object to its latest confirmed position.</summary>
        public void Snap(ulong entityId)
        {
            _motion.Remove(entityId);
            Record(entityId);
        }

        private void Reseed()
        {
            _motion.Clear();
            if (_interpolate == null || _disposed) return;
            foreach (ulong entityId in _map.Keys)
            {
                Record(entityId);
            }
        }

        private void Record(ulong entityId)
        {
            if (_interpolate == null || _disposed) return;
            if (!_map.TryGet(entityId, out T row))
            {
                _motion.Remove(entityId);
                return;
            }

            if (!_motion.TryGetValue(entityId, out MotionBuffer<T>? buffer))
            {
                buffer = _delay == 0 ? new MotionBuffer<T>() : new MotionBuffer<T>(_delay);
                _motion[entityId] = buffer;
            }

            buffer.Track(_session.Tick, row, Time.unscaledTimeAsDouble);
        }

        private void Changed(ulong entityId, RowChange change)
        {
            _dirty.Add(entityId);
            Record(entityId);
        }

        private void Frame(FrameInfo frame)
        {
            _frameTime = Time.unscaledTimeAsDouble;
            if (frame.Reset) Reseed();
        }

        private void Invalidate() => _clear = true;

        private void Baseline()
        {
            _frameTime = Time.unscaledTimeAsDouble;
            foreach (ulong entityId in _map.Keys)
            {
                _dirty.Add(entityId);
            }

            Reseed();
        }

        // Keep scene callbacks out of the session's frame handlers. A broken view
        // must not close a healthy network connection or stop other bindings.
        private void Draw()
        {
            if (_disposed) return;
            try
            {
                Sync();
                Action<GameObject, T, T, float>? render = Interpolate;
                if (_disposed || (render == null && RenderOwner == null)) return;

                double now = Time.unscaledTimeAsDouble;
                double step = _session.TickRate == 0 ? 0 : 1d / _session.TickRate;

                foreach (KeyValuePair<ulong, View> pair in _views)
                {
                    View view = pair.Value;
                    if (view.Owned == true)
                    {
                        if (_map.TryGet(pair.Key, out T row))
                        {
                            RenderOwner?.Invoke(view.Object, row);
                        }

                        if (_disposed) return;
                        continue;
                    }

                    if (render == null || !_motion.TryGetValue(pair.Key, out MotionBuffer<T>? buffer)) continue;
                    var point = _delay == 0 && step > 0
                        ? buffer.SampleAt(now, step)
                        : buffer.Sample(_session.Tick, (now - _frameTime) * _session.TickRate);
                    render(view.Object, point.Previous, point.Current, point.Alpha);
                    if (_disposed) return;
                }
            }
            catch (Exception error)
            {
                Dispose();
                Debug.LogException(error);
            }
        }

        private void Sync()
        {
            if (_session.Status is SessionStatus.Closed or SessionStatus.Superseded
                or SessionStatus.UpdateRequired or SessionStatus.Failed)
            {
                Dispose();
                return;
            }

            if (_clear)
            {
                _clear = false;
                Clear();
            }

            if (!_session.Ready || _session.Status != SessionStatus.Live) return;

            foreach (ulong entityId in _dirty)
            {
                if (!_map.TryGet(entityId, out T row))
                {
                    if (_views.Remove(entityId, out View? removed))
                    {
                        Release(removed);
                    }
                }
                else
                {
                    if (!_views.TryGetValue(entityId, out View? view) || !view.Object)
                    {
                        GameObject obj = _create(entityId);
                        if (!obj) throw new InvalidOperationException("A view factory must return a GameObject.");
                        view = new View(obj);
                        if (_disposed)
                        {
                            Release(view);
                            return;
                        }

                        _views[entityId] = view;
                    }

                    bool owned = IsOwner(entityId);
                    if (_ownership != null && owned != view.Owned)
                    {
                        if (view.Owned.HasValue) Snap(entityId);
                        view.Owned = owned;
                        _ownership(view.Object, owned);
                        if (_disposed) return;
                    }

                    _update(view.Object, row);
                }

                if (_disposed) return;
            }

            _dirty.Clear();
        }

        private void Release(View view)
        {
            if (!view.Object) return;
            try { _release(view.Object); }
            catch (Exception error) { Debug.LogException(error); }
        }

        private void Clear()
        {
            foreach (View view in _views.Values) Release(view);
            _views.Clear();
        }

        public void Dispose()
        {
            if (_disposed) return;
            _disposed = true;
            _owner.RenderViews -= Draw;
            _owner.DisposeViews -= Dispose;
            _map.Changed -= Changed;
            _session.RunReset -= Invalidate;
            _session.BaselineApplied -= Baseline;
            _session.FrameApplied -= Frame;
            _motion.Clear();
            _unsubscribeOwners?.Invoke();
            _unsubscribeOwners = null;
            _isOwner = null;
            _ownership = null;
            _interpolate = null;
            RenderOwner = null;
            _dirty.Clear();
            Clear();
        }
    }
}
