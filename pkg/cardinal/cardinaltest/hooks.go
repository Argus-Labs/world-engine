package cardinaltest

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/testhook"
	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
)

// hooks is package cardinal's engine surface for the harness. Importing cardinal guarantees it is
// registered before this package initializes.
var hooks = testhook.Get[*cardinal.World, cardinal.System]() //nolint:gochecknoglobals // Read-only after init

type sender = testhook.Sender

// testhookDSTOptions reports malformed outputs as test errors. The handlers run on the tick
// goroutine, which in DST is the test goroutine.
func testhookDSTOptions(t *testing.T, snapshotRate uint32, storage snapshot.Storage) testhook.DSTOptions {
	t.Helper()

	return testhook.DSTOptions{
		SnapshotRate: snapshotRate,
		Storage:      storage,
		OnBadOutput:  func(msg string) { t.Error(msg) },
	}
}
