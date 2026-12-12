package vet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/vet/testdata/driver/probes/control"
	samename "github.com/argus-labs/world-engine/pkg/next/cardinal/vet/testdata/driver/probes/samename"
	seeded "github.com/argus-labs/world-engine/pkg/next/cardinal/vet/testdata/driver/probes/seeded"
)

// firstDigests builds two shards from one manifest and returns the digest of each one's first
// tick: equal when the manifest replays.
func firstDigests(t *testing.T, mod cardinal.ModuleDef) (uint64, uint64) {
	t.Helper()

	var digests [2]uint64

	for i := range digests {
		shard, err := cardinal.NewShard(cardinal.ShardOptions{}, mod)
		require.NoError(t, err)

		res, err := shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)

		digests[i] = res.Digest
	}

	return digests[0], digests[1]
}

// TestChecksCatchTheReviewProbes runs vet in enforce mode over the review's two probes (F7), built
// on the real framework, and over the control that does the same work within the rules. Each probe
// gives two shards of one manifest different first ticks, and a check reports it; the control
// replays and passes every check.
func TestChecksCatchTheReviewProbes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		dir     string
		module  func() cardinal.ModuleDef
		want    []string
		replays bool
	}{
		{
			// A game package named like the framework, whose system changes its tuning.
			dir: "./testdata/driver/probes/samename", module: samename.Module,
			want: []string{"sysstate system.go:18"},
		},
		{
			// A system that hashes with a new seed.
			dir: "./testdata/driver/probes/seeded", module: seeded.Module,
			want: []string{"nondet seeded.go:18", "nondet seeded.go:18"},
		},
		{dir: "./testdata/driver/probes/control", module: control.Module, replays: true},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			t.Parallel()

			first, second := firstDigests(t, tc.module())
			assert.Equal(t, tc.replays, first == second, "digests %x and %x", first, second)

			res, err := vet.Run(context.Background(), vet.Options{Enforce: true}, tc.dir)
			require.NoError(t, err)

			if tc.want == nil {
				assert.Empty(t, res.Findings)
				require.NoError(t, res.Err())

				return
			}

			assert.Equal(t, tc.want, rulePositions(res))
			require.ErrorIs(t, res.Err(), vet.ErrFindings)
		})
	}
}
