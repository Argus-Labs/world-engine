package server

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDevReadyOutput(t *testing.T) {
	t.Parallel()

	event := readyEvent{Shard: "arena", Address: "[::1]:5432", TickRate: 30}
	for _, tc := range []struct {
		debug         bool
		address, want string
	}{
		{true, "127.0.0.1:5001", "world debug inspect --local"},
		{true, "127.0.0.1:5101", "world debug inspect --url http://127.0.0.1:5101"},
		{false, "127.0.0.1:5101", ""},
		{true, "", ""},
	} {
		event.Management = tc.address

		var out bytes.Buffer
		require.NoError(t, event.print(&out, tc.debug))
		require.Contains(t, out.String(), "arena  http://[::1]:5432  (30 ticks/s)")

		if tc.want != "" {
			require.Contains(t, out.String(), tc.want)
		} else {
			require.NotContains(t, out.String(), "world debug")
		}
	}
}
