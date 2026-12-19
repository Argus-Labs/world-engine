const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

/** Maximum container nesting depth permitted in MessagePack decode and skip. */
export const MAX_DEPTH = 64;

const MAX_SAFE_BIGINT = BigInt(Number.MAX_SAFE_INTEGER);
const MIN_SAFE_BIGINT = BigInt(Number.MIN_SAFE_INTEGER);
const MAX_INT64 = 0x7fffffffffffffffn;
const MIN_INT64 = -0x8000000000000000n;
const MAX_UINT64 = 0xffffffffffffffffn;
const CANONICAL_NAN32 = 0x7fc00000;
const CANONICAL_NAN64 = 0x7ff8000000000000n;

/** Error thrown when decoding malformed, truncated, out-of-bounds, or overly nested MessagePack. */
export class MsgPackError extends Error {
  override readonly name = "MsgPackError";
}

/**
 * Sequential MessagePack reader over a byte buffer.
 *
 * Enforces pre-allocation bounds checks (`strLen <= remaining`, `binLen <= remaining`,
 * `arrayLen <= remaining`, `mapLen * 2 <= remaining`) and a nesting depth cap of
 * {@link MAX_DEPTH} across both structured reads and {@link skip}.
 */
export class MsgPackReader {
  private readonly bytes: Uint8Array;
  private readonly view: DataView;
  private pos = 0;
  private readonly stack: number[] = [];

  constructor(data: Uint8Array) {
    this.bytes = data;
    this.view = new DataView(data.buffer, data.byteOffset, data.byteLength);
  }

  /** Number of unread bytes remaining in the buffer. */
  get remaining(): number {
    return this.bytes.byteLength - this.pos;
  }

  /** Current byte offset within the buffer. */
  get offset(): number {
    return this.pos;
  }

  /** Reports whether the next unread byte is a MessagePack nil marker (0xc0). */
  isNil(): boolean {
    return this.pos < this.bytes.byteLength && this.bytes[this.pos] === 0xc0;
  }

  /** Consumes a MessagePack nil marker (0xc0). */
  readNil(): void {
    this.checkDepth();
    const tag = this.readU8();
    if (tag !== 0xc0) throw new MsgPackError(`expected nil (0xc0), got 0x${tag.toString(16)}`);
    this.finishItem();
  }

  /** Reads a MessagePack boolean (0xc2 false, 0xc3 true). */
  readBool(): boolean {
    this.checkDepth();
    const tag = this.readU8();
    if (tag === 0xc2) {
      this.finishItem();
      return false;
    }
    if (tag === 0xc3) {
      this.finishItem();
      return true;
    }
    throw new MsgPackError(`expected bool, got 0x${tag.toString(16)}`);
  }

  /** Reads a signed or non-negative MessagePack integer as a safe JS number. */
  readInt(): number {
    this.checkDepth();
    const tag = this.readU8();
    let value: number;
    if (tag <= 0x7f) {
      value = tag;
    } else if (tag >= 0xe0) {
      value = tag - 256;
    } else {
      switch (tag) {
        case 0xcc:
          value = this.readU8();
          break;
        case 0xcd:
          value = this.readU16();
          break;
        case 0xce:
          value = this.readU32();
          break;
        case 0xcf: {
          const big = this.readU64();
          if (big > MAX_SAFE_BIGINT) throw new MsgPackError("uint64 overflows safe number");
          value = Number(big);
          break;
        }
        case 0xd0:
          value = this.readI8();
          break;
        case 0xd1:
          value = this.readI16();
          break;
        case 0xd2:
          value = this.readI32();
          break;
        case 0xd3: {
          const big = this.readI64();
          if (big < MIN_SAFE_BIGINT || big > MAX_SAFE_BIGINT) {
            throw new MsgPackError("int64 overflows safe number");
          }
          value = Number(big);
          break;
        }
        default:
          throw new MsgPackError(`expected int, got 0x${tag.toString(16)}`);
      }
    }
    this.finishItem();
    return value;
  }

