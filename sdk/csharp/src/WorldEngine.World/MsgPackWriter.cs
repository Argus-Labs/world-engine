using System;
using System.Buffers.Binary;
using System.Text;

namespace WorldEngine.World
{
    /// <summary>
    /// Reusable MessagePack writer backed by a growable byte array.
    /// Produces compact RFC MessagePack encodings with canonical quiet NaNs matching Go's world/msgpack.
    /// </summary>
    public sealed class MsgPackWriter
    {
        private const uint CanonicalNaN32 = 0x7fc00000u;
        private const ulong CanonicalNaN64 = 0x7ff8000000000000UL;

        private byte[] _buffer;
        private int _pos;

        public MsgPackWriter(int initialCapacity = 256)
        {
            if (initialCapacity < 0)
            {
                throw new ArgumentOutOfRangeException(nameof(initialCapacity));
            }

            _buffer = initialCapacity == 0 ? Array.Empty<byte>() : new byte[initialCapacity];
        }

        /// <summary>Bytes written since construction or the last <see cref="Reset"/>.</summary>
        public int WrittenCount => _pos;

        /// <summary>View of the written bytes without copying.</summary>
        public ReadOnlySpan<byte> WrittenSpan => new ReadOnlySpan<byte>(_buffer, 0, _pos);

        /// <summary>Memory view of the written bytes without copying.</summary>
        public ReadOnlyMemory<byte> WrittenMemory => new ReadOnlyMemory<byte>(_buffer, 0, _pos);

        /// <summary>Copies the written bytes into a fresh array.</summary>
        public byte[] ToArray()
        {
            if (_pos == 0)
            {
                return Array.Empty<byte>();
            }

            var copy = new byte[_pos];
            Buffer.BlockCopy(_buffer, 0, copy, 0, _pos);
            return copy;
        }

        /// <summary>Resets the write cursor to zero while retaining the underlying buffer.</summary>
        public void Reset() => _pos = 0;

        public void WriteNil()
        {
            Ensure(1);
            _buffer[_pos++] = 0xc0;
        }

        public void WriteBool(bool value)
        {
            Ensure(1);
            _buffer[_pos++] = value ? (byte)0xc3 : (byte)0xc2;
        }

        public void WriteUInt64(ulong value)
        {
            if (value <= 0x7f)
            {
                Ensure(1);
                _buffer[_pos++] = (byte)value;
            }
            else if (value <= byte.MaxValue)
            {
                Ensure(2);
                _buffer[_pos++] = 0xcc;
                _buffer[_pos++] = (byte)value;
            }
            else if (value <= ushort.MaxValue)
            {
                Ensure(3);
                _buffer[_pos++] = 0xcd;
                BinaryPrimitives.WriteUInt16BigEndian(_buffer.AsSpan(_pos, 2), (ushort)value);
                _pos += 2;
            }
            else if (value <= uint.MaxValue)
            {
                Ensure(5);
                _buffer[_pos++] = 0xce;
                BinaryPrimitives.WriteUInt32BigEndian(_buffer.AsSpan(_pos, 4), (uint)value);
                _pos += 4;
            }
            else
            {
                Ensure(9);
                _buffer[_pos++] = 0xcf;
                BinaryPrimitives.WriteUInt64BigEndian(_buffer.AsSpan(_pos, 8), value);
                _pos += 8;
            }
        }

        public void WriteInt64(long value)
        {
            if (value >= 0)
            {
                WriteUInt64((ulong)value);
                return;
            }

            if (value >= -32)
            {
                Ensure(1);
                _buffer[_pos++] = unchecked((byte)(sbyte)value);
            }
            else if (value >= sbyte.MinValue)
            {
                Ensure(2);
                _buffer[_pos++] = 0xd0;
                _buffer[_pos++] = unchecked((byte)(sbyte)value);
            }
            else if (value >= short.MinValue)
            {
                Ensure(3);
                _buffer[_pos++] = 0xd1;
                BinaryPrimitives.WriteInt16BigEndian(_buffer.AsSpan(_pos, 2), (short)value);
                _pos += 2;
            }
            else if (value >= int.MinValue)
            {
                Ensure(5);
                _buffer[_pos++] = 0xd2;
                BinaryPrimitives.WriteInt32BigEndian(_buffer.AsSpan(_pos, 4), (int)value);
                _pos += 4;
            }
            else
            {
                Ensure(9);
                _buffer[_pos++] = 0xd3;
                BinaryPrimitives.WriteInt64BigEndian(_buffer.AsSpan(_pos, 8), value);
                _pos += 8;
            }
        }

        public void WriteSingle(float value)
        {
            uint bits = float.IsNaN(value) ? CanonicalNaN32 : unchecked((uint)BitConverter.SingleToInt32Bits(value));
            Ensure(5);
            _buffer[_pos++] = 0xca;
            BinaryPrimitives.WriteUInt32BigEndian(_buffer.AsSpan(_pos, 4), bits);
            _pos += 4;
        }

