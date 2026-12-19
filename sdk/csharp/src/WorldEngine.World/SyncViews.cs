using System;
using System.Collections;
using System.Collections.Generic;
using System.IO;

namespace WorldEngine.World
{
    /// <summary>How a row in a <see cref="SyncMap{TKey, TValue}"/> changed.</summary>
    public enum RowChange : byte
    {
        Insert = 0,
        Update = 1,
        Delete = 2,
    }

    internal interface ISyncMapStore
    {
        ITypeDescriptor Descriptor { get; }
        void ApplyUpserts(ReadOnlySpan<byte> sectionBytes, Action<Exception>? onError);
        void ApplyDeletes(ReadOnlySpan<byte> sectionBytes, Action<Exception>? onError);
        void Clear(bool notify, Action<Exception>? onError);
    }

    internal interface ISyncVarStore
    {
        ITypeDescriptor Descriptor { get; }
        void ApplyValue(ReadOnlySpan<byte> valueBytes, Action<Exception>? onError);
        void Clear();
    }

    internal interface ISyncPlayerStore
    {
        ITypeDescriptor Descriptor { get; }
        void ApplyValue(ReadOnlySpan<byte> valueBytes, Action<Exception>? onError);
        void Delete(Action<Exception>? onError);
        void Clear(bool notify, Action<Exception>? onError);
    }

    /// <summary>
    /// Client-side insertion-ordered mirror of one <c>world.SyncMap[K, V]</c>.
    /// Lookups, inserts, updates, and deletes are O(1) while iteration preserves exact insertion order.
    /// </summary>
    public sealed class SyncMap<TKey, TValue> : ISyncMapStore
    {
        private struct Slot
        {
            public TKey Key;
            public TValue Value;
            public int Prev;
            public int Next;
            public bool Occupied;
        }

        private readonly SyncMapType<TKey, TValue> _type;
        private readonly Dictionary<TKey, int> _index = new Dictionary<TKey, int>();
        private Slot[] _slots = Array.Empty<Slot>();
        private int _slotUsed;
        private int _head = -1;
        private int _tail = -1;
        private int _freeHead = -1;
        private int _count;

        internal SyncMap(SyncMapType<TKey, TValue> type)
        {
            _type = type;
        }

        public SyncMapType<TKey, TValue> Type => _type;
        ITypeDescriptor ISyncMapStore.Descriptor => _type;

        /// <summary>Number of live entries in the map.</summary>
        public int Count => _count;

        /// <summary>Keys in insertion order. Allocates nothing when iterated with <c>foreach</c>.</summary>
        public KeyCollection Keys => new KeyCollection(this);

        /// <summary>Entries in insertion order. Allocates nothing when iterated with <c>foreach</c>.</summary>
        public EntryCollection Entries => new EntryCollection(this);

        /// <summary>Raised after a row is inserted, updated, or deleted.</summary>
        public event Action<TKey, RowChange>? Changed;

        public TValue this[TKey key]
        {
            get
            {
                if (!TryGet(key, out TValue value))
                {
                    throw new KeyNotFoundException(_type.Name + " has no entry for key.");
                }

                return value;
            }
        }

        public bool ContainsKey(TKey key) => _index.ContainsKey(key);

        public bool TryGet(TKey key, out TValue value)
        {
            if (_index.TryGetValue(key, out int slot))
            {
                value = _slots[slot].Value;
                return true;
            }

            value = default!;
            return false;
        }

        internal void Upsert(TKey key, TValue value, Action<Exception>? onError = null)
        {
            if (_index.TryGetValue(key, out int existing))
            {
                _slots[existing].Value = value;
                NotifyChanged(key, RowChange.Update, onError);
                return;
            }

            int slot = AllocateSlot();
            _slots[slot].Key = key;
            _slots[slot].Value = value;
            _slots[slot].Prev = _tail;
            _slots[slot].Next = -1;
            _slots[slot].Occupied = true;

            if (_tail >= 0)
            {
                _slots[_tail].Next = slot;
            }
            else
            {
                _head = slot;
            }

            _tail = slot;
            _index.Add(key, slot);
            _count++;

            NotifyChanged(key, RowChange.Insert, onError);
        }

        internal void Delete(TKey key, Action<Exception>? onError = null)
        {
            if (!_index.TryGetValue(key, out int slot))
            {
                return;
            }

            UnlinkSlot(slot);
            _index.Remove(key);
            _count--;

            NotifyChanged(key, RowChange.Delete, onError);
        }

        private void NotifyChanged(TKey key, RowChange change, Action<Exception>? onError)
        {
            Action<TKey, RowChange>? handlers = Changed;
            if (handlers == null)
            {
                return;
            }

            try
            {
                handlers(key, change);
            }
            catch (Exception ex)
            {
                onError?.Invoke(ex);
            }
        }