  /** Reads a signed or non-negative MessagePack integer, always returning a `bigint`. */
  readInt64(): bigint {
    this.checkDepth();
    const tag = this.readU8();
    let value: bigint;
    if (tag <= 0x7f) {
      value = BigInt(tag);
    } else if (tag >= 0xe0) {
      value = BigInt(tag - 256);
    } else {
      switch (tag) {
        case 0xcc:
          value = BigInt(this.readU8());
          break;
        case 0xcd:
          value = BigInt(this.readU16());
          break;
        case 0xce:
          value = BigInt(this.readU32());
          break;
        case 0xcf: {
          const big = this.readU64();
          if (big > MAX_INT64) throw new MsgPackError("uint64 overflows int64");
          value = big;
          break;
        }
        case 0xd0:
          value = BigInt(this.readI8());
          break;
        case 0xd1:
          value = BigInt(this.readI16());
          break;
        case 0xd2:
          value = BigInt(this.readI32());
          break;
        case 0xd3:
          value = this.readI64();
          break;
        default:
          throw new MsgPackError(`expected int64, got 0x${tag.toString(16)}`);
      }
    }
    this.finishItem();
    return value;
  }

  /** Reads a non-negative MessagePack integer as a safe JS number. */
  readUint(): number {
    this.checkDepth();
    const tag = this.readU8();
    let value: number;
    if (tag <= 0x7f) {
      value = tag;
    } else {
      switch (tag) {
        case 0xcc:
          value = this.readU8();
          break;
        case 0xcd:
          value = this.readU16();
          break;
        case 0xce:
          value = this.readU32();
          break;
        case 0xcf: {
          const big = this.readU64();
          if (big > MAX_SAFE_BIGINT) throw new MsgPackError("uint64 overflows safe number");
          value = Number(big);
          break;
        }
        default:
          throw new MsgPackError(`expected uint, got 0x${tag.toString(16)}`);
      }
    }
    this.finishItem();
    return value;
  }

  /** Reads a non-negative MessagePack integer, always returning a `bigint`. */
  readUint64(): bigint {
    this.checkDepth();
    const tag = this.readU8();
    let value: bigint;
    if (tag <= 0x7f) {
      value = BigInt(tag);
    } else {
      switch (tag) {
        case 0xcc:
          value = BigInt(this.readU8());
          break;
        case 0xcd:
          value = BigInt(this.readU16());
          break;
        case 0xce:
          value = BigInt(this.readU32());
          break;
        case 0xcf:
          value = this.readU64();
          break;
        default:
          throw new MsgPackError(`expected uint64, got 0x${tag.toString(16)}`);
      }
    }
    this.finishItem();
    return value;
  }

  /** Reads a MessagePack float32 (0xca). */
  readFloat32(): number {
    this.checkDepth();
    const tag = this.readU8();
    if (tag !== 0xca) throw new MsgPackError(`expected float32 (0xca), got 0x${tag.toString(16)}`);
    this.need(4);
    const value = this.view.getFloat32(this.pos, false);
    this.pos += 4;
    this.finishItem();
    return value;
  }

  /** Reads a MessagePack float64 (0xcb), widening float32 (0xca) if present. */
  readFloat64(): number {
    this.checkDepth();
    const tag = this.readU8();
    let value: number;
    if (tag === 0xcb) {
      this.need(8);
      value = this.view.getFloat64(this.pos, false);
      this.pos += 8;
    } else if (tag === 0xca) {
      this.need(4);
      value = this.view.getFloat32(this.pos, false);
      this.pos += 4;
    } else {
      throw new MsgPackError(`expected float64 (0xcb), got 0x${tag.toString(16)}`);
    }
    this.finishItem();
    return value;
  }

  /** Reads a UTF-8 MessagePack string with pre-allocation bounds check. */
  readString(): string {
    this.checkDepth();
    const tag = this.readU8();
    let len: number;
    if (tag >= 0xa0 && tag <= 0xbf) {
      len = tag & 0x1f;
    } else if (tag === 0xd9) {
      len = this.readU8();
    } else if (tag === 0xda) {
      len = this.readU16();
    } else if (tag === 0xdb) {
      len = this.readU32();
    } else {
      throw new MsgPackError(`expected string, got 0x${tag.toString(16)}`);
    }
    if (len > this.remaining) {
      throw new MsgPackError(`string length ${len} exceeds remaining ${this.remaining} bytes`);
    }
    const slice = this.bytes.subarray(this.pos, this.pos + len);
    this.pos += len;
    this.finishItem();
    return len === 0 ? "" : textDecoder.decode(slice);
  }

  /** Reads a MessagePack bin payload into a newly allocated `Uint8Array`. */
  readBytes(): Uint8Array {
    const view = this.readBytesView();
    return view.slice();
  }

