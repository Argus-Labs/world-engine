// A directive above the package clause covers the whole file.
//
//cardinal:allow nondet,maprange this file wires the shard to the host; nothing in it runs inside a tick

package nondet

import (
	"os"
	"time"
)

func hostMain() string {
	started := time.Now()

	go func() { _ = started }()

	return os.Getenv("CARDINAL_SHARD")
}
