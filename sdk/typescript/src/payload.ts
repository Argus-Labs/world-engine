import { ScalarType, type DescMessage } from "@bufbuild/protobuf";
import { BinaryReader, WireType } from "@bufbuild/protobuf/wire";

// The Go lock knows array lengths and narrow integer widths that proto3
// cannot represent. Only fields with extra constraints appear here.
type Limit = { length?: number; bytes?: number; bits?: number; keyBits?: number };
export type Limits = Record<string, Record<number, Limit>>;

export const payloadDepth = 1000;

type Fields = Map<number, Rule>;
type Rule = {
  name: string;
  wire: WireType;
  bits?: number;
  nested?: Fields;
  packed?: boolean;
  length?: number;
  bytes?: number;
};

function scalar(name: string, type: ScalarType | undefined, bits?: number): Rule {
  switch (type) {
    case ScalarType.FIXED64:
    case ScalarType.SFIXED64:
    case ScalarType.DOUBLE:
      return { name, wire: WireType.Bit64 };
    case ScalarType.FLOAT:
    case ScalarType.FIXED32:
    case ScalarType.SFIXED32:
      return { name, wire: WireType.Bit32 };
    case ScalarType.STRING:
    case ScalarType.BYTES:
      return { name, wire: WireType.LengthDelimited };
    case ScalarType.SINT32:
    case ScalarType.UINT32:
      return { name, wire: WireType.Varint, bits: bits ?? 32 };
    default:
      return { name, wire: WireType.Varint, bits: 64 };
  }
}

// Compile once for a game, including recursive messages. Map entry wrappers
// count as messages when checking the protocol's nesting limit.
export function payloadChecks(limits?: Limits) {
  const cache = new Map<DescMessage, Fields>();
  function fields(schema: DescMessage): Fields {
    const known = cache.get(schema);
    if (known) return known;
    const rules: Fields = new Map();
    cache.set(schema, rules);
    for (const field of schema.fields) {
      const name = schema.typeName + "." + field.name;
      const limit = limits?.[schema.typeName]?.[field.number];
      let rule: Rule = field.message
        ? { name, wire: WireType.LengthDelimited, nested: fields(field.message) }
        : scalar(name, field.scalar, limit?.bits);
      if (limit?.bytes) rule.bytes = limit.bytes;
      if (field.fieldKind === "map") {
        const key = scalar(name + " key", field.mapKey, limit?.keyBits);
        rule = {
          name,
          wire: WireType.LengthDelimited,
          nested: new Map([
            [1, key],
            [2, rule],
          ]),
        };
      } else if (field.fieldKind === "list") {
        rule.packed = rule.wire !== WireType.LengthDelimited;
        rule.length = limit?.length;
      }
      rules.set(field.number, rule);
    }
    return rules;
  }

  return (schema: DescMessage) => {
    const rules = fields(schema);
    const widths = new Uint8Array(128);
    for (const [id, rule] of rules) {
      if (id >= 16 || rule.packed) continue;
      const tag = (id << 3) | rule.wire;
      if (rule.wire === WireType.Varint) widths[tag] = Math.floor((rule.bits ?? 64) / 7);
      if (rule.wire === WireType.Bit32) widths[tag] = 4;
      if (rule.wire === WireType.Bit64) widths[tag] = 8;
    }
    return (data: Uint8Array) => {
      if (!smallScalars(data, widths)) check(new BinaryReader(data), data, rules, data.length, 1);
    };
  };
}

// A scalar with a one-byte tag can often be checked without a second
// protobuf reader. Count only whole groups of seven bits. A longer integer
// might still fit, so leave it and all other cases to the full checker.
function smallScalars(data: Uint8Array, widths: Uint8Array) {
  let pos = 0;
  while (pos < data.length) {
    const tag = data[pos++];
    const width = widths[tag];
    if (!width) return false;
    if ((tag & 7) === WireType.Varint) {
      const stop = Math.min(pos + width, data.length);
      do {
        if (pos === stop) return false;
      } while (data[pos++] >= 128);
    } else {
      pos += width;
    }
  }
  return pos === data.length;
}

// The protobuf reader narrows oversized values. Inspect the high bits before
// that information is lost. Longer encodings with zero high bits are legal.
// A zigzag-encoded signed integer fits the same number of bits as an unsigned one.
function integer(reader: BinaryReader, data: Uint8Array, bits = 64, name = "Payload length") {
  const start = reader.pos;
  const value = reader.uint32();
  if ((reader.pos - start) * 7 > bits) {
    let i = start + Math.floor(bits / 7);
    if ((data[i] & 127) >>> bits % 7) throw new Error(name + " exceeds " + bits + " bits");
    while (++i < reader.pos) {
      if (data[i] & 127) throw new Error(name + " exceeds " + bits + " bits");
    }
  }
  return value;
}

function until(reader: BinaryReader, data: Uint8Array, end: number) {
  const size = integer(reader, data, 32);
  const stop = reader.pos + size;
  if (stop > end) throw new Error("Truncated payload field");
  return stop;
}

// Check structure before decoding values. The standard protobuf decoder
// handles merging, defaults, unknown fields and the actual values.
function check(reader: BinaryReader, data: Uint8Array, rules: Fields, end: number, depth: number) {
  if (depth > payloadDepth) throw new Error("World payload exceeds the nesting limit");
  let counts: Map<Rule, number> | undefined;
  while (reader.pos < end) {
    const [id, wire] = reader.tag();
    const rule = rules.get(id);
    if (!rule) {
      reader.skip(wire, id, payloadDepth - depth);
      continue;
    }
    let count = 1;
    if (wire === WireType.LengthDelimited && rule.packed) {
      const stop = until(reader, data, end);
      if (rule.wire === WireType.Varint) {
        count = 0;
        while (reader.pos < stop) {
          integer(reader, data, rule.bits, rule.name);
          count++;
        }
        if (reader.pos !== stop) throw new Error("Truncated packed integer");
      } else {
        count = (stop - reader.pos) / (rule.wire === WireType.Bit32 ? 4 : 8);
        if (!Number.isInteger(count)) throw new Error("Truncated packed number");
        reader.pos = stop;
      }
    } else if (wire !== rule.wire) {
      throw new Error("Wrong wire type for " + rule.name);
    } else if (wire === WireType.Varint) {
      integer(reader, data, rule.bits, rule.name);
    } else if (wire === WireType.LengthDelimited) {
      const stop = until(reader, data, end);
      if (rule.bytes && stop !== reader.pos && stop - reader.pos !== rule.bytes)
        throw new Error(rule.name + " expects a byte array of length " + rule.bytes);
      if (rule.nested) check(reader, data, rule.nested, stop, depth + 1);
      else reader.pos = stop;
    } else {
      reader.pos += wire === WireType.Bit32 ? 4 : 8;
    }
    if (rule.length && count) {
      counts ??= new Map();
      counts.set(rule, (counts.get(rule) ?? 0) + count);
    }
  }
  if (reader.pos !== end) throw new Error("Truncated payload");
  if (counts)
    for (const [rule, count] of counts) {
      if (count !== rule.length) throw new Error(rule.name + " expects an array of length " + rule.length);
    }
}