  /** Reads a MessagePack bin payload as a zero-copy view over the underlying buffer. */
  readBytesView(): Uint8Array {
    this.checkDepth();
    const tag = this.readU8();
    let len: number;
    if (tag === 0xc4) {
      len = this.readU8();
    } else if (tag === 0xc5) {
      len = this.readU16();
    } else if (tag === 0xc6) {
      len = this.readU32();
    } else {
      throw new MsgPackError(`expected bytes, got 0x${tag.toString(16)}`);
    }
    if (len > this.remaining) {
      throw new MsgPackError(`bytes length ${len} exceeds remaining ${this.remaining} bytes`);
    }
    const slice = this.bytes.subarray(this.pos, this.pos + len);
    this.pos += len;
    this.finishItem();
    return slice;
  }

  /** Reads a MessagePack array header, verifying `len <= remaining` and nesting depth. */
  readArrayHeader(): number {
    this.checkDepth();
    const tag = this.readU8();
    let len: number;
    if (tag >= 0x90 && tag <= 0x9f) {
      len = tag & 0x0f;
    } else if (tag === 0xdc) {
      len = this.readU16();
    } else if (tag === 0xdd) {
      len = this.readU32();
    } else {
      throw new MsgPackError(`expected array, got 0x${tag.toString(16)}`);
    }
    if (len > this.remaining) {
      throw new MsgPackError(`array length ${len} exceeds remaining ${this.remaining} bytes`);
    }
    this.enterContainer(len);
    return len;
  }

  /** Reads a MessagePack map header, verifying `len * 2 <= remaining` and nesting depth. */
  readMapHeader(): number {
    this.checkDepth();
    const tag = this.readU8();
    let len: number;
    if (tag >= 0x80 && tag <= 0x8f) {
      len = tag & 0x0f;
    } else if (tag === 0xde) {
      len = this.readU16();
    } else if (tag === 0xdf) {
      len = this.readU32();
    } else {
      throw new MsgPackError(`expected map, got 0x${tag.toString(16)}`);
    }
    if (len * 2 > this.remaining) {
      throw new MsgPackError(`map length ${len} exceeds remaining ${this.remaining} bytes`);
    }
    this.enterContainer(len * 2);
    return len;
  }

  /** Skips one complete MessagePack value, enforcing length bounds and {@link MAX_DEPTH}. */
  skip(): void {
    this.skipValue(this.stack.length);
    this.finishItem();
  }

  private skipValue(depth: number): void {
    if (depth >= MAX_DEPTH) {
      throw new MsgPackError(`maximum nesting depth (${MAX_DEPTH}) exceeded`);
    }
    const tag = this.readU8();
    // Positive fixint, negative fixint, nil, bool
    if (tag <= 0x7f || tag >= 0xe0 || tag === 0xc0 || tag === 0xc2 || tag === 0xc3) {
      return;
    }
    // Fixstr
    if (tag >= 0xa0 && tag <= 0xbf) {
      this.skipBytes(tag & 0x1f);
      return;
    }
    // Fixarray
    if (tag >= 0x90 && tag <= 0x9f) {
      this.skipItems(tag & 0x0f, depth + 1);
      return;
    }
    // Fixmap
    if (tag >= 0x80 && tag <= 0x8f) {
      this.skipItems((tag & 0x0f) * 2, depth + 1);
      return;
    }
    switch (tag) {
      case 0xcc:
      case 0xd0:
        this.skipBytes(1);
        return;
      case 0xcd:
      case 0xd1:
      case 0xd4:
        this.skipBytes(2);
        return;
      case 0xd5:
        this.skipBytes(3);
        return;
      case 0xca:
      case 0xce:
      case 0xd2:
        this.skipBytes(4);
        return;
      case 0xd6:
        this.skipBytes(5);
        return;
      case 0xcb:
      case 0xcf:
      case 0xd3:
        this.skipBytes(8);
        return;
      case 0xd7:
        this.skipBytes(9);
        return;
      case 0xd8:
        this.skipBytes(17);
        return;
      case 0xc4:
      case 0xd9:
        this.skipBytes(this.readU8());
        return;
      case 0xc5:
      case 0xda:
        this.skipBytes(this.readU16());
        return;
      case 0xc6:
      case 0xdb:
        this.skipBytes(this.readU32());
        return;
      case 0xc7:
        this.skipBytes(this.readU8() + 1);
        return;
      case 0xc8:
        this.skipBytes(this.readU16() + 1);
        return;
      case 0xc9:
        this.skipBytes(this.readU32() + 1);
        return;
      case 0xdc:
        this.skipItems(this.readU16(), depth + 1);
        return;
      case 0xdd:
        this.skipItems(this.readU32(), depth + 1);
        return;
      case 0xde:
        this.skipItems(this.readU16() * 2, depth + 1);
        return;
      case 0xdf:
        this.skipItems(this.readU32() * 2, depth + 1);
        return;
      default:
        throw new MsgPackError(`invalid msgpack tag 0x${tag.toString(16)}`);
    }
  }

