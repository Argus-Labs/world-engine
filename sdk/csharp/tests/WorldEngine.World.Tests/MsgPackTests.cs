using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using NUnit.Framework;

namespace WorldEngine.World.Tests
{
    public sealed class MsgPackTests
    {
        [Test]
        public void PrimitivesRoundTripWithCompactEncodings()
        {
            var w = new MsgPackWriter();
            w.WriteBool(false);
            w.WriteBool(true);
            w.WriteInt64(0);
            w.WriteInt64(127);
            w.WriteInt64(-1);
            w.WriteInt64(-32);
            w.WriteInt64(sbyte.MinValue);
            w.WriteInt64(sbyte.MaxValue);
            w.WriteInt64(short.MinValue);
            w.WriteInt64(short.MaxValue);
            w.WriteInt64(int.MinValue);
            w.WriteInt64(int.MaxValue);
            w.WriteInt64(long.MinValue);
            w.WriteInt64(long.MaxValue);
            w.WriteUInt64(0);
            w.WriteUInt64(byte.MaxValue);
            w.WriteUInt64(ushort.MaxValue);
            w.WriteUInt64(uint.MaxValue);
            w.WriteUInt64(ulong.MaxValue);
            w.WriteSingle(-3.25f);
            w.WriteDouble(9007199254740993.0);
            w.WriteString("");
            w.WriteString("hello");
            w.WriteString(new string('a', 40));
            w.WriteString(new string('b', 300));
            w.WriteString("emoji 🚀 and CJK 世界");
            w.WriteBytes(Array.Empty<byte>());
            w.WriteBytes((byte[]?)null);
            w.WriteBytes(new byte[] { 1, 2, 3, 255 });
            w.WriteBytes(Enumerable.Repeat((byte)0x5a, 300).ToArray());

            var r = new MsgPackReader(w.WrittenSpan);
            Assert.That(r.ReadBool(), Is.False);
            Assert.That(r.ReadBool(), Is.True);
            Assert.That(r.ReadSByte(), Is.EqualTo((sbyte)0));
            Assert.That(r.ReadSByte(), Is.EqualTo((sbyte)127));
            Assert.That(r.ReadSByte(), Is.EqualTo((sbyte)-1));
            Assert.That(r.ReadSByte(), Is.EqualTo((sbyte)-32));
            Assert.That(r.ReadSByte(), Is.EqualTo(sbyte.MinValue));
            Assert.That(r.ReadSByte(), Is.EqualTo(sbyte.MaxValue));
            Assert.That(r.ReadInt16(), Is.EqualTo(short.MinValue));
            Assert.That(r.ReadInt16(), Is.EqualTo(short.MaxValue));
            Assert.That(r.ReadInt32(), Is.EqualTo(int.MinValue));
            Assert.That(r.ReadInt32(), Is.EqualTo(int.MaxValue));
            Assert.That(r.ReadInt64(), Is.EqualTo(long.MinValue));
            Assert.That(r.ReadInt64(), Is.EqualTo(long.MaxValue));
            Assert.That(r.ReadByte(), Is.EqualTo((byte)0));
            Assert.That(r.ReadByte(), Is.EqualTo(byte.MaxValue));
            Assert.That(r.ReadUInt16(), Is.EqualTo(ushort.MaxValue));
            Assert.That(r.ReadUInt32(), Is.EqualTo(uint.MaxValue));
            Assert.That(r.ReadUInt64(), Is.EqualTo(ulong.MaxValue));
            Assert.That(r.ReadSingle(), Is.EqualTo(-3.25f));
            Assert.That(r.ReadDouble(), Is.EqualTo(9007199254740993.0));
            Assert.That(r.ReadString(), Is.EqualTo(""));
            Assert.That(r.ReadString(), Is.EqualTo("hello"));
            Assert.That(r.ReadString(), Is.EqualTo(new string('a', 40)));
            Assert.That(r.ReadString(), Is.EqualTo(new string('b', 300)));
            Assert.That(r.ReadString(), Is.EqualTo("emoji 🚀 and CJK 世界"));

            byte[] empty1 = r.ReadBytes();
            byte[] empty2 = r.ReadBytes();
            Assert.That(ReferenceEquals(empty1, Array.Empty<byte>()), Is.True);
            Assert.That(ReferenceEquals(empty2, Array.Empty<byte>()), Is.True);
            Assert.That(r.ReadBytes(), Is.EqualTo(new byte[] { 1, 2, 3, 255 }));
            Assert.That(r.ReadBytesSpan().Length, Is.EqualTo(300));
            Assert.That(r.Remaining, Is.Zero);
        }