        void ISyncMapStore.ApplyUpserts(ReadOnlySpan<byte> sectionBytes, Action<Exception>? onError)
        {
            var r = new MsgPackReader(sectionBytes);
            int rows = r.ReadArrayHeader();
            for (int i = 0; i < rows; i++)
            {
                int pair = r.ReadArrayHeader();
                if (pair < 2)
                {
                    throw new InvalidDataException("SyncMap upsert row must contain [key, value].");
                }

                TKey key = _type.ReadKey(ref r);
                TValue value = _type.ReadValue(ref r);
                for (int extra = 2; extra < pair; extra++)
                {
                    r.Skip();
                }

                Upsert(key, value, onError);
            }
        }

        void ISyncMapStore.ApplyDeletes(ReadOnlySpan<byte> sectionBytes, Action<Exception>? onError)
        {
            var r = new MsgPackReader(sectionBytes);
            int keys = r.ReadArrayHeader();
            for (int i = 0; i < keys; i++)
            {
                TKey key = _type.ReadKey(ref r);
                Delete(key, onError);
            }
        }

        void ISyncMapStore.Clear(bool notify, Action<Exception>? onError)
        {
            if (_count == 0)
            {
                return;
            }

            if (!notify || Changed == null)
            {
                Array.Clear(_slots, 0, _slotUsed);
                _index.Clear();
                _slotUsed = 0;
                _head = -1;
                _tail = -1;
                _freeHead = -1;
                _count = 0;
                return;
            }

            while (_head >= 0)
            {
                int slot = _head;
                TKey key = _slots[slot].Key;
                UnlinkSlot(slot);
                _index.Remove(key);
                _count--;
                NotifyChanged(key, RowChange.Delete, onError);
            }

            _slotUsed = 0;
            _freeHead = -1;
        }

        private int AllocateSlot()
        {
            if (_freeHead >= 0)
            {
                int slot = _freeHead;
                _freeHead = _slots[slot].Next;
                return slot;
            }

            if (_slotUsed == _slots.Length)
            {
                int nextCap = _slots.Length == 0 ? 16 : _slots.Length * 2;
                Array.Resize(ref _slots, nextCap);
            }

            return _slotUsed++;
        }

        private void UnlinkSlot(int slot)
        {
            int prev = _slots[slot].Prev;
            int next = _slots[slot].Next;

            if (prev >= 0)
            {
                _slots[prev].Next = next;
            }
            else
            {
                _head = next;
            }

            if (next >= 0)
            {
                _slots[next].Prev = prev;
            }
            else
            {
                _tail = prev;
            }

            _slots[slot].Key = default!;
            _slots[slot].Value = default!;
            _slots[slot].Prev = -1;
            _slots[slot].Next = _freeHead;
            _slots[slot].Occupied = false;
            _freeHead = slot;
        }

        /// <summary>Zero-allocation insertion-ordered key view.</summary>
        public readonly struct KeyCollection : IReadOnlyCollection<TKey>
        {
            private readonly SyncMap<TKey, TValue> _map;

            internal KeyCollection(SyncMap<TKey, TValue> map) => _map = map;

            public int Count => _map._count;

            public KeyEnumerator GetEnumerator() => new KeyEnumerator(_map);

            IEnumerator<TKey> IEnumerable<TKey>.GetEnumerator() => Boxed();

            IEnumerator IEnumerable.GetEnumerator() => Boxed();

            private IEnumerator<TKey> Boxed()
            {
                int cur = _map._head;
                while (cur >= 0)
                {
                    yield return _map._slots[cur].Key;
                    cur = _map._slots[cur].Next;
                }
            }
        }

        public struct KeyEnumerator
        {
            private readonly SyncMap<TKey, TValue> _map;
            private int _next;
            private TKey _current;

            internal KeyEnumerator(SyncMap<TKey, TValue> map)
            {
                _map = map;
                _next = map._head;
                _current = default!;
            }

            public TKey Current => _current;

            public bool MoveNext()
            {
                if (_next < 0)
                {
                    return false;
                }

                _current = _map._slots[_next].Key;
                _next = _map._slots[_next].Next;
                return true;
            }
        }

        /// <summary>Zero-allocation insertion-ordered entry view.</summary>
        public readonly struct EntryCollection : IReadOnlyCollection<KeyValuePair<TKey, TValue>>
        {
            private readonly SyncMap<TKey, TValue> _map;

            internal EntryCollection(SyncMap<TKey, TValue> map) => _map = map;

            public int Count => _map._count;

            public EntryEnumerator GetEnumerator() => new EntryEnumerator(_map);

            IEnumerator<KeyValuePair<TKey, TValue>> IEnumerable<KeyValuePair<TKey, TValue>>.GetEnumerator() => Boxed();

            IEnumerator IEnumerable.GetEnumerator() => Boxed();

            private IEnumerator<KeyValuePair<TKey, TValue>> Boxed()
            {
                int cur = _map._head;
                while (cur >= 0)
                {
                    yield return new KeyValuePair<TKey, TValue>(_map._slots[cur].Key, _map._slots[cur].Value);
                    cur = _map._slots[cur].Next;
                }
            }
        }

