using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    /// <summary>What happened to a row.</summary>
    public enum RowChange
    {
        /// <summary>The table had no row for the entity and now has one.</summary>
        Added,

        /// <summary>The row was replaced. The new value may equal the old one.</summary>
        Updated,

        /// <summary>The row is gone, or this session may no longer see it.</summary>
        Removed,
    }

    /// <summary>Hears about a row that was added or removed.</summary>
    public delegate void RowHandler<T>(Entity entity, in T row);

    /// <summary>Hears about a row that was replaced.</summary>
    public delegate void RowUpdatedHandler<T>(Entity entity, in T previous, in T current);

    /// <summary>Hears about every change to a table, whatever its row type.</summary>
    public delegate void TableObserver(Table table, Entity entity, RowChange change);

    /// <summary>
    /// The client's copy of one of the shard's tables, without its row type: what tools and tests
    /// that walk every table use. <see cref="Table{T}"/> is the typed view.
    /// </summary>
    public abstract class Table
    {
        private protected Table(SchemaType type)
        {
            Type = type;
        }

        /// <summary>The component the table holds.</summary>
        public SchemaType Type { get; }

        /// <summary>How many rows the table holds.</summary>
        public abstract int Count { get; }

        /// <summary>Whether the table has a row for the entity.</summary>
        public abstract bool Contains(Entity entity);

        /// <summary>
        /// The entities that have a row, in the table's own order, which changes as rows come and go.
        /// The span is valid until the table next changes.
        /// </summary>
        public abstract ReadOnlySpan<Entity> Entities { get; }

        /// <summary>Raised after every change to a row, typed handlers first.</summary>
        public event TableObserver? AnyChange;

        /// <summary>Writes the row of the entity as canonical JSON.</summary>
        public abstract void WriteJson(JsonWriter writer, Entity entity);

        internal abstract void Upsert(Entity entity, ref WireReader payload);

        internal abstract void Remove(Entity entity);

        /// <summary>Removes every row, telling the handlers about each one in ascending entity order.</summary>
        internal abstract void Clear(bool notify = true);

        /// <summary>Forgets every watch: after a reset an entity ID names a new entity.</summary>
        internal abstract void ForgetWatches();

        private protected bool Observed => AnyChange != null;

        private protected void Notify(Entity entity, RowChange change) => AnyChange?.Invoke(this, entity, change);
    }

    /// <summary>
    /// The client's copy of one of the shard's tables: the rows of <typeparamref name="T"/> this
    /// session may see, keyed by entity. Rows are stored side by side, so walking
    /// <see cref="Rows"/> touches no other memory, and applying an upsert to a row the table
    /// already holds allocates nothing.
    /// </summary>
    /// <remarks>
    /// Handlers run while a frame is being applied, in the order the frame's sections apply, so a
    /// handler may see other tables before the frame has reached them. Use
    /// <see cref="ShardSession.FrameApplied"/> to act on the whole frame.
    /// </remarks>
    public sealed class Table<T> : Table
        where T : struct
    {
        private readonly TableType<T> _type;
        private readonly Dictionary<Entity, int> _index = new Dictionary<Entity, int>(EntityComparer.Instance);
        private Entity[] _entities = new Entity[16];
        private T[] _rows = new T[16];
        private int _count;
        private Dictionary<Entity, Watchers>? _watchers;

        internal Table(TableType<T> type)
            : base(type)
        {
            _type = type;
        }

        public override int Count => _count;

        public override ReadOnlySpan<Entity> Entities => new ReadOnlySpan<Entity>(_entities, 0, _count);

        /// <summary>
        /// The rows, in the order of <see cref="Entities"/>. The span is valid until the table next
        /// changes.
        /// </summary>
        public ReadOnlySpan<T> Rows => new ReadOnlySpan<T>(_rows, 0, _count);

        /// <summary>Raised when the table gains a row.</summary>
        public event RowHandler<T>? Added;

        /// <summary>Raised when a row is replaced. The new value may equal the old one.</summary>
        public event RowUpdatedHandler<T>? Updated;

        /// <summary>Raised when a row is removed, with the value it had.</summary>
        public event RowHandler<T>? Removed;

        public override bool Contains(Entity entity) => _index.ContainsKey(entity);

        /// <summary>Returns the row of the entity, if the table has one.</summary>
        public bool TryGet(Entity entity, out T row)
        {
            if (_index.TryGetValue(entity, out int at))
            {
                row = _rows[at];
                return true;
            }

            row = default;
            return false;
        }

        /// <summary>
        /// Calls <paramref name="onChange"/> with the row of the entity now, if there is one, and
        /// again each time the row is added or replaced, and <paramref name="onRemoved"/> each time
        /// it is removed. Dispose the result to stop. A reset of the run and a new stream epoch end
        /// every watch, because the entity ID then names another entity.
        /// </summary>
        public IDisposable Watch(Entity entity, Action<T> onChange, Action? onRemoved = null)
        {
            if (onChange == null)
            {
                throw new ArgumentNullException(nameof(onChange));
            }

            _watchers ??= new Dictionary<Entity, Watchers>(EntityComparer.Instance);
            if (!_watchers.TryGetValue(entity, out Watchers? watchers))
            {
                watchers = new Watchers();
                _watchers.Add(entity, watchers);
            }

            watchers.OnChange += onChange;
            watchers.OnRemoved += onRemoved;

            if (_index.TryGetValue(entity, out int at))
            {
                onChange(_rows[at]);
            }

            return new Subscription(this, entity, onChange, onRemoved);
        }

        public override void WriteJson(JsonWriter writer, Entity entity)
        {
            if (!_index.TryGetValue(entity, out int at))
            {
                throw new KeyNotFoundException(Type.Name + " has no row for entity " + entity);
            }

            _type.Json(writer, in _rows[at]);
        }

        internal override void Upsert(Entity entity, ref WireReader payload)
        {
            T value = _type.Read(ref payload);

            if (_index.TryGetValue(entity, out int at))
            {
                RowUpdatedHandler<T>? updated = Updated;
                if (updated == null)
                {
                    _rows[at] = value;
                }
                else
                {
                    T previous = _rows[at];
                    _rows[at] = value;
                    updated(entity, in previous, in value);
                }

                Watched(entity, in value);
                Notify(entity, RowChange.Updated);
                return;
            }

            if (_count == _rows.Length)
            {
                Array.Resize(ref _rows, _count * 2);
                Array.Resize(ref _entities, _count * 2);
            }

            _rows[_count] = value;
            _entities[_count] = entity;
            _index.Add(entity, _count);
            _count++;

            Added?.Invoke(entity, in value);
            Watched(entity, in value);
            Notify(entity, RowChange.Added);
        }

        private void Watched(Entity entity, in T value)
        {
            if (_watchers != null && _watchers.TryGetValue(entity, out Watchers? watchers))
            {
                watchers.OnChange?.Invoke(value);
            }
        }

        internal override void Remove(Entity entity)
        {
            if (!_index.TryGetValue(entity, out int at))
            {
                return;
            }

            T removed = _rows[at];
            int last = _count - 1;
            if (at != last)
            {
                _rows[at] = _rows[last];
                _entities[at] = _entities[last];
                _index[_entities[at]] = at;
            }

            _rows[last] = default;
            _index.Remove(entity);
            _count = last;

            Removed?.Invoke(entity, in removed);
            if (_watchers != null && _watchers.TryGetValue(entity, out Watchers? watchers))
            {
                watchers.OnRemoved?.Invoke();
            }

            Notify(entity, RowChange.Removed);
        }

        internal override void Clear(bool notify = true)
        {
            if (_count == 0)
            {
                return;
            }

            if (!notify || (Removed == null && !Observed && _watchers == null))
            {
                Array.Clear(_rows, 0, _count);
                _index.Clear();
                _count = 0;
                return;
            }

            // Somebody is told about each row: in ascending entity order, so that the order does not
            // depend on how the rows came to lie in the table.
            var entities = new Entity[_count];
            Array.Copy(_entities, entities, _count);
            Array.Sort(entities, EntityComparer.Instance);
            foreach (Entity entity in entities)
            {
                Remove(entity);
            }
        }

        internal override void ForgetWatches() => _watchers = null;

        private void Unwatch(Entity entity, Action<T> onChange, Action? onRemoved)
        {
            if (_watchers == null || !_watchers.TryGetValue(entity, out Watchers? watchers))
            {
                return;
            }

            watchers.OnChange -= onChange;
            watchers.OnRemoved -= onRemoved;
            if (watchers.OnChange == null && watchers.OnRemoved == null)
            {
                _watchers.Remove(entity);
            }
        }

        private sealed class Watchers
        {
            internal Action<T>? OnChange;
            internal Action? OnRemoved;
        }

        private sealed class Subscription : IDisposable
        {
            private readonly Table<T> _table;
            private readonly Entity _entity;
            private readonly Action? _onRemoved;
            private Action<T>? _onChange;

            internal Subscription(Table<T> table, Entity entity, Action<T> onChange, Action? onRemoved)
            {
                _table = table;
                _entity = entity;
                _onChange = onChange;
                _onRemoved = onRemoved;
            }

            public void Dispose()
            {
                if (_onChange != null)
                {
                    _table.Unwatch(_entity, _onChange, _onRemoved);
                    _onChange = null;
                }
            }
        }
    }
}
