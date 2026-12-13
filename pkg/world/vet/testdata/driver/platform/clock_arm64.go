package platform

import "time"

// now reads the wall clock, in the arm64 build only.
func now() int64 {
	return time.Now().UnixNano()
}
