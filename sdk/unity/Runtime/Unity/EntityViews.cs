#nullable enable
using System;
using System.Collections.Generic;
using UnityEngine;

namespace WorldEngine.World.Unity
{
    /// <summary>
    /// One GameObject per visible entity. Bind through WorldRunner. A ready table is
    /// drawn immediately, then changes are applied in LateUpdate after polling.
    /// Dispose to unbind early. The runner also disposes its bindings on destruction.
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
        private readonly Table<T> _table;
        private readonly Func<Entity, GameObject> _create;
        private readonly Action<GameObject, T> _update;
        private readonly Action<GameObject> _release;
        private readonly Dictionary<Entity, View> _views = new();
        private readonly HashSet<Entity> _dirty = new();
        private readonly Dictionary<Entity, MotionBuffer<T>> _motion = new();
        private int _delay;
        private double _frameTime;
        private bool _clear;
        private Table? _owners;
        private Func<Entity, bool>? _isOwner;
        private Action<GameObject, bool>? _ownership;
        private Action<GameObject, T, T, float>? _interpolate;
        private bool _disposed;

        internal EntityViews(WorldRunner owner, ShardSession session, Func<Entity, GameObject> create,
            Action<GameObject, T> update, Action<GameObject> release)
        {
            _owner = owner;
            _session = session;
            _table = session.State.Table<T>();
            _create = create ?? throw new ArgumentNullException(nameof(create));
            _update = update ?? throw new ArgumentNullException(nameof(update));
            _release = release;

            _table.AnyChange += Changed;
            _session.RunReset += Invalidate;
            _session.StreamEpochChanged += Invalidate;
            _session.BaselineApplied += Baseline;
            _session.FrameApplied += Frame;
            _owner.RenderViews += Draw;
            _owner.DisposeViews += Dispose;
            foreach (Entity entity in _table.Entities) _dirty.Add(entity);
            try { Sync(); }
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

        /// <summary>Use a table visible only to its owner to identify local entities.
        /// The callback runs on binding and control changes. Local views skip interpolation.</summary>
        public void TrackOwnership<TMarker>(Action<GameObject, bool> changed) where TMarker : struct
        {
            if (_disposed) throw new ObjectDisposedException(nameof(EntityViews<T>));
            if (_owners != null) throw new InvalidOperationException("Already tracking ownership.");
            var table = _session.State.Table<TMarker>();
            _ownership = changed ?? throw new ArgumentNullException(nameof(changed));
            _isOwner = entity => table.TryGet(entity, out _);
            _owners = table;
            _owners.AnyChange += OwnerChanged;
            foreach (Entity entity in _table.Entities) _dirty.Add(entity);
        }

        private void OwnerChanged(Table table, Entity entity, RowChange change) => _dirty.Add(entity);

        public bool IsOwner(Entity entity) => _isOwner?.Invoke(entity) == true;

        /// <summary>Render a local avatar each frame using its latest confirmed row.</summary>
        public Action<GameObject, T>? RenderOwner { get; set; }

        public int Count => _views.Count;

        /// <summary>The object for a visible entity, or null if there is no view.</summary>
        public GameObject? Get(Entity entity) => _views.TryGetValue(entity, out View view) ? view.Object : null;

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
        public void Snap(Entity entity)
        {
            _motion.Remove(entity);
            Record(entity);
        }

        private void Reseed()
        {
            _motion.Clear();
            if (_interpolate == null || _disposed) return;
            foreach (Entity entity in _table.Entities) Record(entity);
        }

        private void Record(Entity entity)
        {
            if (_interpolate == null || _disposed) return;
            if (!_table.TryGet(entity, out T row))
            {
                _motion.Remove(entity);
                return;
            }
            if (!_motion.TryGetValue(entity, out var buffer))
                _motion[entity] = buffer = _delay == 0 ? new MotionBuffer<T>() : new MotionBuffer<T>(_delay);
            buffer.Track(_session.State.Tick, row, Time.unscaledTimeAsDouble);
        }

        private void Changed(Table table, Entity entity, RowChange change)
        {
            _dirty.Add(entity);
            Record(entity);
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
                var render = Interpolate;
                if (_disposed || (render == null && RenderOwner == null)) return;
                double now = Time.unscaledTimeAsDouble;
                double step = _session.TickRate == 0 ? 0 : 1d / _session.TickRate;
                foreach (var pair in _views)
                {
                    View view = pair.Value;
                    if (view.Owned == true)
                    {
                        if (_table.TryGet(pair.Key, out T row)) RenderOwner?.Invoke(view.Object, row);
                        if (_disposed) return;
                        continue;
                    }
                    if (render == null || !_motion.TryGetValue(pair.Key, out var buffer)) continue;
                    var point = _delay == 0 && step > 0
                        ? buffer.SampleAt(now, step)
                        : buffer.Sample(_session.State.Tick, (now - _frameTime) * _session.TickRate);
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
                or SessionStatus.Refused or SessionStatus.Faulted)
            {
                Dispose();
                return;
            }

            if (_clear)
            {
                _clear = false;
                Clear();
            }
            if (!_session.State.Ready || _session.Status != SessionStatus.Live) return;
            foreach (Entity entity in _dirty)
            {
                if (!_table.TryGet(entity, out T row))
                {
                    if (_views.Remove(entity, out View removed)) Release(removed);
                }
                else
                {
                    if (!_views.TryGetValue(entity, out View view) || !view.Object)
                    {
                        GameObject obj = _create(entity);
                        if (!obj) throw new InvalidOperationException("A view factory must return a GameObject.");
                        view = new View(obj);
                        if (_disposed) { Release(view); return; }
                        _views[entity] = view;
                    }
                    bool owned = IsOwner(entity);
                    if (_ownership != null && owned != view.Owned)
                    {
                        if (view.Owned.HasValue) Snap(entity);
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
            _table.AnyChange -= Changed;
            _session.RunReset -= Invalidate;
            _session.StreamEpochChanged -= Invalidate;
            _session.BaselineApplied -= Baseline;
            _session.FrameApplied -= Frame;
            _motion.Clear();
            if (_owners != null) _owners.AnyChange -= OwnerChanged;
            _isOwner = null;
            _ownership = null;
            _interpolate = null;
            RenderOwner = null;
            _dirty.Clear();
            Clear();
        }
    }
}