  private skipBytes(n: number): void {
    if (n < 0 || n > this.remaining) {
      throw new MsgPackError(`skip length ${n} exceeds remaining ${this.remaining} bytes`);
    }
    this.pos += n;
  }

  private skipItems(count: number, childDepth: number): void {
    if (count < 0 || count > this.remaining) {
      throw new MsgPackError(`container count ${count} exceeds remaining ${this.remaining} bytes`);
    }
    for (let i = 0; i < count; i++) {
      this.skipValue(childDepth);
    }
  }

  private checkDepth(): void {
    if (this.stack.length >= MAX_DEPTH) {
      throw new MsgPackError(`maximum nesting depth (${MAX_DEPTH}) exceeded`);
    }
  }

  private enterContainer(itemCount: number): void {
    if (this.stack.length > 0) {
      this.stack[this.stack.length - 1]--;
    }
    if (itemCount > 0) {
      this.stack.push(itemCount);
    } else {
      this.popCompleted();
    }
  }

  private finishItem(): void {
    if (this.stack.length > 0) {
      this.stack[this.stack.length - 1]--;
      this.popCompleted();
    }
  }

  private popCompleted(): void {
    while (this.stack.length > 0 && this.stack[this.stack.length - 1] === 0) {
      this.stack.pop();
    }
  }

  private need(n: number): void {
    if (n > this.remaining) {
      throw new MsgPackError(`unexpected EOF: need ${n} bytes, have ${this.remaining}`);
    }
  }

  private readU8(): number {
    this.need(1);
    return this.bytes[this.pos++];
  }

  private readI8(): number {
    this.need(1);
    const v = this.view.getInt8(this.pos);
    this.pos += 1;
    return v;
  }

  private readU16(): number {
    this.need(2);
    const v = this.view.getUint16(this.pos, false);
    this.pos += 2;
    return v;
  }

  private readI16(): number {
    this.need(2);
    const v = this.view.getInt16(this.pos, false);
    this.pos += 2;
    return v;
  }

  private readU32(): number {
    this.need(4);
    const v = this.view.getUint32(this.pos, false);
    this.pos += 4;
    return v;
  }

  private readI32(): number {
    this.need(4);
    const v = this.view.getInt32(this.pos, false);
    this.pos += 4;
    return v;
  }

  private readU64(): bigint {
    this.need(8);
    const v = this.view.getBigUint64(this.pos, false);
    this.pos += 8;
    return v;
  }

  private readI64(): bigint {
    this.need(8);
    const v = this.view.getBigInt64(this.pos, false);
    this.pos += 8;
    return v;
  }
}

/**
 * Sequential MessagePack writer producing canonical compact wire encodings matching `world/msgpack`.
 */
export class MsgPackWriter {
  private buf: Uint8Array;
  private view: DataView;
  private pos = 0;

  constructor(initialCapacity = 256) {
    const cap = Math.max(16, initialCapacity);
    this.buf = new Uint8Array(cap);
    this.view = new DataView(this.buf.buffer);
  }

  /** Number of bytes currently written. */
  get length(): number {
    return this.pos;
  }

  /** Resets the write position to 0, retaining the underlying buffer. */
  reset(): void {
    this.pos = 0;
  }

  /** Returns a fresh `Uint8Array` containing the written bytes. */
  toUint8Array(): Uint8Array {
    return this.buf.slice(0, this.pos);
  }

  /** Writes a MessagePack nil marker (0xc0). */
  writeNil(): void {
    this.ensure(1);
    this.buf[this.pos++] = 0xc0;
  }

  /** Writes a MessagePack boolean (0xc2 false, 0xc3 true). */
  writeBool(v: boolean): void {
    this.ensure(1);
    this.buf[this.pos++] = v ? 0xc3 : 0xc2;
  }

