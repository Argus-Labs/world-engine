// Package sync encodes Slim v4 WebSocket frames (Baseline, CompressedBaseline, Tick, Goodbye,
// ServerHello, ClientHello, CommandBatch) and decodes them on Go clients via [Mirror].
//
// Public tick deltas and broadcast events are encoded once per tick into a shared block so every
// quiet session receives the same pre-framed bytes by reference. Events carry a per-tick OrderIdx
// so clients merge shared Broadcast and per-player To runs into exact emission order.
package sync

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"

	"github.com/argus-labs/world-engine/world/msgpack"
)

// Client-to-server frame kinds.
const (
	ClientFrameHello        uint8 = 1
	ClientFrameCommandBatch uint8 = 2
)

// Server-to-client frame kinds.
const (
	ServerFrameHello              uint8 = 1
	ServerFrameBaseline           uint8 = 2
	ServerFrameTick               uint8 = 3
	ServerFrameGoodbye            uint8 = 4
	ServerFrameCompressedBaseline uint8 = 5
)

// HelloStatus classifies a ServerHello outcome.
type HelloStatus uint8

const (
	HelloOK             HelloStatus = 1
	HelloUpdateRequired HelloStatus = 2
	HelloUnauthorized   HelloStatus = 3
	HelloRejected       HelloStatus = 4
	HelloServerOlder    HelloStatus = 5
)

// GoodbyeReason explains why the shard closed an established session.
type GoodbyeReason uint8

const (
	GoodbyeReplaced GoodbyeReason = 1
	GoodbyeFlooded  GoodbyeReason = 2
	GoodbyeLagged   GoodbyeReason = 3
	GoodbyeStopping GoodbyeReason = 4
)

const (
	// BaselineCompressThreshold is the byte size above which a Baseline is sent as
	// ServerFrameCompressedBaseline (raw DEFLATE).
	BaselineCompressThreshold = 4 << 10

	// MaxDecompressedBaseline bounds raw DEFLATE expansion to protect clients from zip bombs.
	MaxDecompressedBaseline = 64 << 20
)

var (
	// ErrBadFrame reports a malformed wire envelope.
	ErrBadFrame = errors.New("sync: malformed frame")
	// ErrDecompressLimit reports a compressed baseline exceeding MaxDecompressedBaseline.
	ErrDecompressLimit = errors.New("sync: decompressed baseline exceeds limit")
)

// CompressDeflateRaw compresses src with raw DEFLATE (RFC 1951).
func CompressDeflateRaw(src []byte) ([]byte, error) {
	var buf bytes.Buffer

	w, err := flate.NewWriter(&buf, flate.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("sync: deflate init: %w", err)
	}

	if _, err := w.Write(src); err != nil {
		return nil, fmt.Errorf("sync: deflate write: %w", err)
	}

	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("sync: deflate close: %w", err)
	}

	return buf.Bytes(), nil
}

// DecompressDeflateRaw inflates a raw DEFLATE stream up to maxBytes.
func DecompressDeflateRaw(src []byte, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxDecompressedBaseline
	}

	r := flate.NewReader(bytes.NewReader(src))
	defer func() { _ = r.Close() }()

	limited := io.LimitReader(r, maxBytes+1)

	out, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("sync: inflate: %w", err)
	}

	if int64(len(out)) > maxBytes {
		return nil, ErrDecompressLimit
	}

	return out, nil
}

// EncodeServerHello encodes a ServerHello wire frame [1, [status, hash, rev, tickRate, sessID, msg]].
func EncodeServerHello(
	status HelloStatus, schemaHash string, schemaRevision uint64,
	tickRateHz uint32, sessionID, message string,
) []byte {
	var b []byte

	b = msgpack.AppendArrayHeader(b, 2)
	b = msgpack.AppendUint(b, uint64(ServerFrameHello))
	b = msgpack.AppendArrayHeader(b, 6)
	b = msgpack.AppendUint(b, uint64(status))
	b = msgpack.AppendString(b, schemaHash)
	b = msgpack.AppendUint(b, schemaRevision)
	b = msgpack.AppendUint(b, uint64(tickRateHz))
	b = msgpack.AppendString(b, sessionID)
	b = msgpack.AppendString(b, message)

	return b
}

// EncodeClientHello encodes a ClientHello wire frame
// [1, [protoVer, schemaHash, schemaRevision, acceptedHashes, authToken, devPlayer]].
func EncodeClientHello(
	schemaHash string, schemaRevision uint64, acceptedHashes []string,
	authToken, devPlayer string,
) []byte {
	var b []byte

	b = msgpack.AppendArrayHeader(b, 2)
	b = msgpack.AppendUint(b, uint64(ClientFrameHello))
	b = msgpack.AppendArrayHeader(b, 6)
	b = msgpack.AppendUint(b, uint64(msgpack.ProtocolVersion))
	b = msgpack.AppendString(b, schemaHash)
	b = msgpack.AppendUint(b, schemaRevision)
	b = msgpack.AppendArrayHeader(b, len(acceptedHashes))

	for _, h := range acceptedHashes {
		b = msgpack.AppendString(b, h)
	}

	b = msgpack.AppendString(b, authToken)
	b = msgpack.AppendString(b, devPlayer)

	return b
}

// EncodeGoodbye encodes a Goodbye wire frame [4, [reason, message]].
func EncodeGoodbye(reason GoodbyeReason, message string) []byte {
	var b []byte

	b = msgpack.AppendArrayHeader(b, 2)
	b = msgpack.AppendUint(b, uint64(ServerFrameGoodbye))
	b = msgpack.AppendArrayHeader(b, 2)
	b = msgpack.AppendUint(b, uint64(reason))
	b = msgpack.AppendString(b, message)

	return b
}

