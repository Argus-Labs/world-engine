//go:build !release

package assert

import "fmt"

func That(cond bool, format string, args ...any) { //nolint:goprintffuncname // assertion helper taking a format string
	if !cond {
		panic(fmt.Sprintf(format, args...))
	}
}
