using System;
using System.Collections;
using System.Collections.Generic;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// A read-only list, as the shard's <c>cardinal.List[T]</c> and its fixed-length arrays. The
    /// default value is the empty list.
    /// </summary>
    public readonly struct CardinalList<T> : IReadOnlyList<T>
    {
        private readonly T[]? _items;

        /// <summary>
        /// Wraps <paramref name="items"/> without copying it. The caller must not write to the array
        /// afterwards.
        /// </summary>
        public CardinalList(T[]? items)
        {
            _items = items == null || items.Length == 0 ? null : items;
        }

        /// <summary>The empty list.</summary>
        public static CardinalList<T> Empty => default;

        public int Count => _items == null ? 0 : _items.Length;

        public T this[int index]
        {
            get
            {
                if (_items == null)
                {
                    throw new ArgumentOutOfRangeException(nameof(index));
                }

                return _items[index];
            }
        }

        /// <summary>The elements, without a copy.</summary>
        public ReadOnlySpan<T> AsSpan() => _items;

        /// <summary>A copy of the elements.</summary>
        public T[] ToArray() => _items == null ? Array.Empty<T>() : (T[])_items.Clone();

        public Enumerator GetEnumerator() => new Enumerator(_items);

        IEnumerator<T> IEnumerable<T>.GetEnumerator() => new Boxed(_items);

        IEnumerator IEnumerable.GetEnumerator() => new Boxed(_items);

        /// <summary>Walks the list without allocating.</summary>
        public struct Enumerator
        {
            private readonly T[]? _items;
            private int _index;

            internal Enumerator(T[]? items)
            {
                _items = items;
                _index = -1;
            }

            public T Current => _items![_index];

            public bool MoveNext() => _items != null && ++_index < _items.Length;
        }

        private sealed class Boxed : IEnumerator<T>
        {
            private readonly T[]? _items;
            private int _index = -1;

            internal Boxed(T[]? items)
            {
                _items = items;
            }

            public T Current => _items![_index];

            object? IEnumerator.Current => Current;

            public bool MoveNext() => _items != null && ++_index < _items.Length;

            public void Reset() => _index = -1;

            public void Dispose()
            {
            }
        }
    }

    /// <summary>Builds <see cref="CardinalList{T}"/> values.</summary>
    public static class CardinalList
    {
        /// <summary>Returns a list holding a copy of <paramref name="items"/>.</summary>
        public static CardinalList<T> Of<T>(params T[] items)
        {
            return new CardinalList<T>(items == null || items.Length == 0 ? null : (T[])items.Clone());
        }

        /// <summary>Returns a list holding a copy of <paramref name="items"/>.</summary>
        public static CardinalList<T> From<T>(IEnumerable<T> items)
        {
            return new CardinalList<T>(new List<T>(items).ToArray());
        }

        /// <summary>Returns a list of <paramref name="count"/> elements, each <paramref name="value"/>.</summary>
        public static CardinalList<T> Repeat<T>(T value, int count)
        {
            if (count <= 0)
            {
                return default;
            }

            var items = new T[count];
            for (int i = 0; i < items.Length; i++)
            {
                items[i] = value;
            }

            return new CardinalList<T>(items);
        }
    }
}