// ClientHello is the decoded first message from a connecting client.
type ClientHello struct {
	ProtocolVersion uint32
	SchemaHash      string
	SchemaRevision  uint64
	AcceptedHashes  []string
	AuthToken       string
	DevPlayer       string
}

// DecodeClientHello decodes a raw ClientHello frame.
func DecodeClientHello(raw []byte) (ClientHello, error) {
	r := msgpack.NewReader(raw)

	n, err := r.ReadArrayLen()
	if err != nil || n != 2 {
		return ClientHello{}, fmt.Errorf("%w: client hello envelope", ErrBadFrame)
	}

	kind, err := r.ReadUint()
	if err != nil || kind != uint64(ClientFrameHello) {
		return ClientHello{}, fmt.Errorf("%w: expected client hello", ErrBadFrame)
	}

	fields, err := r.ReadArrayLen()
	if err != nil || fields < 6 {
		return ClientHello{}, fmt.Errorf("%w: client hello fields", ErrBadFrame)
	}

	ver, err := r.ReadUint()
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: protocol version: %w", ErrBadFrame, err)
	}

	hash, err := r.ReadString()
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: schema hash: %w", ErrBadFrame, err)
	}

	rev, err := r.ReadUint()
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: schema revision: %w", ErrBadFrame, err)
	}

	accLen, err := r.ReadArrayLen()
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: accepted hashes: %w", ErrBadFrame, err)
	}

	accepted := make([]string, 0, accLen)
	for range accLen {
		h, err := r.ReadString()
		if err != nil {
			return ClientHello{}, fmt.Errorf("%w: accepted hash item: %w", ErrBadFrame, err)
		}

		accepted = append(accepted, h)
	}

	token, err := r.ReadString()
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: auth token: %w", ErrBadFrame, err)
	}

	devPlayer, err := r.ReadString()
	if err != nil {
		return ClientHello{}, fmt.Errorf("%w: dev player: %w", ErrBadFrame, err)
	}

	for i := 6; i < fields; i++ {
		if err := r.Skip(); err != nil {
			return ClientHello{}, fmt.Errorf("%w: skip extra hello field: %w", ErrBadFrame, err)
		}
	}

	return ClientHello{
		ProtocolVersion: uint32(ver), //nolint:gosec // G115: protocol version checked by caller
		SchemaHash:      hash,
		SchemaRevision:  rev,
		AcceptedHashes:  accepted,
		AuthToken:       token,
		DevPlayer:       devPlayer,
	}, nil
}

// WireCommand is one raw command inside a ClientFrameCommandBatch.
type WireCommand struct {
	Seq     uint64
	TypeID  uint32
	Payload []byte
}

// EncodeCommandBatch encodes cmds into a ClientFrameCommandBatch wire frame.
func EncodeCommandBatch(cmds []WireCommand) []byte {
	var b []byte

	b = msgpack.AppendArrayHeader(b, 2)
	b = msgpack.AppendUint(b, uint64(ClientFrameCommandBatch))
	b = msgpack.AppendArrayHeader(b, len(cmds))

	for _, c := range cmds {
		b = msgpack.AppendArrayHeader(b, 3)
		b = msgpack.AppendUint(b, c.Seq)
		b = msgpack.AppendUint(b, uint64(c.TypeID))
		b = msgpack.AppendBytes(b, c.Payload)
	}

	return b
}

// DecodeCommandBatch decodes a ClientFrameCommandBatch up to maxItems commands.
func DecodeCommandBatch(raw []byte, maxItems int) ([]WireCommand, error) {
	r := msgpack.NewReader(raw)

	n, err := r.ReadArrayLen()
	if err != nil || n != 2 {
		return nil, fmt.Errorf("%w: command batch envelope", ErrBadFrame)
	}

	kind, err := r.ReadUint()
	if err != nil || kind != uint64(ClientFrameCommandBatch) {
		return nil, fmt.Errorf("%w: expected command batch", ErrBadFrame)
	}

	count, err := r.ReadArrayLen()
	if err != nil || count == 0 || count > maxItems {
		return nil, fmt.Errorf("%w: invalid batch size %d", ErrBadFrame, count)
	}

	out := make([]WireCommand, 0, count)
	for range count {
		cmd, err := decodeWireCommand(&r)
		if err != nil {
			return nil, err
		}

		out = append(out, cmd)
	}

	return out, nil
}

func decodeWireCommand(r *msgpack.Reader) (WireCommand, error) {
	f, err := r.ReadArrayLen()
	if err != nil || f < 3 {
		return WireCommand{}, fmt.Errorf("%w: command tuple", ErrBadFrame)
	}

	seq, err := r.ReadUint()
	if err != nil {
		return WireCommand{}, fmt.Errorf("%w: command seq: %w", ErrBadFrame, err)
	}

	tid, err := r.ReadUint()
	if err != nil {
		return WireCommand{}, fmt.Errorf("%w: command typeId: %w", ErrBadFrame, err)
	}

	payload, err := r.ReadBytes()
	if err != nil {
		return WireCommand{}, fmt.Errorf("%w: command payload: %w", ErrBadFrame, err)
	}

	for i := 3; i < f; i++ {
		if err := r.Skip(); err != nil {
			return WireCommand{}, fmt.Errorf("%w: skip extra command field: %w", ErrBadFrame, err)
		}
	}

	return WireCommand{
		Seq:     seq,
		TypeID:  uint32(tid), //nolint:gosec // G115: TypeID is uint32
		Payload: payload,
	}, nil
}