        public struct EntryEnumerator
        {
            private readonly SyncMap<TKey, TValue> _map;
            private int _next;
            private KeyValuePair<TKey, TValue> _current;

            internal EntryEnumerator(SyncMap<TKey, TValue> map)
            {
                _map = map;
                _next = map._head;
                _current = default;
            }

            public KeyValuePair<TKey, TValue> Current => _current;

            public bool MoveNext()
            {
                if (_next < 0)
                {
                    return false;
                }

                _current = new KeyValuePair<TKey, TValue>(_map._slots[_next].Key, _map._slots[_next].Value);
                _next = _map._slots[_next].Next;
                return true;
            }
        }
    }

    /// <summary>Client-side mirror of one singleton <c>world.SyncVar[T]</c>.</summary>
    public sealed class SyncVar<T> : ISyncVarStore
    {
        private readonly SyncVarType<T> _type;
        private T _value = default!;

        internal SyncVar(SyncVarType<T> type)
        {
            _type = type;
        }

        public SyncVarType<T> Type => _type;
        ITypeDescriptor ISyncVarStore.Descriptor => _type;

        /// <summary>True once a baseline or tick has populated this variable.</summary>
        public bool HasValue { get; private set; }

        /// <summary>The latest value. Throws <see cref="InvalidOperationException"/> before the first baseline.</summary>
        public T Value => HasValue ? _value : throw new InvalidOperationException(_type.Name + " has no value yet.");

        /// <summary>Raised whenever this variable receives a value from a baseline or tick.</summary>
        public event Action<T>? Changed;

        public bool TryGet(out T value)
        {
            if (HasValue)
            {
                value = _value;
                return true;
            }

            value = default!;
            return false;
        }

        void ISyncVarStore.ApplyValue(ReadOnlySpan<byte> valueBytes, Action<Exception>? onError)
        {
            var r = new MsgPackReader(valueBytes);
            _value = _type.ReadValue(ref r);
            HasValue = true;
            Action<T>? handlers = Changed;
            if (handlers != null)
            {
                try
                {
                    handlers(_value);
                }
                catch (Exception ex)
                {
                    onError?.Invoke(ex);
                }
            }
        }

        void ISyncVarStore.Clear()
        {
            HasValue = false;
            _value = default!;
        }
    }

    /// <summary>Client-side mirror of this player's private <c>world.SyncPlayer[T]</c> value.</summary>
    public sealed class SyncPlayer<T> : ISyncPlayerStore
    {
        private readonly SyncPlayerType<T> _type;
        private T _value = default!;

        internal SyncPlayer(SyncPlayerType<T> type)
        {
            _type = type;
        }

        public SyncPlayerType<T> Type => _type;
        ITypeDescriptor ISyncPlayerStore.Descriptor => _type;

        /// <summary>True when this player currently has a value.</summary>
        public bool HasValue { get; private set; }

        /// <summary>The latest value. Throws <see cref="InvalidOperationException"/> when <see cref="HasValue"/> is false.</summary>
        public T Value => HasValue ? _value : throw new InvalidOperationException(_type.Name + " has no value for this player.");

        /// <summary>Raised with <c>true</c> on upsert and <c>false</c> on delete.</summary>
        public event Action<bool>? Changed;

        public bool TryGet(out T value)
        {
            if (HasValue)
            {
                value = _value;
                return true;
            }

            value = default!;
            return false;
        }

        void ISyncPlayerStore.ApplyValue(ReadOnlySpan<byte> valueBytes, Action<Exception>? onError)
        {
            var r = new MsgPackReader(valueBytes);
            _value = _type.ReadValue(ref r);
            HasValue = true;
            NotifyChanged(true, onError);
        }

        void ISyncPlayerStore.Delete(Action<Exception>? onError)
        {
            if (!HasValue)
            {
                return;
            }

            HasValue = false;
            _value = default!;
            NotifyChanged(false, onError);
        }

        void ISyncPlayerStore.Clear(bool notify, Action<Exception>? onError)
        {
            if (!HasValue)
            {
                return;
            }

            HasValue = false;
            _value = default!;
            if (notify)
            {
                NotifyChanged(false, onError);
            }
        }

        private void NotifyChanged(bool present, Action<Exception>? onError)
        {
            Action<bool>? handlers = Changed;
            if (handlers == null)
            {
                return;
            }

            try
            {
                handlers(present);
            }
            catch (Exception ex)
            {
                onError?.Invoke(ex);
            }
        }
    }
}
