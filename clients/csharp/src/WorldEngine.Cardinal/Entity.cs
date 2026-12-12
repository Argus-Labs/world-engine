using System;
using System.Collections.Generic;
using System.Globalization;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// The ID of an entity: <c>index &lt;&lt; 32 | generation</c>, all 64 bits, always. Generations
    /// start at 1, so the zero value names no entity.
    /// </summary>
    /// <remarks>
    /// There is no conversion to or from a narrower integer, implicit or explicit: an entity cut to
    /// 32 bits loses its index. In JSON and in <see cref="ToString"/> an entity is the decimal form
    /// of <see cref="Value"/>.
    /// </remarks>
    public readonly struct Entity : IEquatable<Entity>, IComparable<Entity>
    {
        /// <summary>The whole ID.</summary>
        public readonly ulong Value;

        public Entity(ulong value)
        {
            Value = value;
        }

        public Entity(uint index, uint generation)
        {
            Value = ((ulong)index << 32) | generation;
        }

        /// <summary>The zero value, which names no entity.</summary>
        public static Entity None => default;

        /// <summary>The slot the entity occupies. A slot is reused, with a new generation.</summary>
        public uint Index => (uint)(Value >> 32);

        /// <summary>Which use of its slot the entity is. It starts at 1.</summary>
        public uint Generation => (uint)Value;

        /// <summary>Whether this is the zero value.</summary>
        public bool IsNone => Value == 0;

        public bool Equals(Entity other) => Value == other.Value;

        public override bool Equals(object? obj) => obj is Entity other && Value == other.Value;

        // The two words are mixed, so that entities that differ only in one of them spread out.
        public override int GetHashCode() => unchecked((int)((Value * 0x9E3779B97F4A7C15UL) >> 32));

        public int CompareTo(Entity other) => Value.CompareTo(other.Value);

        public static bool operator ==(Entity a, Entity b) => a.Value == b.Value;

        public static bool operator !=(Entity a, Entity b) => a.Value != b.Value;

        /// <summary>The decimal form of <see cref="Value"/>, which is also the entity's JSON form.</summary>
        public override string ToString() => Value.ToString(CultureInfo.InvariantCulture);

        /// <summary>Reads the decimal form <see cref="ToString"/> writes.</summary>
        public static bool TryParse(string? text, out Entity entity)
        {
            bool ok = ulong.TryParse(text, NumberStyles.None, CultureInfo.InvariantCulture, out ulong value);
            entity = new Entity(value);
            return ok;
        }

        /// <summary>Reads the decimal form <see cref="ToString"/> writes.</summary>
        public static Entity Parse(string text)
        {
            if (!TryParse(text, out Entity entity))
            {
                throw new FormatException("not an entity ID: " + text);
            }

            return entity;
        }
    }

    /// <summary>
    /// Compares entities without boxing. Collections keyed by <see cref="Entity"/> take it
    /// explicitly, so that no runtime has to build a default comparer for the struct.
    /// </summary>
    public sealed class EntityComparer : IEqualityComparer<Entity>, IComparer<Entity>
    {
        public static readonly EntityComparer Instance = new EntityComparer();

        private EntityComparer()
        {
        }

        public bool Equals(Entity x, Entity y) => x.Value == y.Value;

        public int GetHashCode(Entity obj) => obj.GetHashCode();

        public int Compare(Entity x, Entity y) => x.Value.CompareTo(y.Value);
    }
}
