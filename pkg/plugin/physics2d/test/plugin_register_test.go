package physics2d_test

import (
	"fmt"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/require"
)

// clashingTransform reuses physics2d's "transform_2d" component name with a different Go type, so a
// world that already registered it rejects the plugin's own component registration.
type clashingTransform struct {
	X int `json:"x"`
}

func (clashingTransform) Name() string { return "transform_2d" }

// TestRegister_RejectedRegistrationLeavesInstanceUnregistered verifies that a world rejecting
// RegisterPlugin leaves the plugin instance unregistered so it can still register on a fresh world.
func TestRegister_RejectedRegistrationLeavesInstanceUnregistered(t *testing.T) {
	t.Parallel()

	p := physics.NewPlugin(physics.Config{})

	err := recoverPanic(func() {
		cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
			w.RegisterComponent[clashingTransform]()
			w.RegisterPlugin(p)
		})
	})
	require.ErrorContains(t, err, "component transform_2d already registered with a different type")

	var fresh *cardinaltest.TestWorld

	require.NoError(t, recoverPanic(func() {
		fresh = cardinaltest.NewTestWorld(t, func(w *cardinal.World) {
			w.RegisterPlugin(p)
		})
	}))
	tickN(t, fresh, 1)
	require.NotNil(t, p.Engine(), "the plugin must be live on the world that accepted it")
}

// recoverPanic runs fn and returns the value it panicked with as an error, or nil when it returned.
func recoverPanic(fn func()) error {
	var panicked error

	func() {
		defer func() {
			if r := recover(); r != nil {
				var ok bool
				if panicked, ok = r.(error); !ok {
					panicked = fmt.Errorf("%v", r)
				}
			}
		}()

		fn()
	}()

	return panicked
}
