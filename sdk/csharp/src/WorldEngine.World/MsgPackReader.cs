using System;
using System.Buffers.Binary;
using System.IO;
using System.Text;

namespace WorldEngine.World
{
    /// <summary>
    /// Zero-allocation MessagePack reader over a <see cref="ReadOnlySpan{T}"/>.
    /// Enforces pre-allocation length bounds against <see cref="Remaining"/> and a maximum container
    /// nesting depth of <see cref="MaxDepth"/> (64) across both decoding and <see cref="Skip"/>.
    /// </summary>
    public ref struct MsgPackReader
    {
        /// <summary>Maximum allowed container nesting depth for both decode and skip.</summary>
        public const int MaxDepth = 64;

        private readonly ReadOnlySpan<byte> _data;
        private int _pos;
        private int _depth;
        private DepthStack64 _stack;

        public MsgPackReader(ReadOnlySpan<byte> data)
        {
            _data = data;
            _pos = 0;
            _depth = 0;
            _stack = default;
        }

        /// <summary>Number of unread bytes remaining in the input buffer.</summary>
        public int Remaining => _data.Length - _pos;

        /// <summary>Current byte offset into the input buffer.</summary>
        public int Position => _pos;

        /// <summary>True when the next unread byte is a MessagePack nil marker (0xc0).</summary>
        public bool IsNil => _pos < _data.Length && _data[_pos] == 0xc0;

        public void ReadNil()
        {
            byte tag = ReadRawByte();
            if (tag != 0xc0)
            {
                throw new InvalidDataException("Expected MessagePack nil (0xc0), got 0x" + tag.ToString("x2") + ".");
            }

            ConsumeValue();
        }

        public bool ReadBool()
        {
            byte tag = ReadRawByte();
            bool value;
            if (tag == 0xc2)
            {
                value = false;
            }
            else if (tag == 0xc3)
            {
                value = true;
            }
            else
            {
                throw new InvalidDataException("Expected MessagePack bool, got 0x" + tag.ToString("x2") + ".");
            }

            ConsumeValue();
            return value;
        }

        public sbyte ReadSByte()
        {
            long v = ReadInt64();
            if (v < sbyte.MinValue || v > sbyte.MaxValue)
            {
                throw new InvalidDataException("MessagePack integer out of sbyte range: " + v + ".");
            }

            return (sbyte)v;
        }

        public short ReadInt16()
        {
            long v = ReadInt64();
            if (v < short.MinValue || v > short.MaxValue)
            {
                throw new InvalidDataException("MessagePack integer out of Int16 range: " + v + ".");
            }

            return (short)v;
        }

        public int ReadInt32()
        {
            long v = ReadInt64();
            if (v < int.MinValue || v > int.MaxValue)
            {
                throw new InvalidDataException("MessagePack integer out of Int32 range: " + v + ".");
            }

            return (int)v;
        }

        public long ReadInt64()
        {
            byte tag = ReadRawByte();
            long value;
            if (tag <= 0x7f)
            {
                value = tag;
            }
            else if (tag >= 0xe0)
            {
                value = unchecked((sbyte)tag);
            }
            else
            {
                switch (tag)
                {
                    case 0xcc:
                        value = ReadRawByte();
                        break;
                    case 0xcd:
                        value = ReadRawUInt16();
                        break;
                    case 0xce:
                        value = ReadRawUInt32();
                        break;
                    case 0xcf:
                    {
                        ulong u = ReadRawUInt64();
                        if (u > long.MaxValue)
                        {
                            throw new InvalidDataException("MessagePack uint64 overflows Int64.");
                        }

                        value = (long)u;
                        break;
                    }
                    case 0xd0:
                        value = unchecked((sbyte)ReadRawByte());
                        break;
                    case 0xd1:
                        value = unchecked((short)ReadRawUInt16());
                        break;
                    case 0xd2:
                        value = unchecked((int)ReadRawUInt32());
                        break;
                    case 0xd3:
                        value = unchecked((long)ReadRawUInt64());
                        break;
                    default:
                        throw new InvalidDataException("Expected MessagePack integer, got 0x" + tag.ToString("x2") + ".");
                }
            }

            ConsumeValue();
            return value;
        }

        public byte ReadByte()
        {
            ulong v = ReadUInt64();
            if (v > byte.MaxValue)
            {
                throw new InvalidDataException("MessagePack integer out of byte range: " + v + ".");
            }

            return (byte)v;
        }

        public ushort ReadUInt16()
        {
            ulong v = ReadUInt64();
            if (v > ushort.MaxValue)
            {
                throw new InvalidDataException("MessagePack integer out of UInt16 range: " + v + ".");
            }

            return (ushort)v;
        }

        public uint ReadUInt32()
        {
            ulong v = ReadUInt64();
            if (v > uint.MaxValue)
            {
                throw new InvalidDataException("MessagePack integer out of UInt32 range: " + v + ".");
            }

            return (uint)v;
        }

        public ulong ReadUInt64()
        {
            byte tag = ReadRawByte();
            ulong value;
            if (tag <= 0x7f)
            {
                value = tag;
            }
            else
            {
                switch (tag)
                {
                    case 0xcc:
                        value = ReadRawByte();
                        break;
                    case 0xcd:
                        value = ReadRawUInt16();
                        break;
                    case 0xce:
                        value = ReadRawUInt32();
                        break;
                    case 0xcf:
                        value = ReadRawUInt64();
                        break;
                    default:
                        throw new InvalidDataException("Expected MessagePack unsigned integer, got 0x" + tag.ToString("x2") + ".");
                }
            }

            ConsumeValue();
            return value;
        }

        public float ReadSingle()
        {
            byte tag = ReadRawByte();
            if (tag != 0xca)
            {
                throw new InvalidDataException("Expected MessagePack float32 (0xca), got 0x" + tag.ToString("x2") + ".");
            }

            uint bits = ReadRawUInt32();
            ConsumeValue();
            return BitConverter.Int32BitsToSingle(unchecked((int)bits));
        }

        public double ReadDouble()
        {
            byte tag = ReadRawByte();
            double value;
            if (tag == 0xcb)
            {
                ulong bits = ReadRawUInt64();
                value = BitConverter.Int64BitsToDouble(unchecked((long)bits));
            }
            else if (tag == 0xca)
            {
                uint bits = ReadRawUInt32();
                value = BitConverter.Int32BitsToSingle(unchecked((int)bits));
            }
            else
            {
                throw new InvalidDataException("Expected MessagePack float64 (0xcb) or float32 (0xca), got 0x" + tag.ToString("x2") + ".");
            }

            ConsumeValue();
            return value;
        }

        public string ReadString()
        {
            uint len = ReadStrLength();
            if ((long)len > Remaining)
            {
                throw new InvalidDataException("MessagePack string length " + len + " exceeds remaining bytes " + Remaining + ".");
            }

            int byteLen = (int)len;
            string result;
            if (byteLen == 0)
            {
                result = string.Empty;
            }
            else
            {
                ReadOnlySpan<byte> slice = _data.Slice(_pos, byteLen);
                _pos += byteLen;
                result = Encoding.UTF8.GetString(slice);
            }

            ConsumeValue();
            return result;
        }

        /// <summary>Reads a MessagePack binary value as a zero-copy span into the underlying buffer.</summary>
        public ReadOnlySpan<byte> ReadBytesSpan()
        {
            uint len = ReadBinLength();
            if ((long)len > Remaining)
            {
                throw new InvalidDataException("MessagePack bin length " + len + " exceeds remaining bytes " + Remaining + ".");
            }

            int byteLen = (int)len;
            ReadOnlySpan<byte> slice = _data.Slice(_pos, byteLen);
            _pos += byteLen;
            ConsumeValue();
            return slice;
        }

        /// <summary>Reads a MessagePack binary value into a newly allocated array, or <see cref="Array.Empty{T}"/> when empty.</summary>
        public byte[] ReadBytes()
        {
            ReadOnlySpan<byte> span = ReadBytesSpan();
            return span.Length == 0 ? Array.Empty<byte>() : span.ToArray();
        }

        public int ReadArrayHeader()
        {
            byte tag = ReadRawByte();
            uint len;
            if (tag >= 0x90 && tag <= 0x9f)
            {
                len = (uint)(tag & 0x0f);
            }
            else if (tag == 0xdc)
            {
                len = ReadRawUInt16();
            }
            else if (tag == 0xdd)
            {
                len = ReadRawUInt32();
            }
            else
            {
                throw new InvalidDataException("Expected MessagePack array header, got 0x" + tag.ToString("x2") + ".");
            }

            if ((long)len > Remaining)
            {
                throw new InvalidDataException("MessagePack array length " + len + " exceeds remaining bytes " + Remaining + ".");
            }

            int count = (int)len;
            EnterContainer(count);
            return count;
        }

        public int ReadMapHeader()
        {
            byte tag = ReadRawByte();
            uint len;
            if (tag >= 0x80 && tag <= 0x8f)
            {
                len = (uint)(tag & 0x0f);
            }
            else if (tag == 0xde)
            {
                len = ReadRawUInt16();
            }
            else if (tag == 0xdf)
            {
                len = ReadRawUInt32();
            }
            else
            {
                throw new InvalidDataException("Expected MessagePack map header, got 0x" + tag.ToString("x2") + ".");
            }

            if ((long)len * 2L > Remaining)
            {
                throw new InvalidDataException("MessagePack map length " + len + " exceeds remaining bytes " + Remaining + ".");
            }

            int count = (int)len;
            EnterContainer(count * 2);
            return count;
        }

        /// <summary>Advances past one complete MessagePack value, enforcing length bounds and <see cref="MaxDepth"/>.</summary>
        public void Skip()
        {
            byte tag = ReadRawByte();

            // Positive fixint, negative fixint, nil, false, true.
            if (tag <= 0x7f || tag >= 0xe0 || tag == 0xc0 || tag == 0xc2 || tag == 0xc3)
            {
                ConsumeValue();
                return;
            }

            // Fixstr.
            if (tag >= 0xa0 && tag <= 0xbf)
            {
                SkipRawBytes(tag & 0x1f);
                ConsumeValue();
                return;
            }

            // Fixarray.
            if (tag >= 0x90 && tag <= 0x9f)
            {
                int count = tag & 0x0f;
                if (count > Remaining)
                {
                    throw new InvalidDataException("MessagePack fixarray length exceeds remaining bytes.");
                }

                SkipContainer(count);
                return;
            }

            // Fixmap.
            if (tag >= 0x80 && tag <= 0x8f)
            {
                int count = tag & 0x0f;
                if (count * 2 > Remaining)
                {
                    throw new InvalidDataException("MessagePack fixmap length exceeds remaining bytes.");
                }

                SkipContainer(count * 2);
                return;
            }

            switch (tag)
            {
                case 0xcc:
                case 0xd0:
                    SkipRawBytes(1);
                    ConsumeValue();
                    return;
                case 0xcd:
                case 0xd1:
                case 0xd4: // fixext 1 (1 type + 1 data)
                    SkipRawBytes(2);
                    ConsumeValue();
                    return;
                case 0xd5: // fixext 2 (1 type + 2 data)
                    SkipRawBytes(3);
                    ConsumeValue();
                    return;
                case 0xca:
                case 0xce:
                case 0xd2:
                    SkipRawBytes(4);
                    ConsumeValue();
                    return;
                case 0xd6: // fixext 4 (1 type + 4 data)
                    SkipRawBytes(5);
                    ConsumeValue();
                    return;
                case 0xcb:
                case 0xcf:
                case 0xd3:
                    SkipRawBytes(8);
                    ConsumeValue();
                    return;
                case 0xd7: // fixext 8 (1 type + 8 data)
                    SkipRawBytes(9);
                    ConsumeValue();
                    return;
                case 0xd8: // fixext 16 (1 type + 16 data)
                    SkipRawBytes(17);
                    ConsumeValue();
                    return;
                case 0xc4: // bin 8
                case 0xd9: // str 8
                    SkipRawBytes(ReadRawByte());
                    ConsumeValue();
                    return;
                case 0xc5: // bin 16
                case 0xda: // str 16
                    SkipRawBytes(ReadRawUInt16());
                    ConsumeValue();
                    return;
                case 0xc6: // bin 32
                case 0xdb: // str 32
                    SkipRawBytes(ReadRawUInt32());
                    ConsumeValue();
                    return;
                case 0xc7: // ext 8
                    SkipRawBytes((long)ReadRawByte() + 1L);
                    ConsumeValue();
                    return;
                case 0xc8: // ext 16
                    SkipRawBytes((long)ReadRawUInt16() + 1L);
                    ConsumeValue();
                    return;
                case 0xc9: // ext 32
                    SkipRawBytes((long)ReadRawUInt32() + 1L);
                    ConsumeValue();
                    return;
                case 0xdc: // array 16
                {
                    uint len = ReadRawUInt16();
                    if ((long)len > Remaining)
                    {
                        throw new InvalidDataException("MessagePack array16 length exceeds remaining bytes.");
                    }

                    SkipContainer((int)len);
                    return;
                }
                case 0xdd: // array 32
                {
                    uint len = ReadRawUInt32();
                    if ((long)len > Remaining)
                    {
                        throw new InvalidDataException("MessagePack array32 length exceeds remaining bytes.");
                    }

                    SkipContainer((int)len);
                    return;
                }
                case 0xde: // map 16
                {
                    uint len = ReadRawUInt16();
                    if ((long)len * 2L > Remaining)
                    {
                        throw new InvalidDataException("MessagePack map16 length exceeds remaining bytes.");
                    }

                    SkipContainer((int)len * 2);
                    return;
                }
                case 0xdf: // map 32
                {
                    uint len = ReadRawUInt32();
                    if ((long)len * 2L > Remaining)
                    {
                        throw new InvalidDataException("MessagePack map32 length exceeds remaining bytes.");
                    }

                    SkipContainer((int)len * 2);
                    return;
                }
                default:
                    throw new InvalidDataException("Invalid MessagePack tag 0x" + tag.ToString("x2") + ".");
            }
        }

        private void SkipContainer(int itemCount)
        {
            EnterContainer(itemCount);
            for (int i = 0; i < itemCount; i++)
            {
                Skip();
            }
        }

        private void EnterContainer(int itemCount)
        {
            if (_depth >= MaxDepth)
            {
                throw new InvalidDataException("MessagePack nesting depth exceeds maximum of " + MaxDepth + ".");
            }

            if (itemCount == 0)
            {
                ConsumeValue();
                return;
            }

            _stack.Set(_depth, itemCount);
            _depth++;
        }

        private void ConsumeValue()
        {
            while (_depth > 0)
            {
                int top = _depth - 1;
                int left = _stack.Decrement(top);
                if (left > 0)
                {
                    return;
                }

                _depth = top;
            }
        }

        private uint ReadStrLength()
        {
            byte tag = ReadRawByte();
            if (tag >= 0xa0 && tag <= 0xbf)
            {
                return (uint)(tag & 0x1f);
            }

            switch (tag)
            {
                case 0xd9: return ReadRawByte();
                case 0xda: return ReadRawUInt16();
                case 0xdb: return ReadRawUInt32();
                default:
                    throw new InvalidDataException("Expected MessagePack string header, got 0x" + tag.ToString("x2") + ".");
            }
        }

        private uint ReadBinLength()
        {
            byte tag = ReadRawByte();
            switch (tag)
            {
                case 0xc4: return ReadRawByte();
                case 0xc5: return ReadRawUInt16();
                case 0xc6: return ReadRawUInt32();
                default:
                    throw new InvalidDataException("Expected MessagePack bin header, got 0x" + tag.ToString("x2") + ".");
            }
        }

        private void SkipRawBytes(long count)
        {
            if (count < 0 || count > Remaining)
            {
                throw new InvalidDataException("MessagePack byte length " + count + " exceeds remaining bytes " + Remaining + ".");
            }

            _pos += (int)count;
        }

        private byte ReadRawByte()
        {
            if (_pos >= _data.Length)
            {
                throw new InvalidDataException("Unexpected end of MessagePack input.");
            }

            return _data[_pos++];
        }

        private ushort ReadRawUInt16()
        {
            if (Remaining < 2)
            {
                throw new InvalidDataException("Unexpected end of MessagePack input.");
            }

            ushort v = BinaryPrimitives.ReadUInt16BigEndian(_data.Slice(_pos, 2));
            _pos += 2;
            return v;
        }

        private uint ReadRawUInt32()
        {
            if (Remaining < 4)
            {
                throw new InvalidDataException("Unexpected end of MessagePack input.");
            }

            uint v = BinaryPrimitives.ReadUInt32BigEndian(_data.Slice(_pos, 4));
            _pos += 4;
            return v;
        }

        private ulong ReadRawUInt64()
        {
            if (Remaining < 8)
            {
                throw new InvalidDataException("Unexpected end of MessagePack input.");
            }

            ulong v = BinaryPrimitives.ReadUInt64BigEndian(_data.Slice(_pos, 8));
            _pos += 8;
            return v;
        }

        private struct Block8
        {
            public int F0, F1, F2, F3, F4, F5, F6, F7;

            public void Set(int index, int value)
            {
                switch (index)
                {
                    case 0: F0 = value; break;
                    case 1: F1 = value; break;
                    case 2: F2 = value; break;
                    case 3: F3 = value; break;
                    case 4: F4 = value; break;
                    case 5: F5 = value; break;
                    case 6: F6 = value; break;
                    case 7: F7 = value; break;
                }
            }

            public int Decrement(int index)
            {
                switch (index)
                {
                    case 0: return --F0;
                    case 1: return --F1;
                    case 2: return --F2;
                    case 3: return --F3;
                    case 4: return --F4;
                    case 5: return --F5;
                    case 6: return --F6;
                    default: return --F7;
                }
            }
        }

        private struct DepthStack64
        {
            private Block8 _b0, _b1, _b2, _b3, _b4, _b5, _b6, _b7;

            public void Set(int index, int value)
            {
                int sub = index & 7;
                switch (index >> 3)
                {
                    case 0: _b0.Set(sub, value); break;
                    case 1: _b1.Set(sub, value); break;
                    case 2: _b2.Set(sub, value); break;
                    case 3: _b3.Set(sub, value); break;
                    case 4: _b4.Set(sub, value); break;
                    case 5: _b5.Set(sub, value); break;
                    case 6: _b6.Set(sub, value); break;
                    case 7: _b7.Set(sub, value); break;
                }
            }

            public int Decrement(int index)
            {
                int sub = index & 7;
                switch (index >> 3)
                {
                    case 0: return _b0.Decrement(sub);
                    case 1: return _b1.Decrement(sub);
                    case 2: return _b2.Decrement(sub);
                    case 3: return _b3.Decrement(sub);
                    case 4: return _b4.Decrement(sub);
                    case 5: return _b5.Decrement(sub);
                    case 6: return _b6.Decrement(sub);
                    default: return _b7.Decrement(sub);
                }
            }
        }
    }
}