  /** Writes a non-negative integer in its shortest MessagePack unsigned encoding. */
  writeUint(v: number): void {
    if (!Number.isSafeInteger(v) || v < 0) {
      throw new RangeError(`Expected a non-negative safe integer, got ${v}`);
    }
    if (v <= 0x7f) {
      this.ensure(1);
      this.buf[this.pos++] = v;
    } else if (v <= 0xff) {
      this.ensure(2);
      this.buf[this.pos++] = 0xcc;
      this.buf[this.pos++] = v;
    } else if (v <= 0xffff) {
      this.ensure(3);
      this.buf[this.pos++] = 0xcd;
      this.view.setUint16(this.pos, v, false);
      this.pos += 2;
    } else if (v <= 0xffffffff) {
      this.ensure(5);
      this.buf[this.pos++] = 0xce;
      this.view.setUint32(this.pos, v, false);
      this.pos += 4;
    } else {
      this.ensure(9);
      this.buf[this.pos++] = 0xcf;
      this.view.setBigUint64(this.pos, BigInt(v), false);
      this.pos += 8;
    }
  }

  /** Writes an unsigned 64-bit `bigint` in its shortest MessagePack unsigned encoding. */
  writeUint64(v: bigint): void {
    if (v < 0n || v > MAX_UINT64) {
      throw new RangeError(`Expected uint64 bigint, got ${v}`);
    }
    if (v <= 0x7fn) {
      this.ensure(1);
      this.buf[this.pos++] = Number(v);
    } else if (v <= 0xffn) {
      this.ensure(2);
      this.buf[this.pos++] = 0xcc;
      this.buf[this.pos++] = Number(v);
    } else if (v <= 0xffffn) {
      this.ensure(3);
      this.buf[this.pos++] = 0xcd;
      this.view.setUint16(this.pos, Number(v), false);
      this.pos += 2;
    } else if (v <= 0xffffffffn) {
      this.ensure(5);
      this.buf[this.pos++] = 0xce;
      this.view.setUint32(this.pos, Number(v), false);
      this.pos += 4;
    } else {
      this.ensure(9);
      this.buf[this.pos++] = 0xcf;
      this.view.setBigUint64(this.pos, v, false);
      this.pos += 8;
    }
  }

  /** Writes a signed integer in its shortest MessagePack integer encoding. */
  writeInt(v: number): void {
    if (!Number.isSafeInteger(v)) {
      throw new RangeError(`Expected a safe integer, got ${v}`);
    }
    if (v >= 0) {
      this.writeUint(v);
      return;
    }
    if (v >= -32) {
      this.ensure(1);
      this.buf[this.pos++] = v & 0xff;
    } else if (v >= -128) {
      this.ensure(2);
      this.buf[this.pos++] = 0xd0;
      this.buf[this.pos++] = v & 0xff;
    } else if (v >= -32768) {
      this.ensure(3);
      this.buf[this.pos++] = 0xd1;
      this.view.setInt16(this.pos, v, false);
      this.pos += 2;
    } else if (v >= -2147483648) {
      this.ensure(5);
      this.buf[this.pos++] = 0xd2;
      this.view.setInt32(this.pos, v, false);
      this.pos += 4;
    } else {
      this.ensure(9);
      this.buf[this.pos++] = 0xd3;
      this.view.setBigInt64(this.pos, BigInt(v), false);
      this.pos += 8;
    }
  }

  /** Writes a signed 64-bit `bigint` in its shortest MessagePack integer encoding. */
  writeInt64(v: bigint): void {
    if (v < MIN_INT64 || v > MAX_INT64) {
      throw new RangeError(`Expected int64 bigint, got ${v}`);
    }
    if (v >= 0n) {
      this.writeUint64(v);
      return;
    }
    if (v >= -32n) {
      this.ensure(1);
      this.buf[this.pos++] = Number(v & 0xffn);
    } else if (v >= -128n) {
      this.ensure(2);
      this.buf[this.pos++] = 0xd0;
      this.buf[this.pos++] = Number(v & 0xffn);
    } else if (v >= -32768n) {
      this.ensure(3);
      this.buf[this.pos++] = 0xd1;
      this.view.setInt16(this.pos, Number(v), false);
      this.pos += 2;
    } else if (v >= -2147483648n) {
      this.ensure(5);
      this.buf[this.pos++] = 0xd2;
      this.view.setInt32(this.pos, Number(v), false);
      this.pos += 4;
    } else {
      this.ensure(9);
      this.buf[this.pos++] = 0xd3;
      this.view.setBigInt64(this.pos, v, false);
      this.pos += 8;
    }
  }

  /** Writes a MessagePack float32 (0xca), normalizing NaN to canonical quiet NaN (`0x7fc00000`). */
  writeFloat32(v: number): void {
    this.ensure(5);
    this.buf[this.pos++] = 0xca;
    if (Number.isNaN(v)) {
      this.view.setUint32(this.pos, CANONICAL_NAN32, false);
    } else {
      this.view.setFloat32(this.pos, v, false);
    }
    this.pos += 4;
  }

