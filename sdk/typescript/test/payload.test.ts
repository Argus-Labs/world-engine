import assert from "node:assert/strict";
import test from "node:test";
import { DoubleValueSchema, FloatValueSchema } from "@bufbuild/protobuf/wkt";
import { payloadChecks } from "../src/payload.js";
import { CommandSchema, TableUpsertsSchema } from "../src/proto/worldengine/world/v2/frame_pb.js";

test("short scalar checks preserve integer width and wire rules", () => {
  const check = payloadChecks({ [CommandSchema.typeName]: { 2: { bits: 8 } } })(CommandSchema);
  check(Uint8Array.of(8, 1, 16, 127));
  check(Uint8Array.of(16, 255, 1)); // 255 still fits.
  check(Uint8Array.of(16, 128, 128, 0)); // Padded zero.
  check(Uint8Array.of(8, 1, 128, 1, 3)); // Unknown field 16.
  assert.throws(() => check(Uint8Array.of(8, 1, 16, 128, 2)), /exceeds 8 bits/);
  assert.throws(() => check(Uint8Array.of(8, 1, 16, 128)));
  assert.throws(() => check(Uint8Array.of(8, 1, 16)));
  assert.throws(() => check(Uint8Array.of(8, 1, 17, 0)), /Wrong wire type/);
});

test("fixed-width scalars must end on a field boundary", () => {
  const checks = payloadChecks();
  const float = checks(FloatValueSchema);
  const double = checks(DoubleValueSchema);
  float(Uint8Array.of(13, 1, 2, 3, 4));
  double(Uint8Array.of(9, 1, 2, 3, 4, 5, 6, 7, 8));
  assert.throws(() => float(Uint8Array.of(13, 1, 2, 3)), /Truncated/);
  assert.throws(() => double(Uint8Array.of(9, 1, 2, 3, 4, 5, 6, 7)), /Truncated/);
});

test("unpacked numeric lists still enforce their declared length", () => {
  const check = payloadChecks({ [TableUpsertsSchema.typeName]: { 2: { length: 2 } } })(TableUpsertsSchema);
  check(Uint8Array.of(16, 1, 16, 2));
  check(Uint8Array.of(18, 2, 1, 2));
  assert.throws(() => check(Uint8Array.of(16, 1)), /length 2/);
});
