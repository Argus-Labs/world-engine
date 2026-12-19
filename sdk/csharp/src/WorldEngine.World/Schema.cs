using System;
using System.Collections.Generic;

namespace WorldEngine.World
{
    /// <summary>Decodes one value from a <see cref="MsgPackReader"/>.</summary>
    public delegate T WireReader<T>(ref MsgPackReader reader);

    /// <summary>Encodes one value into a <see cref="MsgPackWriter"/>.</summary>
    public delegate void WireWriter<T>(MsgPackWriter writer, in T value);

    /// <summary>Metadata for one client-facing store, command, or event type in a <see cref="WorldSchema"/>.</summary>
    public interface ITypeDescriptor
    {
        uint TypeId { get; }
        string Name { get; }
    }

    internal interface ISyncMapDescriptor : ITypeDescriptor
    {
        ISyncMapStore CreateStore();
    }

    internal interface ISyncVarDescriptor : ITypeDescriptor
    {
        ISyncVarStore CreateStore();
    }

    internal interface ISyncPlayerDescriptor : ITypeDescriptor
    {
        ISyncPlayerStore CreateStore();
    }

    internal interface IEventDescriptor : ITypeDescriptor
    {
        IEventDispatcher CreateStream();
    }

    /// <summary>Describes a replicated <c>world.SyncMap[K, V]</c>.</summary>
    public sealed class SyncMapType<TKey, TValue> : ISyncMapDescriptor
    {
        public SyncMapType(uint typeId, string name, WireReader<TKey> readKey, WireReader<TValue> readValue)
        {
            TypeId = typeId;
            Name = name ?? throw new ArgumentNullException(nameof(name));
            ReadKey = readKey ?? throw new ArgumentNullException(nameof(readKey));
            ReadValue = readValue ?? throw new ArgumentNullException(nameof(readValue));
        }

        public uint TypeId { get; }
        public string Name { get; }
        public WireReader<TKey> ReadKey { get; }
        public WireReader<TValue> ReadValue { get; }

        ISyncMapStore ISyncMapDescriptor.CreateStore() => new SyncMap<TKey, TValue>(this);
    }

    /// <summary>Describes a replicated <c>world.SyncVar[T]</c>.</summary>
    public sealed class SyncVarType<T> : ISyncVarDescriptor
    {
        public SyncVarType(uint typeId, string name, WireReader<T> readValue)
        {
            TypeId = typeId;
            Name = name ?? throw new ArgumentNullException(nameof(name));
            ReadValue = readValue ?? throw new ArgumentNullException(nameof(readValue));
        }

        public uint TypeId { get; }
        public string Name { get; }
        public WireReader<T> ReadValue { get; }

        ISyncVarStore ISyncVarDescriptor.CreateStore() => new SyncVar<T>(this);
    }

    /// <summary>Describes a per-player <c>world.SyncPlayer[T]</c>.</summary>
    public sealed class SyncPlayerType<T> : ISyncPlayerDescriptor
    {
        public SyncPlayerType(uint typeId, string name, WireReader<T> readValue)
        {
            TypeId = typeId;
            Name = name ?? throw new ArgumentNullException(nameof(name));
            ReadValue = readValue ?? throw new ArgumentNullException(nameof(readValue));
        }

        public uint TypeId { get; }
        public string Name { get; }
        public WireReader<T> ReadValue { get; }

        ISyncPlayerStore ISyncPlayerDescriptor.CreateStore() => new SyncPlayer<T>(this);
    }

    /// <summary>Describes a client-to-server <c>world.Command[T]</c>.</summary>
    public sealed class CommandType<T> : ITypeDescriptor
    {
        public CommandType(uint typeId, string name, WireReader<T> readValue, WireWriter<T> writeValue)
        {
            TypeId = typeId;
            Name = name ?? throw new ArgumentNullException(nameof(name));
            ReadValue = readValue ?? throw new ArgumentNullException(nameof(readValue));
            WriteValue = writeValue ?? throw new ArgumentNullException(nameof(writeValue));
        }

        public uint TypeId { get; }
        public string Name { get; }
        public WireReader<T> ReadValue { get; }
        public WireWriter<T> WriteValue { get; }
    }

    /// <summary>Describes a server-to-client <c>world.Event[T]</c>.</summary>
    public sealed class EventType<T> : IEventDescriptor
    {
        public EventType(uint typeId, string name, WireReader<T> readValue)
        {
            TypeId = typeId;
            Name = name ?? throw new ArgumentNullException(nameof(name));
            ReadValue = readValue ?? throw new ArgumentNullException(nameof(readValue));
        }

        public uint TypeId { get; }
        public string Name { get; }
        public WireReader<T> ReadValue { get; }

        IEventDispatcher IEventDescriptor.CreateStream() => new EventStream<T>(this);
    }

    /// <summary>
    /// Immutable client schema generated from <c>schema.json</c> by <c>world gen</c>.
    /// </summary>
    public sealed class WorldSchema
    {
        private readonly string[] _acceptedHashes;
        private readonly ITypeDescriptor[] _descriptors;
        private readonly Dictionary<uint, ITypeDescriptor> _byId;

        public WorldSchema(
            uint protocolVersion,
            string schemaHash,
            ulong schemaRevision,
            string[] acceptedHashes,
            ITypeDescriptor[] descriptors)
        {
            ProtocolVersion = protocolVersion;
            SchemaHash = schemaHash ?? throw new ArgumentNullException(nameof(schemaHash));
            SchemaRevision = schemaRevision;

            if (acceptedHashes == null)
            {
                throw new ArgumentNullException(nameof(acceptedHashes));
            }

            if (descriptors == null)
            {
                throw new ArgumentNullException(nameof(descriptors));
            }

            _acceptedHashes = acceptedHashes.Length == 0 ? Array.Empty<string>() : (string[])acceptedHashes.Clone();
            _descriptors = descriptors.Length == 0 ? Array.Empty<ITypeDescriptor>() : (ITypeDescriptor[])descriptors.Clone();
            _byId = new Dictionary<uint, ITypeDescriptor>(_descriptors.Length);

            for (int i = 0; i < _descriptors.Length; i++)
            {
                ITypeDescriptor desc = _descriptors[i] ?? throw new ArgumentException("Schema descriptors cannot contain null.", nameof(descriptors));
                if (_byId.ContainsKey(desc.TypeId))
                {
                    throw new ArgumentException("Duplicate TypeId " + desc.TypeId + " for " + desc.Name + ".", nameof(descriptors));
                }

                _byId.Add(desc.TypeId, desc);
            }
        }

        public uint ProtocolVersion { get; }
        public string SchemaHash { get; }
        public ulong SchemaRevision { get; }
        public IReadOnlyList<string> AcceptedHashes => _acceptedHashes;
        public IReadOnlyList<ITypeDescriptor> Descriptors => _descriptors;

        internal string[] AcceptedHashesArray => _acceptedHashes;

        public bool TryGetDescriptor(uint typeId, out ITypeDescriptor descriptor) => _byId.TryGetValue(typeId, out descriptor!);
    }
}
