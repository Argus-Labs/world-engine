/** Maximum decompressed baseline size (64 MiB), matching Go `sync.MaxDecompressedBaseline`. */
export const MAX_DECOMPRESSED_BASELINE = 64 * 1024 * 1024;

/**
 * Inflates a raw DEFLATE (RFC 1951) payload using the standard Web Streams
 * `DecompressionStream("deflate-raw")` API (supported natively in modern browsers and Node 22+).
 */
export async function inflateRaw(
  bytes: Uint8Array,
  maxBytes: number = MAX_DECOMPRESSED_BASELINE,
): Promise<Uint8Array> {
  if (!Number.isFinite(maxBytes) || maxBytes <= 0) {
    throw new RangeError(`Invalid maxBytes limit: ${maxBytes}`);
  }

  const input = new ReadableStream<Uint8Array<ArrayBuffer>>({
    start(controller) {
      if (bytes.byteLength > 0) {
        controller.enqueue(bytes.slice());
      }
      controller.close();
    },
  });

  const stream = input.pipeThrough(new DecompressionStream("deflate-raw"));
  const reader = stream.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;

  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        throw new Error(`Decompressed baseline exceeds limit of ${maxBytes} bytes`);
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }

  if (chunks.length === 0) return new Uint8Array(0);
  if (chunks.length === 1) return chunks[0];

  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}
