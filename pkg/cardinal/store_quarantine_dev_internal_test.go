//go:build !release

package cardinal

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSafety_StalePointerQuarantineDevMode(t *testing.T) {
	t.Parallel()

	t.Run("outside tick FIFO quarantine prevents immediate aliasing", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		hp, err := registerComponentStore[fuzzA](w.state, "hp")
		require.NoError(t, err)

		a := w.Create()
		stale, err := hp.Set(a, fuzzA{V: 100})
		require.NoError(t, err)

		require.True(t, w.Destroy(a))

		b := w.Create()
		fresh, err := hp.Set(b, fuzzA{V: 100})
		require.NoError(t, err)

		require.NotSame(t, stale, fresh, "quarantine must prevent immediate reuse of destroyed entity's slot")

		stale.V -= 30
		require.Equal(t, 100, fresh.V, "stale write must not corrupt newly created entity")
	})

	t.Run("inside tick stale write panics at EndTick", func(t *testing.T) {
		t.Parallel()

		w := newBareWorld()
		hp, err := registerComponentStore[fuzzA](w.state, "hp")
		require.NoError(t, err)

		w.state.beginTick()
		a := w.Create()
		stale, err := hp.Set(a, fuzzA{V: 100})
		require.NoError(t, err)

		require.True(t, w.Destroy(a))

		b := w.Create()
		fresh, err := hp.Set(b, fuzzA{V: 100})
		require.NoError(t, err)
		require.NotSame(t, stale, fresh)

		stale.V = 42

		require.PanicsWithValue(t,
			"cardinal: stale *hp pointer was mutated after component removal or entity destruction",
			func() { w.state.endTick() },
		)
	})
}
