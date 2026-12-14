//go:build !arm64

package platform

// now is a constant everywhere but arm64.
func now() int64 {
	return 1
}
