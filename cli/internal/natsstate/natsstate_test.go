package natsstate_test

import (
	"testing"

	"github.com/argus-labs/world-engine/cli/internal/natsstate"
)

func TestSnapshotBucket(t *testing.T) {
	// Must match pkg/cardinal/snapshot/storage_jetstream.go of world-engine up to v0.18, which
	// names the bucket from the shard's project.serviceId address; the organization is not part
	// of it.
	if got := natsstate.SnapshotBucket("example", "gameplay-2"); got != "example_gameplay-2_snapshot" {
		t.Fatalf("bucket = %q", got)
	}
}
