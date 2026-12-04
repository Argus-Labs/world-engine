package physics2d_test

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	physics "github.com/argus-labs/world-engine/pkg/plugin/physics2d"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostileEnv names the crash-prone case a child test process should run alone.
const hostileEnv = "PHYSICS2D_E2E_HOSTILE_CASE"

type hostileCase struct {
	name string
	run  func(t *testing.T)
}

func hostileCases() []hostileCase {
	badShape := func(name, desc string, kind physics.BodyType, shape physics.ColliderShape) hostileCase {
		return hostileCase{
			name: name,
			run: func(t *testing.T) {
				h := newWorld(t, withInit(func(h *worldHelper) {
					h.spawn("bystander", 0, 0, body(physics.BodyTypeStatic, box(5, 1)))
				}))

				h.tickN(6)

				pb := body(kind, shape)
				require.NoError(t, pb.Validate(), "ColliderShape.Validate accepts %s", desc)
				victim := h.spawn("victim", 0, 10, pb)

				h.tickN(25)

				res := h.raycast(0, 14, 0, 6, nil)
				if res.Hit && res.Entity == victim {
					t.Logf("%s was accepted and built a real fixture", desc)
				} else {
					t.Logf("%s was rejected cleanly", desc)
				}
			},
		}
	}

	cases := []hostileCase{
		{
			name: "destroy-during-contact",
			run: func(t *testing.T) {
				var floor, ball cardinal.EntityID

				h := newWorld(t, withInit(func(h *worldHelper) {
					floor = h.spawn("floor", 0, groundY, body(physics.BodyTypeStatic, box(5, 1)))
					ball = h.spawn("ball", 0, 3, body(physics.BodyTypeDynamic, circle(0.5)))
				}))

				h.tickN(91)
				require.GreaterOrEqual(t, h.countBetween(contactBegin, ball, floor), 1,
					"ball must be in contact before destroy")
				require.True(t, h.destroy(ball))

				h.tickN(5)
				assert.GreaterOrEqual(t, h.countBetween(contactEnd, ball, floor), 1,
					"destroying a contacting body still reports ContactEnd")
			},
		},
		badShape("short-chain", "a chain of 3 points", physics.BodyTypeStatic,
			chain(vec(-3, 0), vec(0, 0), vec(3, 0))),
		badShape("short-chain-loop", "a chain loop of 3 points", physics.BodyTypeStatic,
			chainLoop(vec(-3, 0), vec(0, 3), vec(3, 0))),
		badShape("zero-radius-circle", "a circle of radius 0", physics.BodyTypeDynamic, circle(0)),
		badShape("negative-radius-circle", "a circle of radius -1", physics.BodyTypeDynamic, circle(-1)),
		badShape("zero-extent-box", "a box with zero half-extents", physics.BodyTypeDynamic, box(0, 0)),
		badShape("polygon-two-vertices", "a convex polygon of 2 vertices", physics.BodyTypeDynamic,
			polygon(vec(-1, 0), vec(1, 0))),
		badShape("polygon-no-vertices", "a convex polygon with no vertices", physics.BodyTypeDynamic, polygon()),
		badShape("degenerate-capsule", "a capsule whose two centers coincide", physics.BodyTypeDynamic,
			capsule(vec(0, 0), vec(0, 0), 0.5)),
		badShape("chain-on-dynamic-body", "a chain fixture on a dynamic body", physics.BodyTypeDynamic,
			chain(vec(-3, 0), vec(-1, 0), vec(1, 0), vec(3, 0))),
	}

	slices.SortFunc(cases, func(a, b hostileCase) int { return strings.Compare(a.name, b.name) })

	return cases
}

// TestHostile runs each crash-prone case in its own child process so a panic inside a tick cannot
// take down unrelated tests. Exit code 2 reports a process panic (FATAL); knownFailures pins cases
// that currently fail for a documented reason so fixes are noticed explicitly.
func TestHostile(t *testing.T) {
	t.Parallel()

	knownFailures := map[string]string{
		"zero-extent-box": "the engine builds a (NaN, NaN) body from zero half-extents " +
			"instead of rejecting them as C's assert does, and ColliderShape.Validate lets " +
			"them through; the reconciler then rejects the body every tick",
	}

	for _, hc := range hostileCases() {
		t.Run(hc.name, func(t *testing.T) {
			t.Parallel()

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHostileChild$", "-test.v")

			cmd.Env = append(os.Environ(), hostileEnv+"="+hc.name, "LOG_LEVEL=error")
			out, err := cmd.CombinedOutput()
			text := string(out)

			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 2 {
				t.Fatalf("FATAL: the case took the process down:\n%s", text)
			}

			if strings.Contains(text, "was rejected") {
				t.Log("rejected cleanly, error logged every tick")
			} else {
				t.Log("accepted and simulated")
			}

			if reason, known := knownFailures[hc.name]; known {
				if err == nil {
					t.Fatalf("known failure now passes; remove it from knownFailures. "+
						"Documented reason was: %s", reason)
				}

				t.Logf("known failure, still failing as documented: %s", reason)

				return
			}

			require.NoError(t, err, "case failed:\n%s", text)
		})
	}
}

// TestHostileChild executes a single hostile case in the subprocess spawned by TestHostile.
func TestHostileChild(t *testing.T) {
	name := os.Getenv(hostileEnv)
	if name == "" {
		t.Skip("driven by TestHostile")
	}

	for _, hc := range hostileCases() {
		if hc.name == name {
			hc.run(t)
			return
		}
	}

	t.Fatalf("unknown hostile case %q", name)
}