  /** Writes a MessagePack float64 (0xcb), normalizing NaN to canonical quiet NaN (`0x7ff8000000000000`). */
  writeFloat64(v: number): void {
    this.ensure(9);
    this.buf[this.pos++] = 0xcb;
    if (Number.isNaN(v)) {
      this.view.setBigUint64(this.pos, CANONICAL_NAN64, false);
    } else {
      this.view.setFloat64(this.pos, v, false);
    }
    this.pos += 8;
  }

  /** Writes a UTF-8 MessagePack string. */
  writeString(v: string): void {
    const encoded = v.length === 0 ? undefined : textEncoder.encode(v);
    const n = encoded ? encoded.byteLength : 0;
    if (n <= 31) {
      this.ensure(1 + n);
      this.buf[this.pos++] = 0xa0 | n;
    } else if (n <= 0xff) {
      this.ensure(2 + n);
      this.buf[this.pos++] = 0xd9;
      this.buf[this.pos++] = n;
    } else if (n <= 0xffff) {
      this.ensure(3 + n);
      this.buf[this.pos++] = 0xda;
      this.view.setUint16(this.pos, n, false);
      this.pos += 2;
    } else if (n <= 0xffffffff) {
      this.ensure(5 + n);
      this.buf[this.pos++] = 0xdb;
      this.view.setUint32(this.pos, n, false);
      this.pos += 4;
    } else {
      throw new RangeError(`String byte length ${n} exceeds uint32`);
    }
    if (encoded) {
      this.buf.set(encoded, this.pos);
      this.pos += n;
    }
  }

  /** Writes a MessagePack bin payload. */
  writeBytes(v: Uint8Array): void {
    const n = v.byteLength;
    if (n <= 0xff) {
      this.ensure(2 + n);
      this.buf[this.pos++] = 0xc4;
      this.buf[this.pos++] = n;
    } else if (n <= 0xffff) {
      this.ensure(3 + n);
      this.buf[this.pos++] = 0xc5;
      this.view.setUint16(this.pos, n, false);
      this.pos += 2;
    } else if (n <= 0xffffffff) {
      this.ensure(5 + n);
      this.buf[this.pos++] = 0xc6;
      this.view.setUint32(this.pos, n, false);
      this.pos += 4;
    } else {
      throw new RangeError(`Bytes length ${n} exceeds uint32`);
    }
    if (n > 0) {
      this.buf.set(v, this.pos);
      this.pos += n;
    }
  }

  /** Writes a MessagePack array header of length `n`. */
  writeArrayHeader(n: number): void {
    if (!Number.isInteger(n) || n < 0 || n > 0xffffffff) {
      throw new RangeError(`Invalid array length ${n}`);
    }
    if (n <= 15) {
      this.ensure(1);
      this.buf[this.pos++] = 0x90 | n;
    } else if (n <= 0xffff) {
      this.ensure(3);
      this.buf[this.pos++] = 0xdc;
      this.view.setUint16(this.pos, n, false);
      this.pos += 2;
    } else {
      this.ensure(5);
      this.buf[this.pos++] = 0xdd;
      this.view.setUint32(this.pos, n, false);
      this.pos += 4;
    }
  }

  /** Writes a MessagePack map header of length `n`. */
  writeMapHeader(n: number): void {
    if (!Number.isInteger(n) || n < 0 || n > 0xffffffff) {
      throw new RangeError(`Invalid map length ${n}`);
    }
    if (n <= 15) {
      this.ensure(1);
      this.buf[this.pos++] = 0x80 | n;
    } else if (n <= 0xffff) {
      this.ensure(3);
      this.buf[this.pos++] = 0xde;
      this.view.setUint16(this.pos, n, false);
      this.pos += 2;
    } else {
      this.ensure(5);
      this.buf[this.pos++] = 0xdf;
      this.view.setUint32(this.pos, n, false);
      this.pos += 4;
    }
  }

  private ensure(extra: number): void {
    const needed = this.pos + extra;
    if (needed <= this.buf.byteLength) return;
    let nextCap = this.buf.byteLength * 2;
    while (nextCap < needed) nextCap *= 2;
    const grown = new Uint8Array(nextCap);
    grown.set(this.buf.subarray(0, this.pos));
    this.buf = grown;
    this.view = new DataView(this.buf.buffer);
  }
}
