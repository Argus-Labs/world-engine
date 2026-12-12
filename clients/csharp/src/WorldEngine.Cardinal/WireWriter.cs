using System;
using System.Buffers.Binary;
using System.Text;

namespace WorldEngine.Cardinal
{
    /// <summary>
    /// Writes protobuf wire bytes the way the shard's own encoder does, so that a value encodes to
    /// the same bytes on both sides. Generated writers drive it.
    /// </summary>
    /// <remarks>
    /// There are three families, as in the Go encoder. <c>Append*</c> writes a field of a message
    /// and writes nothing when the value is zero. <c>Put*</c> writes a field whatever its value: an
    /// element of a repeated field keeps its place, and a map entry always carries its key and
    /// value. <c>Pack*</c> writes one element of a packed field, with no tag.
    /// </remarks>
    public sealed class WireWriter
    {
        /// <summary>The bits of the one NaN the wire carries, for each width.</summary>
        internal const int CanonicalNaN32 = 0x7fc00000;

        internal const long CanonicalNaN64 = 0x7ff8000000000000;

        private byte[] _buffer;
        private int _length;

        public WireWriter()
            : this(256)
        {
        }

        public WireWriter(int capacity)
        {
            _buffer = new byte[Math.Max(capacity, 16)];
        }

        /// <summary>How many bytes have been written.</summary>
        public int Length => _length;

        /// <summary>The bytes written so far. The span is valid until the next write.</summary>
        public ReadOnlySpan<byte> Written => new ReadOnlySpan<byte>(_buffer, 0, _length);

        /// <summary>Forgets what was written, and keeps the buffer.</summary>
        public void Reset() => _length = 0;

        private Span<byte> Reserve(int n)
        {
            if (_length + n > _buffer.Length)
            {
                Array.Resize(ref _buffer, Math.Max(_buffer.Length * 2, _length + n));
            }

            var span = new Span<byte>(_buffer, _length, n);
            _length += n;
            return span;
        }

        private static int VarintSize(ulong value)
        {
            int size = 1;
            while (value >= 0x80)
            {
                value >>= 7;
                size++;
            }

            return size;
        }

        private void Varint(ulong value)
        {
            Span<byte> span = Reserve(VarintSize(value));
            int i = 0;
            while (value >= 0x80)
            {
                span[i++] = (byte)(value | 0x80);
                value >>= 7;
            }

            span[i] = (byte)value;
        }

        private void Tag(uint field, WireType type) => Varint(((ulong)field << 3) | (uint)type);

        private static int TagSize(uint field) => VarintSize((ulong)field << 3);

        private void Fixed32(uint value) => BinaryPrimitives.WriteUInt32LittleEndian(Reserve(4), value);

        private void Fixed64(ulong value) => BinaryPrimitives.WriteUInt64LittleEndian(Reserve(8), value);

        private static ulong ZigZag(long value) => unchecked((ulong)((value << 1) ^ (value >> 63)));

        private static uint Bits(float value)
        {
            return unchecked((uint)(float.IsNaN(value) ? CanonicalNaN32 : BitConverter.SingleToInt32Bits(value)));
        }

        private static ulong Bits(double value)
        {
            return unchecked((ulong)(double.IsNaN(value) ? CanonicalNaN64 : BitConverter.DoubleToInt64Bits(value)));
        }

        // Varint fields.

        public void AppendBool(uint field, bool value)
        {
            if (value)
            {
                PutBool(field, value);
            }
        }

        public void PutBool(uint field, bool value)
        {
            Tag(field, WireType.Varint);
            Varint(value ? 1UL : 0UL);
        }

        public void PackBool(bool value) => Varint(value ? 1UL : 0UL);

        public void AppendSInt32(uint field, int value)
        {
            if (value != 0)
            {
                PutSInt64(field, value);
            }
        }

        public void PutSInt32(uint field, int value) => PutSInt64(field, value);

        public void PackSInt32(int value) => Varint(ZigZag(value));

        public void AppendSInt64(uint field, long value)
        {
            if (value != 0)
            {
                PutSInt64(field, value);
            }
        }

        public void PutSInt64(uint field, long value)
        {
            Tag(field, WireType.Varint);
            Varint(ZigZag(value));
        }

        public void PackSInt64(long value) => Varint(ZigZag(value));

        public void AppendUInt32(uint field, uint value)
        {
            if (value != 0)
            {
                PutUInt64(field, value);
            }
        }

        public void PutUInt32(uint field, uint value) => PutUInt64(field, value);

        public void PackUInt32(uint value) => Varint(value);

        public void AppendUInt64(uint field, ulong value)
        {
            if (value != 0)
            {
                PutUInt64(field, value);
            }
        }

        public void PutUInt64(uint field, ulong value)
        {
            Tag(field, WireType.Varint);
            Varint(value);
        }

        public void PackUInt64(ulong value) => Varint(value);

        // Fixed-width fields. A float travels by its bits, so negative zero is written.

        public void AppendFloat(uint field, float value)
        {
            if (Bits(value) != 0)
            {
                PutFloat(field, value);
            }
        }

        public void PutFloat(uint field, float value)
        {
            Tag(field, WireType.Fixed32);
            Fixed32(Bits(value));
        }

        public void PackFloat(float value) => Fixed32(Bits(value));

        public void AppendDouble(uint field, double value)
        {
            if (Bits(value) != 0)
            {
                PutDouble(field, value);
            }
        }

        public void PutDouble(uint field, double value)
        {
            Tag(field, WireType.Fixed64);
            Fixed64(Bits(value));
        }