        public void WriteDouble(double value)
        {
            ulong bits = double.IsNaN(value) ? CanonicalNaN64 : unchecked((ulong)BitConverter.DoubleToInt64Bits(value));
            Ensure(9);
            _buffer[_pos++] = 0xcb;
            BinaryPrimitives.WriteUInt64BigEndian(_buffer.AsSpan(_pos, 8), bits);
            _pos += 8;
        }

        public void WriteString(string? value)
        {
            if (string.IsNullOrEmpty(value))
            {
                Ensure(1);
                _buffer[_pos++] = 0xa0;
                return;
            }

            int byteCount = Encoding.UTF8.GetByteCount(value);
            if (byteCount <= 31)
            {
                Ensure(1 + byteCount);
                _buffer[_pos++] = (byte)(0xa0 | byteCount);
            }
            else if (byteCount <= byte.MaxValue)
            {
                Ensure(2 + byteCount);
                _buffer[_pos++] = 0xd9;
                _buffer[_pos++] = (byte)byteCount;
            }
            else if (byteCount <= ushort.MaxValue)
            {
                Ensure(3 + byteCount);
                _buffer[_pos++] = 0xda;
                BinaryPrimitives.WriteUInt16BigEndian(_buffer.AsSpan(_pos, 2), (ushort)byteCount);
                _pos += 2;
            }
            else
            {
                Ensure(5 + byteCount);
                _buffer[_pos++] = 0xdb;
                BinaryPrimitives.WriteUInt32BigEndian(_buffer.AsSpan(_pos, 4), (uint)byteCount);
                _pos += 4;
            }

            int written = Encoding.UTF8.GetBytes(value.AsSpan(), _buffer.AsSpan(_pos, byteCount));
            _pos += written;
        }

        public void WriteBytes(ReadOnlySpan<byte> value)
        {
            int len = value.Length;
            if (len <= byte.MaxValue)
            {
                Ensure(2 + len);
                _buffer[_pos++] = 0xc4;
                _buffer[_pos++] = (byte)len;
            }
            else if (len <= ushort.MaxValue)
            {
                Ensure(3 + len);
                _buffer[_pos++] = 0xc5;
                BinaryPrimitives.WriteUInt16BigEndian(_buffer.AsSpan(_pos, 2), (ushort)len);
                _pos += 2;
            }
            else
            {
                Ensure(5 + len);
                _buffer[_pos++] = 0xc6;
                BinaryPrimitives.WriteUInt32BigEndian(_buffer.AsSpan(_pos, 4), (uint)len);
                _pos += 4;
            }

            if (len > 0)
            {
                value.CopyTo(_buffer.AsSpan(_pos, len));
                _pos += len;
            }
        }

        public void WriteBytes(byte[]? value)
        {
            WriteBytes(value == null ? ReadOnlySpan<byte>.Empty : value.AsSpan());
        }

        public void WriteArrayHeader(int count)
        {
            if (count < 0)
            {
                throw new ArgumentOutOfRangeException(nameof(count));
            }

            if (count <= 15)
            {
                Ensure(1);
                _buffer[_pos++] = (byte)(0x90 | count);
            }
            else if (count <= ushort.MaxValue)
            {
                Ensure(3);
                _buffer[_pos++] = 0xdc;
                BinaryPrimitives.WriteUInt16BigEndian(_buffer.AsSpan(_pos, 2), (ushort)count);
                _pos += 2;
            }
            else
            {
                Ensure(5);
                _buffer[_pos++] = 0xdd;
                BinaryPrimitives.WriteUInt32BigEndian(_buffer.AsSpan(_pos, 4), (uint)count);
                _pos += 4;
            }
        }

        public void WriteMapHeader(int count)
        {
            if (count < 0)
            {
                throw new ArgumentOutOfRangeException(nameof(count));
            }

            if (count <= 15)
            {
                Ensure(1);
                _buffer[_pos++] = (byte)(0x80 | count);
            }
            else if (count <= ushort.MaxValue)
            {
                Ensure(3);
                _buffer[_pos++] = 0xde;
                BinaryPrimitives.WriteUInt16BigEndian(_buffer.AsSpan(_pos, 2), (ushort)count);
                _pos += 2;
            }
            else
            {
                Ensure(5);
                _buffer[_pos++] = 0xdf;
                BinaryPrimitives.WriteUInt32BigEndian(_buffer.AsSpan(_pos, 4), (uint)count);
                _pos += 4;
            }
        }

        internal void WriteRaw(ReadOnlySpan<byte> raw)
        {
            if (raw.Length == 0)
            {
                return;
            }

            Ensure(raw.Length);
            raw.CopyTo(_buffer.AsSpan(_pos, raw.Length));
            _pos += raw.Length;
        }

        private void Ensure(int additional)
        {
            int needed = _pos + additional;
            if (needed <= _buffer.Length)
            {
                return;
            }

            int next = _buffer.Length == 0 ? 256 : _buffer.Length * 2;
            while (next < needed)
            {
                next *= 2;
            }

            Array.Resize(ref _buffer, next);
        }
    }
}
