using System;
using System.Buffers.Binary;
using System.Text;

namespace WorldEngine.Cardinal
{
    /// <summary>Reports bytes that are not a valid encoding of what was being read.</summary>
    public sealed class WireException : Exception
    {
        public WireException(string message)
            : base(message)
        {
        }
    }

    /// <summary>The protobuf wire types a payload uses.</summary>
    public enum WireType
    {
        Varint = 0,
        Fixed64 = 1,
        LengthDelimited = 2,

        /// <summary>The start of a group. No field a client knows is one: it can only be skipped.</summary>
        StartGroup = 3,
        Fixed32 = 5,
    }

    /// <summary>
    /// Walks the fields of one encoded protobuf message, in place: it reads from the span it was
    /// given and copies only what a value has to own (a string, a byte list). Generated readers
    /// drive it:
    /// <code>
    /// while (r.Next())
    /// {
    ///     switch (r.Field)
    ///     {
    ///         case 1: current = r.ReadSInt32(); break;
    ///         default: r.Skip(); break;
    ///     }
    /// }
    /// </code>
    /// A field the reader does not know is skipped. Anything that is not valid protobuf, or a known
    /// field with the wrong wire type, throws <see cref="WireException"/>.
    /// </summary>
    public ref struct WireReader
    {
        /// <summary>How deeply messages may nest, as on the shard.</summary>
        public const int MaxDepth = 1000;

        private const uint MaxFieldNumber = (1u << 29) - 1;

        // How deeply groups may nest in a field that is skipped: the limit of the shard's protobuf library.
        private const int MaxGroupDepth = 10001;

        private ReadOnlySpan<byte> _data;
        private int _depth;
        private uint _field;
        private WireType _type;

        public WireReader(ReadOnlySpan<byte> message)
        {
            _data = message;
            _depth = 0;
            _field = 0;
            _type = WireType.Varint;
        }

        /// <summary>The number of the current field.</summary>
        public uint Field => _field;

        /// <summary>The wire type of the current field.</summary>
        public WireType Type => _type;

        /// <summary>Moves to the next field and reports whether there is one.</summary>
        public bool Next()
        {
            if (_data.IsEmpty)
            {
                return false;
            }

            ulong tag = RawVarint();
            ulong number = tag >> 3;
            int type = (int)(tag & 7);
            if (number == 0 || number > MaxFieldNumber || type == 4 || type > 5)
            {
                throw new WireException("a field tag is invalid");
            }

            _field = (uint)number;
            _type = (WireType)type;
            return true;
        }

        /// <summary>Passes over the current field.</summary>
        public void Skip()
        {
            switch (_type)
            {
                case WireType.Varint:
                    RawVarint();
                    break;
                case WireType.Fixed64:
                    Take(8);
                    break;
                case WireType.Fixed32:
                    Take(4);
                    break;
                case WireType.StartGroup:
                    SkipGroup();
                    break;
                default:
                    Body();
                    break;
            }
        }

        /// <summary>
        /// Passes over a group: every field up to the end-group tag with the group's own number.
        /// Groups nest, so the numbers of the open ones are kept on a stack.
        /// </summary>
        private void SkipGroup()
        {
            Span<uint> open = stackalloc uint[16];
            int depth = 0;
            open[depth++] = _field;

            while (depth > 0)
            {
                ulong tag = RawVarint();
                ulong number = tag >> 3;
                if (number == 0 || number > int.MaxValue)
                {
                    throw new WireException("a field tag is invalid");
                }

                switch ((int)(tag & 7))
                {
                    case 0:
                        RawVarint();
                        break;
                    case 1:
                        Take(8);
                        break;
                    case 2:
                        Body();
                        break;
                    case 3:
                        if (depth == MaxGroupDepth)
                        {
                            throw new WireException("groups nest too deeply");
                        }

                        if (depth == open.Length)
                        {
                            Span<uint> grown = new uint[open.Length * 4];
                            open.CopyTo(grown);
                            open = grown;
                        }

                        open[depth++] = (uint)number;
                        break;
                    case 4:
                        if (open[--depth] != (uint)number)
                        {
                            throw new WireException("a group ends with the wrong field number");
                        }

                        break;
                    case 5:
                        Take(4);
                        break;
                    default:
                        throw new WireException("a field tag is invalid");
                }
            }
        }

        private Exception WrongType() => new WireException("field " + _field + " has the wrong wire type");

        private ReadOnlySpan<byte> Take(int n)
        {
            if (n < 0 || n > _data.Length)
            {
                throw new WireException("field " + _field + " is truncated");
            }

            ReadOnlySpan<byte> taken = _data.Slice(0, n);
            _data = _data.Slice(n);
            return taken;
        }

        private ulong RawVarint() => Varint(ref _data);

        private static ulong Varint(ref ReadOnlySpan<byte> data)
        {
            ulong value = 0;
            for (int i = 0; i < 10; i++)
            {
                if (i >= data.Length)
                {
                    throw new WireException("a varint is truncated");
                }

                byte b = data[i];
                if (i == 9 && b > 1)
                {
                    break;
                }

                value |= (ulong)(b & 0x7F) << (7 * i);
                if (b < 0x80)
                {
                    data = data.Slice(i + 1);
                    return value;
                }
            }

            throw new WireException("a varint overflows 64 bits");
        }

        private ReadOnlySpan<byte> Body()
        {
            ulong length = RawVarint();
            if (length > (ulong)_data.Length)
            {
                throw new WireException("field " + _field + " is truncated");
            }

            return Take((int)length);
        }

        private ulong FieldVarint()
        {
            if (_type != WireType.Varint)
            {
                throw WrongType();
            }

            return RawVarint();
        }

        private uint FieldFixed32()
        {
            if (_type != WireType.Fixed32)
            {
                throw WrongType();
            }

            return BinaryPrimitives.ReadUInt32LittleEndian(Take(4));
        }

        private ulong FieldFixed64()
        {
            if (_type != WireType.Fixed64)
            {
                throw WrongType();
            }

            return BinaryPrimitives.ReadUInt64LittleEndian(Take(8));
        }

        private static long ZigZag(ulong raw) => (long)(raw >> 1) ^ -(long)(raw & 1);

        private int ToInt32(ulong raw)
        {
            long value = ZigZag(raw);
            if (value < int.MinValue || value > int.MaxValue)
            {
                throw new WireException("field " + _field + " does not fit a 32-bit integer");
            }

            return (int)value;
        }

        private uint ToUInt32(ulong raw)
        {
            if (raw > uint.MaxValue)
            {
                throw new WireException("field " + _field + " does not fit a 32-bit integer");
            }

            return (uint)raw;
        }

        // Every NaN is read as the one NaN the shard writes.
        private static float ToFloat(uint bits)
        {
            float value = BitConverter.Int32BitsToSingle(unchecked((int)bits));
            return float.IsNaN(value) ? BitConverter.Int32BitsToSingle(WireWriter.CanonicalNaN32) : value;
        }

        private static double ToDouble(ulong bits)
        {
            double value = BitConverter.Int64BitsToDouble(unchecked((long)bits));
            return double.IsNaN(value) ? BitConverter.Int64BitsToDouble(WireWriter.CanonicalNaN64) : value;
        }

        /// <summary>Reads a bool field. Any value other than zero is true.</summary>
        public bool ReadBool() => FieldVarint() != 0;

        /// <summary>Reads a sint32 field.</summary>
        public int ReadSInt32() => ToInt32(FieldVarint());

        /// <summary>Reads a sint64 field.</summary>
        public long ReadSInt64() => ZigZag(FieldVarint());

        /// <summary>Reads a uint32 field.</summary>
        public uint ReadUInt32() => ToUInt32(FieldVarint());

        /// <summary>Reads a uint64 field.</summary>
        public ulong ReadUInt64() => FieldVarint();

        /// <summary>Reads a float field.</summary>
        public float ReadFloat() => ToFloat(FieldFixed32());

        /// <summary>Reads a double field.</summary>
        public double ReadDouble() => ToDouble(FieldFixed64());

        /// <summary>Reads a fixed64 field, which is how an entity travels inside a payload.</summary>
        public Entity ReadEntity() => new Entity(FieldFixed64());

        /// <summary>Reads an sfixed64 field, which is how a fixed-point number travels.</summary>
        public Fixed ReadFixed() => Fixed.FromRaw(unchecked((long)FieldFixed64()));

        /// <summary>The body of the current length-delimited field, without a copy.</summary>
        public ReadOnlySpan<byte> ReadSpan()
        {
            if (_type != WireType.LengthDelimited)
            {
                throw WrongType();
            }

            return Body();
        }

        /// <summary>
        /// Reads a string field. Bytes that are not valid UTF-8 become U+FFFD: state may hold a
        /// string a system cut in the middle of a character, and that must not end the session.
        /// </summary>
        public string ReadString()
        {
            ReadOnlySpan<byte> body = ReadSpan();
            return body.IsEmpty ? "" : Encoding.UTF8.GetString(body);
        }

        /// <summary>Reads a bytes field that holds a list of bytes.</summary>
        public CardinalList<byte> ReadBytes()
        {
            ReadOnlySpan<byte> body = ReadSpan();
            return body.IsEmpty ? default : new CardinalList<byte>(body.ToArray());
        }

        /// <summary>
        /// Reads a bytes field that holds a byte array of <paramref name="length"/> bytes. An array
        /// whose bytes are all zero travels as no bytes, and reads as <paramref name="zero"/>.
        /// </summary>
        public CardinalList<byte> ReadByteArray(int length, CardinalList<byte> zero)
        {
            ReadOnlySpan<byte> body = ReadSpan();
            if (body.IsEmpty)
            {
                return zero;
            }

            if (body.Length != length)
            {
                throw new WireException("field " + _field + " holds " + body.Length + " bytes of a byte array of " + length);
            }

            return new CardinalList<byte>(body.ToArray());
        }

        /// <summary>
        /// Returns a reader over the current field, which holds a nested message: a struct, a map
        /// entry, or the wrapper of a nested collection.
        /// </summary>
        public WireReader ReadMessage()
        {
            if (_depth + 1 >= MaxDepth)
            {
                throw new WireException("messages nest deeper than " + MaxDepth + " levels");
            }

            var sub = new WireReader(ReadSpan());
            sub._depth = _depth + 1;
            return sub;
        }

        /// <summary>
        /// Counts the elements the current field adds to a repeated varint field (bool, sint32,
        /// sint64, uint32, uint64), packed or not, and passes over it.
        /// </summary>
        public int CountVarints()
        {
            if (_type == WireType.Varint)
            {
                RawVarint();
                return 1;
            }

            ReadOnlySpan<byte> body = ReadSpan();
            int count = 0;
            for (int i = 0; i < body.Length; i++)
            {
                if (body[i] < 0x80)
                {
                    count++;
                }
            }

            if (body.Length > 0 && body[body.Length - 1] >= 0x80)
            {
                throw new WireException("field " + _field + " ends inside a varint");
            }

            return count;
        }

        /// <summary>Counts the elements the current field adds to a repeated float field.</summary>
        public int CountFixed32() => CountFixed(WireType.Fixed32, 4);

        /// <summary>
        /// Counts the elements the current field adds to a repeated double, fixed64 or sfixed64
        /// field.
        /// </summary>
        public int CountFixed64() => CountFixed(WireType.Fixed64, 8);

        private int CountFixed(WireType single, int width)
        {
            if (_type == single)
            {
                Take(width);
                return 1;
            }

            ReadOnlySpan<byte> body = ReadSpan();
            if (body.Length % width != 0)
            {
                throw new WireException("field " + _field + " is not a whole number of elements");
            }

            return body.Length / width;
        }

        private Exception TooMany() => new WireException("field " + _field + " holds more elements than expected");

        /// <summary>Reads the elements the current field adds to a repeated bool field.</summary>
        public void ReadBools(bool[] into, ref int count)
        {
            if (_type == WireType.Varint)
            {
                Put(into, ref count, RawVarint() != 0);
                return;
            }

            ReadOnlySpan<byte> body = ReadSpan();
            while (!body.IsEmpty)
            {
                Put(into, ref count, Varint(ref body) != 0);
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated sint32 field.</summary>
        public void ReadSInt32s(int[] into, ref int count)
        {
            if (_type == WireType.Varint)
            {
                Put(into, ref count, ToInt32(RawVarint()));
                return;
            }

            ReadOnlySpan<byte> body = ReadSpan();
            while (!body.IsEmpty)
            {
                Put(into, ref count, ToInt32(Varint(ref body)));
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated sint64 field.</summary>
        public void ReadSInt64s(long[] into, ref int count)
        {
            if (_type == WireType.Varint)
            {
                Put(into, ref count, ZigZag(RawVarint()));
                return;
            }

            ReadOnlySpan<byte> body = ReadSpan();
            while (!body.IsEmpty)
            {
                Put(into, ref count, ZigZag(Varint(ref body)));
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated uint32 field.</summary>
        public void ReadUInt32s(uint[] into, ref int count)
        {
            if (_type == WireType.Varint)
            {
                Put(into, ref count, ToUInt32(RawVarint()));
                return;
            }

            ReadOnlySpan<byte> body = ReadSpan();
            while (!body.IsEmpty)
            {
                Put(into, ref count, ToUInt32(Varint(ref body)));
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated uint64 field.</summary>
        public void ReadUInt64s(ulong[] into, ref int count)
        {
            if (_type == WireType.Varint)
            {
                Put(into, ref count, RawVarint());
                return;
            }

            ReadOnlySpan<byte> body = ReadSpan();
            while (!body.IsEmpty)
            {
                Put(into, ref count, Varint(ref body));
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated float field.</summary>
        public void ReadFloats(float[] into, ref int count)
        {
            if (_type == WireType.Fixed32)
            {
                Put(into, ref count, ToFloat(BinaryPrimitives.ReadUInt32LittleEndian(Take(4))));
                return;
            }

            ReadOnlySpan<byte> body = Elements(4);
            for (int i = 0; i < body.Length; i += 4)
            {
                Put(into, ref count, ToFloat(BinaryPrimitives.ReadUInt32LittleEndian(body.Slice(i))));
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated double field.</summary>
        public void ReadDoubles(double[] into, ref int count)
        {
            if (_type == WireType.Fixed64)
            {
                Put(into, ref count, ToDouble(BinaryPrimitives.ReadUInt64LittleEndian(Take(8))));
                return;
            }

            ReadOnlySpan<byte> body = Elements(8);
            for (int i = 0; i < body.Length; i += 8)
            {
                Put(into, ref count, ToDouble(BinaryPrimitives.ReadUInt64LittleEndian(body.Slice(i))));
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated fixed64 field of entities.</summary>
        public void ReadEntities(Entity[] into, ref int count)
        {
            if (_type == WireType.Fixed64)
            {
                Put(into, ref count, new Entity(BinaryPrimitives.ReadUInt64LittleEndian(Take(8))));
                return;
            }

            ReadOnlySpan<byte> body = Elements(8);
            for (int i = 0; i < body.Length; i += 8)
            {
                Put(into, ref count, new Entity(BinaryPrimitives.ReadUInt64LittleEndian(body.Slice(i))));
            }
        }

        /// <summary>Reads the elements the current field adds to a repeated sfixed64 field of fixed-point numbers.</summary>
        public void ReadFixeds(Fixed[] into, ref int count)
        {
            if (_type == WireType.Fixed64)
            {
                Put(into, ref count, Fixed.FromRaw(BinaryPrimitives.ReadInt64LittleEndian(Take(8))));
                return;
            }

            ReadOnlySpan<byte> body = Elements(8);
            for (int i = 0; i < body.Length; i += 8)
            {
                Put(into, ref count, Fixed.FromRaw(BinaryPrimitives.ReadInt64LittleEndian(body.Slice(i))));
            }
        }

        private ReadOnlySpan<byte> Elements(int width)
        {
            ReadOnlySpan<byte> body = ReadSpan();
            if (body.Length % width != 0)
            {
                throw new WireException("field " + _field + " is not a whole number of elements");
            }

            return body;
        }

        private void Put<T>(T[] into, ref int count, T value)
        {
            if (count >= into.Length)
            {
                throw TooMany();
            }

            into[count++] = value;
        }

        /// <summary>
        /// Returns the place of the next element of an array field read one element at a time, and
        /// fails when the field holds more elements than the array has.
        /// </summary>
        public int Slot(int length, ref int count)
        {
            if (count >= length)
            {
                throw TooMany();
            }

            return count++;
        }

        /// <summary>
        /// Checks, once a message is read, that an array field received either no elements or
        /// exactly as many as the array holds.
        /// </summary>
        public static void ArrayDone(int got, int want)
        {
            if (got != 0 && got != want)
            {
                throw new WireException("an array of " + want + " elements was sent " + got);
            }
        }
    }
}
