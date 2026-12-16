package session

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"io"
	"sync"
	"sync/atomic"

	"github.com/golang-jwt/jwt/v5"
)

// Subscribe clients send the same signed token with many small Send calls.
// Remember only successful Ed25519 computations. The parser still checks
// claims and the authenticator still resolves the current key on every call.
// Each authenticator holds at most 4096 digests, with no tokens or claims.
type signatureCache struct {
	jwt.SigningMethodEd25519

	hashers sync.Pool

	buckets [1024]struct {
		// Keep a few entries together so two active players with the same
		// index don't continuously evict one another on alternating sends.
		slots [4]atomic.Pointer[[sha256.Size]byte]
		next  atomic.Uint32
	}
}

func (c *signatureCache) Verify(text string, signature []byte, key any) error {
	public, ok := key.(ed25519.PublicKey)
	if !ok || len(public) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize {
		return c.SigningMethodEd25519.Verify(text, signature, key)
	}

	// Fixed-width key and signature followed by the complete signing input.
	// The short index only selects a bucket. Compare all 256 bits on a hit.
	h, _ := c.hashers.Get().(hash.Hash)
	if h == nil {
		h = sha256.New()
	} else {
		h.Reset()
	}

	h.Write(public)
	h.Write(signature)
	_, _ = io.WriteString(h, text)

	var buf [sha256.Size]byte

	digest := [sha256.Size]byte(h.Sum(buf[:0]))
	c.hashers.Put(h)

	bucket := &c.buckets[int(binary.LittleEndian.Uint16(digest[:]))%len(c.buckets)]
	for i := range bucket.slots {
		if known := bucket.slots[i].Load(); known != nil && *known == digest {
			return nil
		}
	}

	if err := c.SigningMethodEd25519.Verify(text, signature, key); err != nil {
		return err
	}

	verified := digest
	next := bucket.next.Add(1) - 1
	bucket.slots[next%uint32(len(bucket.slots))].Store(&verified)

	return nil
}
