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
            public T Previous;
            public T Current;
            public double ChangedAt;

            public View(GameObject obj, T row)
            {
                Object = obj;
                Previous = Current = row;
                ChangedAt = double.NegativeInfinity;
            }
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
        private bool _baseline;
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
        public Action<GameObject, T, T, float>? Interpolate { get; set; }

        public int Count => _views.Count;

        /// <summary>The object for a visible entity, or null if there is no view.</summary>
        public GameObject? Get(Entity entity) => _views.TryGetValue(entity, out View view) ? view.Object : null;

        /// <summary>Buffer sparse motion by 1–30 server ticks. Zero restores single-tick interpolation.</summary>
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
            if (_delay == 0 || _disposed) return;
            foreach (Entity entity in _table.Entities) Record(entity);
        }

        private void Record(Entity entity)
        {
            if (_delay == 0 || _disposed) return;
            if (!_table.TryGet(entity, out T row))
            {
                _motion.Remove(entity);
                return;
            }
            if (!_motion.TryGetValue(entity, out var buffer))
                _motion[entity] = buffer = new MotionBuffer<T>(_delay);
            buffer.Push(_session.State.Tick, row);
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
            _baseline = true;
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
                if (render == null || _disposed) return;
                double now = Time.unscaledTimeAsDouble;
                foreach (var pair in _views)
                {
                    View view = pair.Value;
                    if (_motion.TryGetValue(pair.Key, out var buffer))
                    {
                        var point = buffer.Sample(_session.State.Tick, (now - _frameTime) * _session.TickRate);
                        render(view.Object, point.Previous, point.Current, point.Alpha);
                        if (_disposed) return;
                        continue;
                    }
                    float alpha = _session.TickRate == 0 ? 1 :
                        Mathf.Clamp01((float)((now - view.ChangedAt) * _session.TickRate));
                    render(view.Object, view.Previous, view.Current, alpha);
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
                        view = new View(obj, row);
                        if (_disposed) { Release(view); return; }
                        _views[entity] = view;
                    }
                    else
                    {
                        view.Previous = _baseline ? row : view.Current;
                        view.Current = row;
                        view.ChangedAt = _baseline ? double.NegativeInfinity : Time.unscaledTimeAsDouble;
                    }
                    _update(view.Object, row);
                }
                if (_disposed) return;
            }
            _dirty.Clear();
            _baseline = false;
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
            Interpolate = null;
            _dirty.Clear();
            Clear();
        }
    }
}
