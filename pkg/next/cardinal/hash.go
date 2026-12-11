package cardinal

import (
	"encoding/binary"
	"math/bits"
	"unsafe"
)

// The digest must be the same in every process and on every machine a shard runs on, so it cannot
// use hash/maphash (seeded per process) or the runtime's memory hash (which differs by CPU). This
// is a folded-multiply hash in the style of wyhash, written out so its output is fixed by this
// file. It detects divergence; it does not resist an adversary.
//
// A value is hashed from its memory: runs of scalar bytes in field order, skipping padding. Where
// one run ends and the next begins follows the struct layout, which amd64 and arm64 share. A
// 32-bit or big-endian build would lay values out differently and compute a different digest for
// the same state.
const (
	hashK0 uint64 = 0xa0761d6478bd642f
	hashK1 uint64 = 0xe7037ed1a0b428db
	hashK2 uint64 = 0x8ebc6af09c88c6e3
	hashK3 uint64 = 0x589965cc75374cc3

	wordBytes = 8
)

// fold multiplies to 128 bits and xors the halves together.
func fold(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	return hi ^ lo
}

// mix absorbs one word into a running hash.
func mix(h, w uint64) uint64 {
	return fold(h^w, hashK1)
}

// hashBytes absorbs n bytes at p, a word at a time, read little-endian on every architecture. It
// never reads past p+n. A run that is a whole number of words hashes the same whether it is
// absorbed in one call or several.
func hashBytes(h uint64, p unsafe.Pointer, n uintptr) uint64 {
	// A slice, not pointer arithmetic: stepping a pointer to one past the end is not valid Go.
	b := unsafe.Slice((*byte)(p), n)

	for ; len(b) >= wordBytes; b = b[wordBytes:] {
		h = mix(h, binary.LittleEndian.Uint64(b))
	}

	if len(b) == 0 {
		return h
	}

	// The last 1 to 7 bytes, with their count in the top byte so "ab" and "ab\x00" differ.
	w := uint64(len(b)) << 56
	for i, c := range b {
		w |= uint64(c) << (wordBytes * i)
	}

	return mix(h, w)
}

// hashString absorbs a string's length and bytes.
func hashString(h uint64, s string) uint64 {
	h = mix(h, uint64(len(s)))
	if s == "" {
		return h
	}

	return hashBytes(h, unsafe.Pointer(unsafe.StringData(s)), uintptr(len(s)))
}

// nameSeed derives a table's or singleton's digest seed from its wire name, so the shard digest
// does not depend on registration order.
func nameSeed(name string) uint64 {
	return fold(hashString(hashK0, name)^hashK2, hashK3)
}

// rowKey mixes a table's seed with a row's dense position and entity. The digest sums
// rowTerm(rowKey, rowHash) over a table's rows, so it depends on the dense order and can still be
// updated one row at a time.
func rowKey(seed uint64, pos int, e Entity) uint64 {
	//nolint:gosec // G115: pos is a non-negative dense index.
	return fold(fold(seed^uint64(pos), hashK1)^uint64(e), hashK3)
}

// rowTerm is one row's contribution to its table's digest.
func rowTerm(key, rowHash uint64) uint64 {
	return fold(key^rowHash, hashK2)
}

// memEqual reports whether the n bytes at a and b are the same.
func memEqual(a, b unsafe.Pointer, n uintptr) bool {
	return unsafe.String((*byte)(a), int(n)) == unsafe.String((*byte)(b), int(n))
}
