import assert from "node:assert/strict";
import test from "node:test";
import { deflateRawSync } from "node:zlib";
import {
  MAX_DEPTH,
  MsgPackError,
  MsgPackReader,
  MsgPackWriter,
  inflateRaw,
} from "@argus-labs/world";

test("msgpack round-trips booleans, nil, ints, uints, strict bigints, floats, strings, bytes", () => {
  const w = new MsgPackWriter();

  // Nil & bool
  w.writeNil();
  w.writeBool(false);
  w.writeBool(true);

  // Signed ints across all encoding widths
  const ints = [0, 1, 127, 128, 255, 256, 65535, 65536, 0x7fffffff, -1, -32, -33, -128, -129, -32768, -32769, -2147483648];
  for (const v of ints) w.writeInt(v);

  // Unsigned ints across all encoding widths
  const uints = [0, 1, 127, 128, 255, 256, 65535, 65536, 0xffffffff];
  for (const v of uints) w.writeUint(v);

  // Strict int64 bigints (including small values 0n, 42n, -1n and full 64-bit extremes)
  const i64s = [
    0n,
    42n,
    -1n,
    -32n,
    -33n,
    -128n,
    -32768n,
    -2147483648n,
    -9223372036854775808n,
    9007199254740993n,
    9223372036854775807n,
  ];
  for (const v of i64s) w.writeInt64(v);

  // Strict uint64 / ID bigints (including small values 0n, 42n and max uint64)
  const u64s = [0n, 1n, 42n, 255n, 65535n, 0xffffffffn, 9007199254740993n, 18446744073709551615n];
  for (const v of u64s) w.writeUint64(v);

  // Floats including -0, Infinity, NaN
  w.writeFloat32(1.5);
  w.writeFloat32(-0);
  w.writeFloat32(Number.NaN);
  w.writeFloat64(-123456.7890123);
  w.writeFloat64(-0);
  w.writeFloat64(Number.POSITIVE_INFINITY);
  w.writeFloat64(Number.NaN);

  // Strings across widths + UTF-8
  const strs = ["", "hello", "a".repeat(31), "b".repeat(32), "c".repeat(300), "こんにちは🚀"];
  for (const s of strs) w.writeString(s);

  // Bytes across widths
  const bins = [new Uint8Array(0), new Uint8Array([1, 2, 3]), new Uint8Array(300).fill(0xab)];
  for (const b of bins) w.writeBytes(b);

  // Read back from a subarray with non-zero byteOffset to verify offset handling!
  const encoded = w.toUint8Array();
  const padded = new Uint8Array(encoded.byteLength + 11);
  padded.set(encoded, 7);
  const r = new MsgPackReader(padded.subarray(7, 7 + encoded.byteLength));

  assert.equal(r.isNil(), true);
  r.readNil();
  assert.equal(r.isNil(), false);
  assert.equal(r.readBool(), false);
  assert.equal(r.readBool(), true);

  for (const expected of ints) {
    assert.equal(r.readInt(), expected);
  }
  for (const expected of uints) {
    assert.equal(r.readUint(), expected);
  }
  for (const expected of i64s) {
    const got = r.readInt64();
    assert.equal(typeof got, "bigint");
    assert.equal(got, expected);
  }
  for (const expected of u64s) {
    const got = r.readUint64();
    assert.equal(typeof got, "bigint");
    assert.equal(got, expected);
  }

  assert.equal(r.readFloat32(), 1.5);
  assert.ok(Object.is(r.readFloat32(), -0));
  assert.ok(Number.isNaN(r.readFloat32()));
  assert.equal(r.readFloat64(), -123456.7890123);
  assert.ok(Object.is(r.readFloat64(), -0));
  assert.equal(r.readFloat64(), Number.POSITIVE_INFINITY);
  assert.ok(Number.isNaN(r.readFloat64()));

  for (const expected of strs) {
    assert.equal(r.readString(), expected);
  }
  for (const expected of bins) {
    const got = r.readBytes();
    assert.deepEqual(got, expected);
    // Verify readBytes returns an independent copy
    if (got.length > 0) {
      got[0] ^= 0xff;
      assert.notEqual(got[0], expected[0]);
    }
  }
  assert.equal(r.remaining, 0);
});

test("canonical quiet NaN bytes and float32 widening match Go world/msgpack", () => {
  const w = new MsgPackWriter();
  w.writeFloat32(Number.NaN);
  assert.deepEqual(w.toUint8Array(), new Uint8Array([0xca, 0x7f, 0xc0, 0x00, 0x00]));

  w.reset();
  assert.equal(w.length, 0);
  w.writeFloat64(Number.NaN);
  assert.deepEqual(
    w.toUint8Array(),
    new Uint8Array([0xcb, 0x7f, 0xf8, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00]),
  );

  // readFloat64 widens float32 (0xca)
  w.reset();
  w.writeFloat32(2.25);
  const r = new MsgPackReader(w.toUint8Array());
  assert.equal(r.readFloat64(), 2.25);
  assert.equal(r.remaining, 0);
});