        [Test]
        public void CanonicalNaNAndFloat32WideningMatchGo()
        {
            var w = new MsgPackWriter();
            float nonCanonicalF32 = BitConverter.Int32BitsToSingle(unchecked((int)0x7fc01234));
            double nonCanonicalF64 = BitConverter.Int64BitsToDouble(unchecked((long)0xfff8000000000001));
            w.WriteSingle(nonCanonicalF32);
            w.WriteDouble(nonCanonicalF64);
            w.WriteSingle(1.5f);

            byte[] bytes = w.ToArray();
            // 0xca + 0x7fc00000
            Assert.That(bytes[0], Is.EqualTo(0xca));
            Assert.That(bytes[1..5], Is.EqualTo(new byte[] { 0x7f, 0xc0, 0x00, 0x00 }));
            // 0xcb + 0x7ff8000000000000
            Assert.That(bytes[5], Is.EqualTo(0xcb));
            Assert.That(bytes[6..14], Is.EqualTo(new byte[] { 0x7f, 0xf8, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00 }));

            var r = new MsgPackReader(bytes);
            Assert.That(float.IsNaN(r.ReadSingle()), Is.True);
            Assert.That(double.IsNaN(r.ReadDouble()), Is.True);
            // Float64 reader widens float32 matching Go's ReadFloat64.
            Assert.That(r.ReadDouble(), Is.EqualTo(1.5));
            Assert.That(r.Remaining, Is.Zero);
        }

