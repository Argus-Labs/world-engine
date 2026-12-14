using System;
using System.Collections.Generic;
using System.Threading.Tasks;

namespace WorldEngine.World
{
    /// <summary>Reads one value of a generated type from its payload.</summary>
    public delegate T WireDecoder<T>(ref WireReader reader);

    /// <summary>Writes one value of a generated type as a payload.</summary>
    public delegate void WireEncoder<T>(WireWriter writer, in T value);

    /// <summary>Writes one value of a generated type as canonical JSON.</summary>
    public delegate void JsonEncoder<T>(JsonWriter writer, in T value);

    /// <summary>What a registered type is to the shard.</summary>
    public enum SchemaKind
    {
        Component,
        Singleton,
        Event,
        Command,
    }

    /// <summary>
    /// One registered type of a shard's schema, as generated code declares it: the type ID and wire
    /// name its world.lock pins, and the functions that read and write it.
    /// </summary>
    public abstract class SchemaType
    {
        private protected SchemaType(uint id, string name, SchemaKind kind, Type clrType)
        {
            Id = id;
            Name = name;
            Kind = kind;
            ClrType = clrType;
        }

        /// <summary>The type ID. Frames name the type by it.</summary>
        public uint Id { get; }

        /// <summary>The wire name, <c>module.TypeName</c>.</summary>
        public string Name { get; }

        public SchemaKind Kind { get; }

        /// <summary>The generated C# type.</summary>
        public Type ClrType { get; }

        /// <summary>Decodes a payload of this type and writes it as canonical JSON.</summary>
        public abstract void WriteJson(JsonWriter writer, ReadOnlySpan<byte> payload);

        public override string ToString() => Name;

        internal virtual Table CreateTable() => throw new InvalidOperationException(Name + " is not a component");

        internal virtual Singleton CreateSingleton() => throw new InvalidOperationException(Name + " is not a singleton");

        internal virtual EventStream CreateStream() => throw new InvalidOperationException(Name + " is not an event");

        internal virtual Task<Result> SendPayload(ShardSession session, ReadOnlySpan<byte> payload)
        {
            throw new InvalidOperationException(Name + " is not a command");
        }
    }

    /// <summary>A component: a table of rows of <typeparamref name="T"/>, keyed by entity.</summary>
    public sealed class TableType<T> : SchemaType
        where T : struct
    {
        public TableType(uint id, string name, WireDecoder<T> read, JsonEncoder<T> json)
            : base(id, name, SchemaKind.Component, typeof(T))
        {
            Read = read;
            Json = json;
        }

        public WireDecoder<T> Read { get; }

        public JsonEncoder<T> Json { get; }

        public override void WriteJson(JsonWriter writer, ReadOnlySpan<byte> payload)
        {
            var reader = new WireReader(payload);
            T value = Read(ref reader);
            Json(writer, in value);
        }

        internal override Table CreateTable() => new Table<T>(this);
    }

    /// <summary>A singleton: one value of <typeparamref name="T"/> for the whole shard.</summary>
    public sealed class SingletonType<T> : SchemaType
        where T : struct
    {
        public SingletonType(uint id, string name, WireDecoder<T> read, JsonEncoder<T> json)
            : base(id, name, SchemaKind.Singleton, typeof(T))
        {
            Read = read;
            Json = json;
        }

        public WireDecoder<T> Read { get; }

        public JsonEncoder<T> Json { get; }

        public override void WriteJson(JsonWriter writer, ReadOnlySpan<byte> payload)
        {
            var reader = new WireReader(payload);
            T value = Read(ref reader);
            Json(writer, in value);
        }

        internal override Singleton CreateSingleton() => new Singleton<T>(this);
    }

    /// <summary>An event the shard emits.</summary>
    public sealed class EventType<T> : SchemaType
        where T : struct
    {
        public EventType(uint id, string name, WireDecoder<T> read, JsonEncoder<T> json)
            : base(id, name, SchemaKind.Event, typeof(T))
        {
            Read = read;
            Json = json;
        }

        public WireDecoder<T> Read { get; }

        public JsonEncoder<T> Json { get; }

        public override void WriteJson(JsonWriter writer, ReadOnlySpan<byte> payload)
        {
            var reader = new WireReader(payload);
            T value = Read(ref reader);
            Json(writer, in value);
        }

        internal override EventStream CreateStream() => new EventStream<T>(this);
    }

    /// <summary>A command a client sends.</summary>
    public sealed class CommandType<T> : SchemaType
        where T : struct
    {
        public CommandType(uint id, string name, WireDecoder<T> read, WireEncoder<T> write, JsonEncoder<T> json)
            : base(id, name, SchemaKind.Command, typeof(T))
        {
            Read = read;
            Write = write;
            Json = json;
        }

        public WireDecoder<T> Read { get; }

        public WireEncoder<T> Write { get; }

        public JsonEncoder<T> Json { get; }

        public override void WriteJson(JsonWriter writer, ReadOnlySpan<byte> payload)
        {
            var reader = new WireReader(payload);
            T value = Read(ref reader);
            Json(writer, in value);
        }

        internal override Task<Result> SendPayload(ShardSession session, ReadOnlySpan<byte> payload)
        {
            var reader = new WireReader(payload);
            T value = Read(ref reader);
            return session.Send(this, in value);
        }
    }

    /// <summary>
    /// A shard's schema as one generated file declares it: every type a client can receive or send,
    /// with the protocol epoch and schema hash of the world.lock it was generated from.
    /// </summary>
    public sealed class Schema
    {
        private readonly byte[] _hash;
        private readonly Dictionary<uint, SchemaType> _byId = new Dictionary<uint, SchemaType>();

        public Schema(uint protocolEpoch, ReadOnlySpan<byte> schemaHash, params SchemaType[] types)
        {
            ProtocolEpoch = protocolEpoch;
            _hash = schemaHash.ToArray();
            if (types == null)
            {
                throw new ArgumentNullException(nameof(types));
            }

            var sorted = (SchemaType[])types.Clone();
            var names = new HashSet<string>(StringComparer.Ordinal);
            var stateTypes = new HashSet<Type>();
            foreach (SchemaType type in sorted)
            {
                if (type == null)
                {
                    throw new ArgumentException("a schema type is null", nameof(types));
                }

                if (!_byId.TryAdd(type.Id, type))
                {
                    throw new ArgumentException("two types have the type ID " + type.Id, nameof(types));
                }

                if (!names.Add(type.Name))
                {
                    throw new ArgumentException("duplicate wire name " + type.Name, nameof(types));
                }

                // StateMirror looks up both tables and singletons by CLR type.
                if ((type.Kind == SchemaKind.Component || type.Kind == SchemaKind.Singleton) &&
                    !stateTypes.Add(type.ClrType))
                {
                    throw new ArgumentException("ambiguous state type " + type.ClrType, nameof(types));
                }
            }

            Array.Sort(sorted, (x, y) => x.Id.CompareTo(y.Id));
            Types = Array.AsReadOnly(sorted);
        }

        /// <summary>
        /// The protocol epoch. A shard serves a client only when the client's epoch equals its own.
        /// </summary>
        public uint ProtocolEpoch { get; }

        /// <summary>The schema hash: opaque bytes, compared for equality and nothing else.</summary>
        public ReadOnlySpan<byte> SchemaHash => _hash;

        /// <summary>Every type, in ascending type-ID order.</summary>
        public IReadOnlyList<SchemaType> Types { get; }

        /// <summary>Returns the type with the given type ID.</summary>
        public bool TryGet(uint id, out SchemaType type) => _byId.TryGetValue(id, out type!);
    }
}
