package sync

import (
	"io"
)

// Part is one piece of a Frame. Shared marks a slice that aliases a shared builder buffer (such
// as the shared tick body or a shared filtered view) and may be referenced by multiple sessions;
// a transport copying frames off the tick goroutine can deduplicate Shared parts by backing slice.
type Part struct {
	Bytes  []byte
	Shared bool
}

// Frame is one session's message for one tick: a ServerMessage holding a TickFrame.
//
// The bytes are kept in pieces, to be written one after another, because most of a frame is the
// same for every session that sees the whole shard and is not copied per session. They belong to
// the builder and are overwritten by its next Build.
type Frame struct {
	Session SessionID

	parts []Part
}

// Len returns the length of the message in bytes.
func (f Frame) Len() int {
	n := 0
	for _, p := range f.parts {
		n += len(p.Bytes)
	}

	return n
}

// AppendTo appends the message to dst.
func (f Frame) AppendTo(dst []byte) []byte {
	for _, p := range f.parts {
		dst = append(dst, p.Bytes...)
	}

	return dst
}

// Parts returns the pieces of the message in order. A transport that writes vectors, such as
// [net.Buffers], can send them without joining them.
func (f Frame) Parts() []Part {
	return f.parts
}

// WriteTo writes the message to w, piece by piece. It implements [io.WriterTo].
func (f Frame) WriteTo(w io.Writer) (int64, error) {
	var total int64

	for _, p := range f.parts {
		if len(p.Bytes) == 0 {
			continue
		}

		n, err := w.Write(p.Bytes)
		total += int64(n)

		if err != nil {
			return total, err
		}
	}

	return total, nil
}
