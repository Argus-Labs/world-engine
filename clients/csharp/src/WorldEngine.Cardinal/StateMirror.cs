using System;
using System.Collections.Generic;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// The client's copy of one of the shard's singletons, without its type. <see cref="Singleton{T}"/>
    /// is the typed view.
    /// </summary>
    public abstract class Singleton
    {
        private protected Singleton(SchemaType type)
        {
            Type = type;
        }

        /// <summary>The singleton's type.</summary>
        public SchemaType Type { get; }

        /// <summary>Raised when the shard sends a new value, whatever its type, typed handlers first.</summary>
        public event Action<Singleton>? AnyChange;

        /// <summary>Writes the value as canonical JSON.</summary>
        public abstract void WriteJson(JsonWriter writer);

        internal abstract void Set(ref WireReader payload);

        private protected void Notify() => AnyChange?.Invoke(this);

        /// <summary>Sets the zero value, without telling the handlers: a baseline is starting.</summary>
        internal abstract void Zero();
    }

    /// <summary>
    /// The client's copy of one of the shard's singletons. A singleton the shard has not sent holds
    /// its zero value.
    /// </summary>
    public sealed class Singleton<T> : Singleton
        where T : struct
    {
        private readonly SingletonType<T> _type;
        private T _value;

        internal Singleton(SingletonType<T> type)
            : base(type)
        {
            _type = type;
        }

        /// <summary>The value now.</summary>
        public T Value => _value;

        /// <summary>
        /// Raised when the shard sends a new value. A baseline that leaves the singleton out sets its
        /// zero value without raising this; <see cref="ShardSession.BaselineApplied"/> covers it.
        /// </summary>
        public event Action<T>? Changed;

        public override void WriteJson(JsonWriter writer) => _type.Json(writer, in _value);

        internal override void Set(ref WireReader payload)
        {
            _value = _type.Read(ref payload);
            Changed?.Invoke(_value);
            Notify();
        }

        internal override void Zero() => _value = default;
    }

    /// <summary>
    /// The state this session may see: the client's copy of every table and singleton, kept up to
    /// date by the frames a <see cref="ShardSession"/> applies.
    /// </summary>
    public sealed class StateMirror
    {
        private readonly Table[] _tables;
        private readonly Singleton[] _singletons;
        private readonly Dictionary<uint, Table> _tableById = new Dictionary<uint, Table>();
        private readonly Dictionary<uint, Singleton> _singletonById = new Dictionary<uint, Singleton>();
        private readonly Dictionary<Type, object> _byClrType = new Dictionary<Type, object>();

        internal StateMirror(Schema schema)
        {
            var tables = new List<Table>();
            var singletons = new List<Singleton>();

            foreach (SchemaType type in schema.Types)
            {
                if (type.Kind == SchemaKind.Component)
                {
                    Table table = type.CreateTable();
                    tables.Add(table);
                    _tableById.Add(type.Id, table);
                    _byClrType[type.ClrType] = table;
                }
                else if (type.Kind == SchemaKind.Singleton)
                {
                    Singleton singleton = type.CreateSingleton();
                    singletons.Add(singleton);
                    _singletonById.Add(type.Id, singleton);
                    _byClrType[type.ClrType] = singleton;
                }
            }

            _tables = tables.ToArray();
            _singletons = singletons.ToArray();
        }

        /// <summary>
        /// Whether the state is complete as of <see cref="Tick"/>. It is false before the first
        /// baseline and while a baseline is arriving in parts; state must not be shown until then.
        /// </summary>
        public bool Ready { get; internal set; }

        /// <summary>
        /// The tick the state is as of: that of the last baseline or tick frame applied. It goes up
        /// from frame to frame, and a baseline may set it to any tick: the baseline after a restart of
        /// the shard can be of a lower tick than the state the session held before it.
        /// </summary>
        public ulong Tick { get; internal set; }

        /// <summary>Every table, in ascending type-ID order.</summary>
        public IReadOnlyList<Table> Tables => _tables;

        /// <summary>Every singleton, in ascending type-ID order.</summary>
        public IReadOnlyList<Singleton> Singletons => _singletons;

        /// <summary>Returns the table of the component <typeparamref name="T"/>.</summary>
        public Table<T> Table<T>()
            where T : struct
        {
            if (_byClrType.TryGetValue(typeof(T), out object? found) && found is Table<T> table)
            {
                return table;
            }

            throw new ArgumentException(typeof(T) + " is not a component of this schema");
        }

        /// <summary>Returns the singleton <typeparamref name="T"/>.</summary>
        public Singleton<T> Singleton<T>()
            where T : struct
        {
            if (_byClrType.TryGetValue(typeof(T), out object? found) && found is Singleton<T> singleton)
            {
                return singleton;
            }

            throw new ArgumentException(typeof(T) + " is not a singleton of this schema");
        }

        /// <summary>Returns the row of the entity in the table of <typeparamref name="T"/>, if there is one.</summary>
        public bool TryGet<T>(Entity entity, out T row)
            where T : struct
        {
            return Table<T>().TryGet(entity, out row);
        }

        /// <summary>
        /// Calls <paramref name="onChange"/> with the entity's row of <typeparamref name="T"/> now, if
        /// there is one, and again each time it is added or replaced. See <see cref="Table{T}.Watch"/>.
        /// </summary>
        public IDisposable Watch<T>(Entity entity, Action<T> onChange, Action? onRemoved = null)
            where T : struct
        {
            return Table<T>().Watch(entity, onChange, onRemoved);
        }

        internal bool TryGetTable(uint typeId, out Table table) => _tableById.TryGetValue(typeId, out table!);

        internal bool TryGetSingleton(uint typeId, out Singleton singleton) => _singletonById.TryGetValue(typeId, out singleton!);

        /// <summary>Clears every table and zeroes every singleton: what the first part of a baseline does.</summary>
        internal void Clear()
        {
            foreach (Table table in _tables)
            {
                table.Clear();
            }

            foreach (Singleton singleton in _singletons)
            {
                singleton.Zero();
            }
        }

        internal void ForgetWatches()
        {
            foreach (Table table in _tables)
            {
                table.ForgetWatches();
            }
        }

        /// <summary>
        /// Writes the whole state as canonical JSON: the tables that have rows, in type-ID order with
        /// rows in ascending entity order, and every singleton.
        /// </summary>
        public void WriteJson(JsonWriter writer)
        {
            writer.BeginObject();
            writer.Name("ready");
            writer.Value(Ready);
            writer.Name("tick");
            writer.Value(Tick);

            writer.Name("tables");
            writer.BeginObject();
            foreach (Table table in _tables)
            {
                if (table.Count == 0)
                {
                    continue;
                }

                Entity[] entities = table.Entities.ToArray();
                Array.Sort(entities, EntityComparer.Instance);

                writer.Name(table.Type.Name);
                writer.BeginObject();
                foreach (Entity entity in entities)
                {
                    writer.Name(entity);
                    table.WriteJson(writer, entity);
                }

                writer.EndObject();
            }

            writer.EndObject();

            writer.Name("singletons");
            writer.BeginObject();
            foreach (Singleton singleton in _singletons)
            {
                writer.Name(singleton.Type.Name);
                singleton.WriteJson(writer);
            }

            writer.EndObject();
            writer.EndObject();
        }
    }
}
