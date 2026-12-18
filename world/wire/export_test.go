package wire

// The NaN the encoder writes, for each width.
const (
	CanonicalNaN32 = canonicalNaN32
	CanonicalNaN64 = canonicalNaN64
)

// DescendsFrom reports, as a nil error, that data written under old reads the same under l.
func (l *Lock) DescendsFrom(old *Lock) error {
	return l.descendsFrom(old)
}