        public void PackDouble(double value) => Fixed64(Bits(value));

        public void AppendEntity(uint field, Entity value)
        {
            if (value.Value != 0)
            {
                PutEntity(field, value);
            }
        }

        public void PutEntity(uint field, Entity value)
        {
            Tag(field, WireType.Fixed64);
            Fixed64(value.Value);
        }

        public void PackEntity(Entity value) => Fixed64(value.Value);

        public void AppendFixed(uint field, Fixed value)
        {
            if (value.Raw != 0)
            {
                PutFixed(field, value);
            }
        }

        public void PutFixed(uint field, Fixed value)
        {
            Tag(field, WireType.Fixed64);
            Fixed64(unchecked((ulong)value.Raw));
        }

        public void PackFixed(Fixed value) => Fixed64(unchecked((ulong)value.Raw));

        // Length-delimited fields.

        public void AppendString(uint field, string? value)
        {
            if (!string.IsNullOrEmpty(value))
            {
                PutString(field, value);
            }
        }

        public void PutString(uint field, string? value)
        {
            value ??= "";
            int size = Encoding.UTF8.GetByteCount(value);
            Tag(field, WireType.LengthDelimited);
            Varint((ulong)size);
            Encoding.UTF8.GetBytes(value, Reserve(size));
        }

        /// <summary>Writes a bytes field holding a list of bytes, or nothing when the list is empty.</summary>
        public void AppendBytes(uint field, ReadOnlySpan<byte> value)
        {
            if (!value.IsEmpty)
            {
                PutBytes(field, value);
            }
        }

        public void PutBytes(uint field, ReadOnlySpan<byte> value)
        {
            Tag(field, WireType.LengthDelimited);
            Varint((ulong)value.Length);
            value.CopyTo(Reserve(value.Length));
        }

        /// <summary>
        /// Writes a bytes field holding a byte array of <paramref name="length"/> bytes, or nothing
        /// when every byte is zero.
        /// </summary>
        public void AppendByteArray(uint field, ReadOnlySpan<byte> value, int length)
        {
            if (!AllZero(CheckArray(value.Length, length) ? value : default))
            {
                PutBytes(field, value);
            }
        }

        /// <summary>
        /// Writes a bytes field holding a byte array. An array whose bytes are all zero is written
        /// as an empty value, which is how a zero element keeps its place.
        /// </summary>
        public void PutByteArray(uint field, ReadOnlySpan<byte> value, int length)
        {
            CheckArray(value.Length, length);
            PutBytes(field, AllZero(value) ? default : value);
        }

        /// <summary>
        /// Checks that an array value has no elements, which reads as all zero, or exactly as many
        /// as the array holds. It reports whether there are any.
        /// </summary>
        public static bool CheckArray(int got, int want)
        {
            if (got != 0 && got != want)
            {
                throw new ArgumentException("an array of " + want + " elements was given " + got);
            }

            return got != 0;
        }

        private static bool AllZero(ReadOnlySpan<byte> bytes)
        {
            for (int i = 0; i < bytes.Length; i++)
            {
                if (bytes[i] != 0)
                {
                    return false;
                }
            }

            return true;
        }

        /// <summary>
        /// Starts a length-delimited field: a nested message, a packed field, a map entry or the
        /// wrapper around a nested collection. It returns the position the body starts at, which the
        /// matching End call takes.
        /// </summary>
        public int BeginMessage(uint field)
        {
            Tag(field, WireType.LengthDelimited);

            // One byte is held for the length, which is enough for bodies under 128 bytes.
            Reserve(1);
            return _length;
        }

        /// <summary>
        /// Finishes the field <see cref="BeginMessage"/> started at <paramref name="start"/>. An
        /// empty body is kept: an element of a repeated field keeps its place.
        /// </summary>
        public void EndMessage(int start)
        {
            int size = _length - start;
            if (size < 0x80)
            {
                _buffer[start - 1] = (byte)size;
                return;
            }

            // The length needs more than the one byte held for it: move the body up to make room.
            int extra = VarintSize((ulong)size) - 1;
            Reserve(extra);
            Buffer.BlockCopy(_buffer, start, _buffer, start + extra, size);

            int at = start - 1;
            ulong rest = (ulong)size;
            while (rest >= 0x80)
            {
                _buffer[at++] = (byte)(rest | 0x80);
                rest >>= 7;
            }

            _buffer[at] = (byte)rest;
        }

        /// <summary>
        /// Finishes the field, and removes it altogether when its body is empty: a nested message
        /// whose fields are all zero is not written.
        /// </summary>
        public void EndField(uint field, int start)
        {
            if (_length == start)
            {
                _length = start - 1 - TagSize(field);
                return;
            }

            EndMessage(start);
        }

        /// <summary>
        /// Finishes a packed field holding an array, and removes it when every element is zero,
        /// which for every packed encoding is when every byte of the body is zero.
        /// </summary>
        public void EndPackedArray(uint field, int start)
        {
            if (AllZero(new ReadOnlySpan<byte>(_buffer, start, _length - start)))
            {
                _length = start - 1 - TagSize(field);
                return;
            }

            EndMessage(start);
        }

        /// <summary>
        /// Finishes an array of <paramref name="count"/> elements, each written as its own
        /// length-delimited field, the first starting at <paramref name="first"/>. It removes them
        /// all when every element is zero, which is when every one of them has an empty body.
        /// </summary>
        public void EndArray(uint field, int first, int count)
        {
            if (_length - first == count * (TagSize(field) + 1))
            {
                _length = first;
            }
        }
    }
}