test("collections, tolerant struct decode, and skip cover all msgpack formats", () => {
  const w = new MsgPackWriter();

  // Struct with 5 fields, where V1 reader only reads first 2 and skips 3 complex trailing values
  w.writeArrayHeader(5);
  w.writeUint64(99n);
  w.writeString("hero");
  // Trailing field 2: nested map of arrays
  w.writeMapHeader(2);
  w.writeString("k1");
  w.writeArrayHeader(2);
  w.writeInt(-500);
  w.writeBytes(new Uint8Array([9, 8, 7]));
  w.writeString("k2");
  w.writeFloat64(3.14);
  // Trailing field 3: array16 (16 elements)
  w.writeArrayHeader(16);
  for (let i = 0; i < 16; i++) w.writeUint(i);
  // Trailing field 4: nil
  w.writeNil();

  const r = new MsgPackReader(w.toUint8Array());
  const len = r.readArrayHeader();
  assert.equal(len, 5);
  assert.equal(r.readUint64(), 99n);
  assert.equal(r.readString(), "hero");
  for (let i = 2; i < len; i++) r.skip();
  assert.equal(r.remaining, 0);

  // Skip ext formats (fixext1/2/4/8/16 and ext8/16/32)
  const extStream = new Uint8Array([
    0xd4, 1, 0xaa, // fixext 1
    0xd5, 1, 1, 2, // fixext 2
    0xd6, 1, 1, 2, 3, 4, // fixext 4
    0xd7, 1, 1, 2, 3, 4, 5, 6, 7, 8, // fixext 8
    0xd8, 1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, // fixext 16
    0xc7, 2, 5, 0x10, 0x20, // ext 8 (len=2, type=5, 2 bytes)
    0xc8, 0, 1, 5, 0x30, // ext 16 (len=1)
    0xc9, 0, 0, 0, 1, 5, 0x40, // ext 32 (len=1)
  ]);
  const er = new MsgPackReader(extStream);
  for (let i = 0; i < 8; i++) er.skip();
  assert.equal(er.remaining, 0);
});

test("untrusted input length bounds, truncation, and type errors reject before allocating", () => {
  const cases: Array<[string, Uint8Array, (r: MsgPackReader) => unknown]> = [
    ["huge_array32", new Uint8Array([0xdd, 0xff, 0xff, 0xff, 0xff]), (r) => r.readArrayHeader()],
    ["huge_array16", new Uint8Array([0xdc, 0xff, 0xff, 0x01]), (r) => r.readArrayHeader()],
    ["huge_map32", new Uint8Array([0xdf, 0xff, 0xff, 0xff, 0xff]), (r) => r.readMapHeader()],
    // mapLen (2) <= remaining (3), but mapLen * 2 (4) > remaining (3)
    ["map_len_times_2_bound", new Uint8Array([0x82, 0x01, 0x02, 0x03]), (r) => r.readMapHeader()],
    ["huge_str32", new Uint8Array([0xdb, 0xff, 0xff, 0xff, 0xff]), (r) => r.readString()],
    ["huge_bin32", new Uint8Array([0xc6, 0xff, 0xff, 0xff, 0xff]), (r) => r.readBytes()],
    ["skip_huge_array32", new Uint8Array([0xdd, 0xff, 0xff, 0xff, 0xff]), (r) => r.skip()],
    ["skip_huge_map32", new Uint8Array([0xdf, 0xff, 0xff, 0xff, 0xff]), (r) => r.skip()],
    ["skip_huge_str32", new Uint8Array([0xdb, 0xff, 0xff, 0xff, 0xff]), (r) => r.skip()],
    ["skip_huge_ext32", new Uint8Array([0xc9, 0xff, 0xff, 0xff, 0xff, 0x01]), (r) => r.skip()],
    ["truncated_u64", new Uint8Array([0xcf, 0x01, 0x02]), (r) => r.readUint64()],
    ["empty_buffer", new Uint8Array(0), (r) => r.readBool()],
    ["invalid_tag_c1", new Uint8Array([0xc1]), (r) => r.skip()],
    ["negative_as_uint", new Uint8Array([0xff]), (r) => r.readUint()],
    ["negative_as_uint64", new Uint8Array([0xff]), (r) => r.readUint64()],
    [
      "uint64_overflow_int64",
      new Uint8Array([0xcf, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00]),
      (r) => r.readInt64(),
    ],
    [
      "uint64_overflow_safe_number",
      new Uint8Array([0xcf, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff]),
      (r) => r.readUint(),
    ],
  ];

  for (const [name, raw, fn] of cases) {
    assert.throws(() => fn(new MsgPackReader(raw)), MsgPackError, name);
  }
});