        [Test]
        public void UntrustedLengthBoundsRejectBeforeAllocating()
        {
            var cases = new[]
            {
                ("huge_array32", new byte[] { 0xdd, 0xff, 0xff, 0xff, 0xff }),
                ("huge_array16", new byte[] { 0xdc, 0xff, 0xff, 0x01 }),
                ("huge_map32", new byte[] { 0xdf, 0xff, 0xff, 0xff, 0xff }),
                ("map_2x_exceeds_rem", new byte[] { 0x82, 0x01, 0x02, 0x03 }), // needs 4 bytes, only 3 remain
                ("huge_str32", new byte[] { 0xdb, 0xff, 0xff, 0xff, 0xff }),
                ("huge_bin32", new byte[] { 0xc6, 0xff, 0xff, 0xff, 0xff }),
                ("truncated_u64", new byte[] { 0xcf, 0x01, 0x02 }),
                ("invalid_tag_c1", new byte[] { 0xc1 }),
            };

            foreach (var (name, raw) in cases)
            {
                Assert.Throws<InvalidDataException>(() =>
                {
                    var r = new MsgPackReader(raw);
                    r.Skip();
                }, "Skip should reject " + name);
            }

            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(new byte[] { 0xdd, 0xff, 0xff, 0xff, 0xff }); r.ReadArrayHeader(); });
            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(new byte[] { 0xdf, 0xff, 0xff, 0xff, 0xff }); r.ReadMapHeader(); });
            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(new byte[] { 0xdb, 0xff, 0xff, 0xff, 0xff }); r.ReadString(); });
            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(new byte[] { 0xc6, 0xff, 0xff, 0xff, 0xff }); r.ReadBytes(); });
        }

        [Test]
        public void IntegerOverflowAndTypeMismatchThrowInvalidDataException()
        {
            var w = new MsgPackWriter();
            w.WriteUInt64(ulong.MaxValue);
            byte[] maxU64 = w.ToArray();
            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(maxU64); r.ReadInt64(); });

            w.Reset();
            w.WriteInt64(-1);
            byte[] negOne = w.ToArray();
            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(negOne); r.ReadUInt64(); });

            w.Reset();
            w.WriteInt64(200);
            byte[] twoHundred = w.ToArray();
            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(twoHundred); r.ReadSByte(); });

            w.Reset();
            w.WriteUInt64(70000);
            byte[] seventyK = w.ToArray();
            Assert.Throws<InvalidDataException>(() => { var r = new MsgPackReader(seventyK); r.ReadUInt16(); });
        }

        [Test]
        public void MaxDepth64IsEnforcedInBothDecodeAndSkipWhileWideFlatArraysSucceed()
        {
            // Depth 64 succeeds in both decode and Skip.
            byte[] depth64 = Enumerable.Repeat((byte)0x91, MsgPackReader.MaxDepth).Append((byte)0x01).ToArray();
            {
                var r = new MsgPackReader(depth64);
                for (int i = 0; i < MsgPackReader.MaxDepth; i++)
                {
                    Assert.That(r.ReadArrayHeader(), Is.EqualTo(1));
                }

                Assert.That(r.ReadInt32(), Is.EqualTo(1));
                Assert.That(r.Remaining, Is.Zero);
            }
            {
                var r = new MsgPackReader(depth64);
                r.Skip();
                Assert.That(r.Remaining, Is.Zero);
            }

            // Depth 65 fails in both decode and Skip.
            byte[] depth65 = Enumerable.Repeat((byte)0x91, MsgPackReader.MaxDepth + 1).Append((byte)0x01).ToArray();
            Assert.Throws<InvalidDataException>(() =>
            {
                var r = new MsgPackReader(depth65);
                for (int i = 0; i < MsgPackReader.MaxDepth + 1; i++)
                {
                    r.ReadArrayHeader();
                }
            });
            Assert.Throws<InvalidDataException>(() =>
            {
                var r = new MsgPackReader(depth65);
                r.Skip();
            });

            // Depth 64 + empty inner array (= 65 containers) also fails.
            byte[] depth64PlusEmpty = Enumerable.Repeat((byte)0x91, MsgPackReader.MaxDepth).Append((byte)0x90).ToArray();
            Assert.Throws<InvalidDataException>(() =>
            {
                var r = new MsgPackReader(depth64PlusEmpty);
                r.Skip();
            });

            // A wide flat array of 200 2-element structs stays at depth 2 and succeeds cleanly!
            var w = new MsgPackWriter();
            w.WriteArrayHeader(200);
            for (int i = 0; i < 200; i++)
            {
                w.WriteArrayHeader(2);
                w.WriteInt64(i);
                w.WriteString("row");
            }

            var flat = new MsgPackReader(w.WrittenSpan);
            int n = flat.ReadArrayHeader();
            Assert.That(n, Is.EqualTo(200));
            for (int i = 0; i < n; i++)
            {
                Assert.That(flat.ReadArrayHeader(), Is.EqualTo(2));
                Assert.That(flat.ReadInt32(), Is.EqualTo(i));
                Assert.That(flat.ReadString(), Is.EqualTo("row"));
            }

            Assert.That(flat.Remaining, Is.Zero);
        }

        [Test]
        public void SkipHandlesEveryMessagePackWireTypeIncludingExt()
        {
            var payload = new List<byte>();
            var w = new MsgPackWriter();
            w.WriteArrayHeader(12);
            w.WriteNil();
            w.WriteBool(true);
            w.WriteInt64(-50000);
            w.WriteUInt64(ulong.MaxValue);
            w.WriteSingle(1.25f);
            w.WriteDouble(2.5);
            w.WriteString("nested");
            w.WriteBytes(new byte[] { 9, 8, 7 });
            w.WriteMapHeader(2);
            w.WriteString("a");
            w.WriteArrayHeader(2);
            w.WriteInt64(1);
            w.WriteInt64(2);
            w.WriteString("b");
            w.WriteBool(false);
            payload.AddRange(w.ToArray());
            // fixext 1 (type=5, data=0xab)
            payload.AddRange(new byte[] { 0xd4, 0x05, 0xab });
            // ext 8 (len=2, type=7, data=0x01,0x02)
            payload.AddRange(new byte[] { 0xc7, 0x02, 0x07, 0x01, 0x02 });
            // trailing sentinel integer 42
            payload.Add(42);

            var r = new MsgPackReader(payload.ToArray());
            int count = r.ReadArrayHeader();
            Assert.That(count, Is.EqualTo(12));
            for (int i = 0; i < 11; i++)
            {
                r.Skip();
            }

            Assert.That(r.ReadInt32(), Is.EqualTo(42));
            Assert.That(r.Remaining, Is.Zero);
        }

        [Test]
        public void WorldListAndWorldMapSupportAllSyncKeyTypesAndNonNullEmpty()
        {
            Assert.That(WorldList<int>.Empty.Count, Is.Zero);
            Assert.That(WorldList<int>.Empty.ToArray(), Is.Not.Null.And.Empty);
            Assert.That(WorldList.Repeat(7, 3).ToArray(), Is.EqualTo(new[] { 7, 7, 7 }));

            Assert.That(WorldMap<string, int>.Empty.Count, Is.Zero);
            Assert.That(WorldMap<sbyte, int>.FromWire(new sbyte[] { 5, -2 }, new[] { 1, 2 }).Keys.ToArray(), Is.EqualTo(new sbyte[] { -2, 5 }));
            Assert.That(WorldMap<short, int>.FromWire(new short[] { 10, -10 }, new[] { 1, 2 }).Keys.ToArray(), Is.EqualTo(new short[] { -10, 10 }));
            Assert.That(WorldMap<int, int>.FromWire(new[] { 3, 1, 2 }, new[] { 30, 10, 20 })[2], Is.EqualTo(20));
            Assert.That(WorldMap<long, int>.FromWire(new[] { 9L, -9L }, new[] { 1, 2 }).Keys.ToArray(), Is.EqualTo(new[] { -9L, 9L }));
            Assert.That(WorldMap<byte, int>.FromWire(new byte[] { 200, 10 }, new[] { 1, 2 }).Keys.ToArray(), Is.EqualTo(new byte[] { 10, 200 }));
            Assert.That(WorldMap<ushort, int>.FromWire(new ushort[] { 500, 1 }, new[] { 1, 2 }).Keys.ToArray(), Is.EqualTo(new ushort[] { 1, 500 }));
            Assert.That(WorldMap<uint, int>.FromWire(new uint[] { 9u, 3u }, new[] { 1, 2 }).Keys.ToArray(), Is.EqualTo(new uint[] { 3u, 9u }));
            Assert.That(WorldMap<ulong, int>.FromWire(new ulong[] { 100UL, 1UL }, new[] { 1, 2 }).Keys.ToArray(), Is.EqualTo(new ulong[] { 1UL, 100UL }));

            // UTF-8 byte order matches Go: U+E000 sorts BEFORE U+10000 (surrogate pair in UTF-16).
            var strMap = WorldMap<string, int>.FromWire(new[] { "\U00010000", "\uE000", "a" }, new[] { 3, 2, 1 });
            Assert.That(strMap.Keys.ToArray(), Is.EqualTo(new[] { "a", "\uE000", "\U00010000" }));
        }
    }
}
