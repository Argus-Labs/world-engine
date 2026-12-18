package snapshot

// NewWriterWithHook is NewWriter with a hook called at each step of a write: "write", "sync",
// "rename" and "syncdir". A non-nil error from it fails the write at that step.
func NewWriterWithHook(opts WriterOptions, hook func(point string) error) (*Writer, error) {
	return newWriter(opts, hook)
}

// Seal appends a checksum trailer to message, as AppendEncode does to the Snapshot message.
func Seal(message []byte) []byte {
	return seal(append([]byte(nil), message...), 0)
}