test("nesting depth cap MAX_DEPTH=64 is enforced in both structured reads and skip()", () => {
  // 63 nested 1-element arrays wrapping a scalar -> total depth 64 (ALLOWED)
  const okNested = new Uint8Array(MAX_DEPTH);
  okNested.fill(0x91, 0, MAX_DEPTH - 1);
  okNested[MAX_DEPTH - 1] = 0x2a;

  const rOk = new MsgPackReader(okNested);
  for (let i = 0; i < MAX_DEPTH - 1; i++) assert.equal(rOk.readArrayHeader(), 1);
  assert.equal(rOk.readInt(), 42);
  assert.equal(rOk.remaining, 0);

  const rSkipOk = new MsgPackReader(okNested);
  rSkipOk.skip();
  assert.equal(rSkipOk.remaining, 0);

  // 64 nested 1-element arrays wrapping a scalar -> depth 65 (REJECTED in both read & skip)
  const tooDeep = new Uint8Array(MAX_DEPTH + 1);
  tooDeep.fill(0x91, 0, MAX_DEPTH);
  tooDeep[MAX_DEPTH] = 0x01;

  assert.throws(() => {
    const r = new MsgPackReader(tooDeep);
    for (let i = 0; i < MAX_DEPTH; i++) r.readArrayHeader();
    r.readInt();
  }, MsgPackError);

  assert.throws(() => {
    new MsgPackReader(tooDeep).skip();
  }, MsgPackError);

  // 65 nested arrays -> 65th header itself rejects before reading child
  const wayTooDeep = new Uint8Array(MAX_DEPTH + 6);
  wayTooDeep.fill(0x91, 0, MAX_DEPTH + 5);
  wayTooDeep[MAX_DEPTH + 5] = 0x01;

  assert.throws(() => {
    const r = new MsgPackReader(wayTooDeep);
    for (let i = 0; i < MAX_DEPTH + 5; i++) r.readArrayHeader();
  }, MsgPackError);

  assert.throws(() => {
    new MsgPackReader(wayTooDeep).skip();
  }, MsgPackError);

  // 200 sibling arrays at depth 2 must succeed (proves container stack pops completed siblings)
  const w = new MsgPackWriter();
  w.writeArrayHeader(200);
  for (let i = 0; i < 200; i++) {
    w.writeArrayHeader(1);
    w.writeUint(i);
  }
  const sr = new MsgPackReader(w.toUint8Array());
  const n = sr.readArrayHeader();
  assert.equal(n, 200);
  for (let i = 0; i < n; i++) {
    assert.equal(sr.readArrayHeader(), 1);
    assert.equal(sr.readUint(), i);
  }
  assert.equal(sr.remaining, 0);

  // Struct whose trailing skipped field exceeds remaining depth budget must reject
  const structTooDeep = new Uint8Array(MAX_DEPTH + 2);
  structTooDeep[0] = 0x92; // 2-field struct (depth 1)
  structTooDeep[1] = 0x07; // field 0 = 7
  structTooDeep.fill(0x91, 2, MAX_DEPTH + 1); // 63 nested arrays -> inner scalar at depth 65
  structTooDeep[MAX_DEPTH + 1] = 0x01;
  assert.throws(() => {
    const r = new MsgPackReader(structTooDeep);
    assert.equal(r.readArrayHeader(), 2);
    assert.equal(r.readInt(), 7);
    r.skip();
  }, MsgPackError);
});

test("inflateRaw inflates raw DEFLATE payloads and enforces maxBytes limit", async () => {
  const payload = new TextEncoder().encode("world-engine-slim-v4-baseline-".repeat(400));
  const compressed = new Uint8Array(deflateRawSync(payload));
  assert.ok(compressed.byteLength < payload.byteLength);

  const inflated = await inflateRaw(compressed);
  assert.deepEqual(inflated, payload);

  // Empty payload
  const emptyCompressed = new Uint8Array(deflateRawSync(new Uint8Array(0)));
  assert.deepEqual(await inflateRaw(emptyCompressed), new Uint8Array(0));

  // Zip-bomb / limit enforcement
  await assert.rejects(inflateRaw(compressed, 1024), /exceeds limit/);

  // Corrupt stream rejects
  await assert.rejects(inflateRaw(new Uint8Array([0xff, 0xff, 0xff, 0xff])));
});
