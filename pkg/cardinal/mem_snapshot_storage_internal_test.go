package cardinal

import (
	"context"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal/snapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memSnapshotStorage keeps the latest snapshot in memory and checks each one is a complete envelope.
// Only the test goroutine may store to it, since it asserts on t.
type memSnapshotStorage struct {
	t    *testing.T
	data []byte
}

var _ snapshot.Storage = (*memSnapshotStorage)(nil)

func (m *memSnapshotStorage) Store(_ context.Context, tick uint64, data []byte) error {
	snap, err := snapshot.Decode(data)
	require.NoError(m.t, err, "snapshot: Store bytes are not a valid Snapshot envelope")
	require.NotNil(m.t, snap.GetWorldState(), "snapshot: Store called without a world state")
	assert.Equal(m.t, tick, snap.GetTickHeight(), "snapshot: envelope tick disagrees with Store's tick")

	// Ownership of the bytes transferred at Write, so retaining them is allowed.
	m.data = data

	return nil
}

func (m *memSnapshotStorage) Load(_ context.Context) ([]byte, error) {
	if m.data == nil {
		return nil, snapshot.ErrSnapshotNotFound
	}

	return slices.Clone(m.data), nil
}
