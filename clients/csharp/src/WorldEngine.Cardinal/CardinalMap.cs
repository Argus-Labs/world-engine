using System;
using System.Collections;
using System.Collections.Generic;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// A read-only lookup table, as the shard's <c>cardinal.Map[K, V]</c>. Entries are held in
    /// ascending key order, which is the order the shard writes and iterates them in. The default
    /// value is the empty map.
    /// </summary>
    /// <remarks>
    /// K is one of the key types the wire has: <c>int</c>, <c>long</c>, <c>uint</c>, <c>ulong</c>,
    /// <c>string</c>, <see cref="Entity"/> or <see cref="Fixed"/>. Strings order by their UTF-8
    /// bytes, as Go orders them.
    /// </remarks>
    public readonly struct CardinalMap<TKey, TValue> : IReadOnlyCollection<KeyValuePair<TKey, TValue>>
    {
        private readonly TKey[]? _keys;
        private readonly TValue[]? _values;

        private CardinalMap(TKey[] keys, TValue[] values)
        {
            _keys = keys;
            _values = values;
        }

        /// <summary>The empty map.</summary>
        public static CardinalMap<TKey, TValue> Empty => default;

        public int Count => _keys == null ? 0 : _keys.Length;

        /// <summary>The keys in ascending order, without a copy.</summary>
        public ReadOnlySpan<TKey> Keys => _keys;

        /// <summary>The values in the order of their keys, without a copy.</summary>
        public ReadOnlySpan<TValue> Values => _values;

        public TValue this[TKey key]
        {
            get
            {
                if (!TryGetValue(key, out TValue value))
                {
                    throw new KeyNotFoundException();
                }

                return value;
            }
        }

        public bool ContainsKey(TKey key) => Find(key) >= 0;

        public bool TryGetValue(TKey key, out TValue value)
        {
            int at = Find(key);
            if (at < 0)
            {
                value = default!;
                return false;
            }

            value = _values![at];
            return true;
        }

        private int Find(TKey key)
        {
            if (_keys == null)
            {
                return -1;
            }

            return Array.BinarySearch(_keys, 0, _keys.Length, key, KeyOrder<TKey>.Comparer);
        }

        /// <summary>
        /// Builds a map from the entries of a decoded payload. It takes the arrays as its own. The
        /// shard writes entries in ascending key order; any other order is sorted, and of two
        /// entries with one key the later wins, as protobuf has it.
        /// </summary>
        public static CardinalMap<TKey, TValue> FromWire(TKey[] keys, TValue[] values)
        {
            if (keys.Length != values.Length)
            {
                throw new ArgumentException("a map needs as many values as keys");
            }

            if (keys.Length == 0)
            {
                return default;
            }

            IComparer<TKey> order = KeyOrder<TKey>.Comparer;
            bool ascending = true;
            for (int i = 1; i < keys.Length; i++)
            {
                if (order.Compare(keys[i - 1], keys[i]) >= 0)
                {
                    ascending = false;
                    break;
                }
            }

            return ascending ? new CardinalMap<TKey, TValue>(keys, values) : Sorted(keys, values, order);
        }

        private static CardinalMap<TKey, TValue> Sorted(TKey[] keys, TValue[] values, IComparer<TKey> order)
        {
            // A stable order over the entries, so that of two equal keys the later stays later.
            var at = new int[keys.Length];
            for (int i = 0; i < at.Length; i++)
            {
                at[i] = i;
            }

            Array.Sort(at, (x, y) =>
            {
                int c = order.Compare(keys[x], keys[y]);
                return c != 0 ? c : x.CompareTo(y);
            });

            var outKeys = new List<TKey>(keys.Length);
            var outValues = new List<TValue>(keys.Length);
            for (int i = 0; i < at.Length; i++)
            {
                bool lastOfKey = i == at.Length - 1 || order.Compare(keys[at[i]], keys[at[i + 1]]) != 0;
                if (lastOfKey)
                {
                    outKeys.Add(keys[at[i]]);
                    outValues.Add(values[at[i]]);
                }
            }

            return new CardinalMap<TKey, TValue>(outKeys.ToArray(), outValues.ToArray());
        }

        public Enumerator GetEnumerator() => new Enumerator(_keys, _values);

        IEnumerator<KeyValuePair<TKey, TValue>> IEnumerable<KeyValuePair<TKey, TValue>>.GetEnumerator() => Boxed();

        IEnumerator IEnumerable.GetEnumerator() => Boxed();

        private IEnumerator<KeyValuePair<TKey, TValue>> Boxed()
        {
            for (int i = 0; i < Count; i++)
            {
                yield return new KeyValuePair<TKey, TValue>(_keys![i], _values![i]);
            }
        }

        /// <summary>Walks the entries in key order without allocating.</summary>
        public struct Enumerator
        {
            private readonly TKey[]? _keys;
            private readonly TValue[]? _values;
            private int _index;

            internal Enumerator(TKey[]? keys, TValue[]? values)
            {
                _keys = keys;
                _values = values;
                _index = -1;
            }

            public KeyValuePair<TKey, TValue> Current => new KeyValuePair<TKey, TValue>(_keys![_index], _values![_index]);

            public bool MoveNext() => _keys != null && ++_index < _keys.Length;
        }
    }

    /// <summary>Builds <see cref="CardinalMap{TKey, TValue}"/> values.</summary>
    public static class CardinalMap
    {
        /// <summary>Returns a map holding the given entries. Of two entries with one key the later wins.</summary>
        public static CardinalMap<TKey, TValue> From<TKey, TValue>(IEnumerable<KeyValuePair<TKey, TValue>> entries)
        {
            var keys = new List<TKey>();
            var values = new List<TValue>();
            foreach (KeyValuePair<TKey, TValue> entry in entries)
            {
                keys.Add(entry.Key);
                values.Add(entry.Value);
            }

            return CardinalMap<TKey, TValue>.FromWire(keys.ToArray(), values.ToArray());
        }
    }

    /// <summary>
    /// The order of map keys of type <typeparamref name="TKey"/>. Each comparer is a class written
    /// out below, so that no runtime has to build one for a struct key.
    /// </summary>
    internal static class KeyOrder<TKey>
    {
        internal static readonly IComparer<TKey> Comparer = Pick();

        private static IComparer<TKey> Pick()
        {
            object? order = null;
            if (typeof(TKey) == typeof(string))
            {
                order = StringOrder.Instance;
            }
            else if (typeof(TKey) == typeof(int))
            {
                order = Int32Order.Instance;
            }
            else if (typeof(TKey) == typeof(long))
            {
                order = Int64Order.Instance;
            }
            else if (typeof(TKey) == typeof(uint))
            {
                order = UInt32Order.Instance;
            }
            else if (typeof(TKey) == typeof(ulong))
            {
                order = UInt64Order.Instance;
            }
            else if (typeof(TKey) == typeof(Entity))
            {
                order = EntityComparer.Instance;
            }
            else if (typeof(TKey) == typeof(Fixed))
            {
                order = FixedOrder.Instance;
            }

            if (order is IComparer<TKey> typed)
            {
                return typed;
            }

            throw new NotSupportedException(typeof(TKey) + " cannot be the key of a CardinalMap");
        }
    }

    internal sealed class Int32Order : IComparer<int>
    {
        internal static readonly Int32Order Instance = new Int32Order();

        public int Compare(int x, int y) => x.CompareTo(y);
    }

    internal sealed class Int64Order : IComparer<long>
    {
        internal static readonly Int64Order Instance = new Int64Order();

        public int Compare(long x, long y) => x.CompareTo(y);
    }

    internal sealed class UInt32Order : IComparer<uint>
    {
        internal static readonly UInt32Order Instance = new UInt32Order();

        public int Compare(uint x, uint y) => x.CompareTo(y);
    }

    internal sealed class UInt64Order : IComparer<ulong>
    {
        internal static readonly UInt64Order Instance = new UInt64Order();

        public int Compare(ulong x, ulong y) => x.CompareTo(y);
    }

    internal sealed class FixedOrder : IComparer<Fixed>
    {
        internal static readonly FixedOrder Instance = new FixedOrder();

        public int Compare(Fixed x, Fixed y) => x.Raw.CompareTo(y.Raw);
    }

    /// <summary>
    /// Orders strings by their UTF-8 bytes, which is the order of their code points and the order
    /// Go compares strings in. Ordinal comparison of UTF-16 differs from it for surrogate pairs.
    /// </summary>
    internal sealed class StringOrder : IComparer<string>
    {
        internal static readonly StringOrder Instance = new StringOrder();

        public int Compare(string? x, string? y)
        {
            x ??= "";
            y ??= "";

            int n = Math.Min(x.Length, y.Length);
            for (int i = 0; i < n; i++)
            {
                char a = x[i];
                char b = y[i];
                if (a == b)
                {
                    continue;
                }

                // Surrogates (U+D800 to U+DFFF) encode code points above U+FFFF, so they sort after
                // the rest of the upper range.
                if (a >= 0xD800 && b >= 0xD800)
                {
                    a = Fix(a);
                    b = Fix(b);
                }

                return a.CompareTo(b);
            }

            return x.Length.CompareTo(y.Length);
        }

        private static char Fix(char c) => (char)(c >= 0xE000 ? c - 0x800 : c + 0x2000);
    }
}
