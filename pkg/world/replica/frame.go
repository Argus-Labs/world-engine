package replica

import (
	"io"
)

// Frame is one session's message for one tick: a ServerMessage holding a TickFrame.
//
// The bytes are kept in pieces, to be written one after another, because most of a frame is the
// same for every session that sees the whole shard and is not copied per session. They belong to
// the builder and are overwritten by its next Build.
type Frame struct {
	Session SessionID

	parts [4][]byte
}

// Len returns the length of the message in bytes.
func (f Frame) Len() int {
	n := 0
	for _, p := range f.parts {
		n += len(p)
	}

	return n
}

// AppendTo appends the message to dst.
func (f Frame) AppendTo(dst []byte) []byte {
	for _, p := range f.parts {
		dst = append(dst, p...)
	}

	return dst
}

// Parts returns the pieces of the message in order. Some may be empty. A transport that writes
// vectors, such as [net.Buffers], can send them without joining them.
func (f Frame) Parts() [4][]byte {
	return f.parts
}

// WriteTo writes the message to w, piece by piece. It implements [io.WriterTo].
func (f Frame) WriteTo(w io.Writer) (int64, error) {
	var total int64

	for _, p := range f.parts {
		if len(p) == 0 {
			continue
		}

		n, err := w.Write(p)
		total += int64(n)

		if err != nil {
			return total, err
		}
	}

	return total, nil
}
