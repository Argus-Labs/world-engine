// Package armonly has files for arm64 only: an amd64 build has nothing to check in it.
package armonly

import "time"

// Now reads the wall clock.
func Now() int64 {
	return time.Now().UnixNano()
}
