package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/remaining_duration_test.go.
//
// Rampage's Buff carries the Unix millisecond it started at and the test asks for the seconds left
// at another millisecond. The port's Buff carries the tick it expires at, and a tick is 50 ms. The
// table runs unchanged against the millisecond arithmetic both share (BuffRemainingSeconds), and
// every instant that falls on a whole tick is also asked of the tick-based
// RemainingDurationSeconds the systems call.

import (
	"math"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// TestRemainingDurationSecondsHonorsFractionalDurations guards the merge-path companion to the
// buff manager's expiry check. The seconds left on a buff must agree with expiry: a buff is expired
// exactly when it has 0 left. Both compute elapsed time in milliseconds and divide by 1000.
func TestRemainingDurationSecondsHonorsFractionalDurations(t *testing.T) {
	t.Parallel()

	const (
		startMs   int64            = 1_700_000_000_000 // arbitrary Unix-millisecond anchor
		startTick cardinal.TickNum = 1_000             // the tick the buff began on
		tickMs    int64            = 1000 / combat.ServerTickRateHz
		eps       float64          = 1e-6
	)

	// remainingAt asks both forms for the seconds a buff of duration seconds has left at nowMs.
	// The tick-based one can only be asked at a whole tick.
	remainingAt := func(t *testing.T, duration float32, nowMs int64) float64 {
		t.Helper()

		got := combat.BuffRemainingSeconds(duration, uint64(nowMs-startMs))

		if elapsed := nowMs - startMs; elapsed%tickMs == 0 {
			buff := combat.Buff{DurationSec: duration, ExpiresAtTick: startTick + combat.BuffLifetimeTicks(duration)}
			atTick := combat.RemainingDurationSeconds(buff, startTick+cardinal.TickNum(elapsed/tickMs))

			if math.Abs(atTick-got) > eps {
				t.Fatalf("RemainingDurationSeconds = %.9f at the tick, BuffRemainingSeconds = %.9f", atTick, got)
			}
		}

		return got
	}

	// want values use float64(float32(duration)) so they mirror the internal promotion
	// of Buff.DurationSec (float32) to float64 exactly, independent of any rounding.
	cases := []struct {
		name     string
		duration float32
		nowMs    int64
		want     float64
	}{
		// 0.3s freeze ray (troll_warden_freeze_ray): float32(0.3) is ~0.30000001, so it
		// reaches 0 remaining at 301 ms (not 300).
		{name: "0.3s at apply", duration: 0.3, nowMs: startMs,
			want: float64(float32(0.3))},
		{name: "0.3s halfway", duration: 0.3, nowMs: startMs + 150,
			want: float64(float32(0.3)) - 0.15},
		{name: "0.3s at 300ms (still alive)", duration: 0.3, nowMs: startMs + 300,
			want: float64(float32(0.3)) - 0.3},
		{name: "0.3s at 301ms (expired->0)", duration: 0.3, nowMs: startMs + 301,
			want: 0},
		// 1.5s slows (ice_blast, snowball): 1.5 is exactly representable.
		{name: "1.5s at 1000ms (old truncation point)", duration: 1.5, nowMs: startMs + 1000,
			want: 0.5},
		{name: "1.5s at 1499ms (still alive)", duration: 1.5, nowMs: startMs + 1499,
			want: 0.001},
		{name: "1.5s at 1500ms (expired)", duration: 1.5, nowMs: startMs + 1500,
			want: 0},
		{name: "1.5s at 1501ms (clamped to 0)", duration: 1.5, nowMs: startMs + 1501,
			want: 0},
		// Integer durations must be unaffected.
		{name: "5s at 4999ms", duration: 5.0, nowMs: startMs + 4999, want: 0.001},
		{name: "5s at 5000ms (expired)", duration: 5.0, nowMs: startMs + 5000, want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := remainingAt(t, tc.duration, tc.nowMs)
			if math.Abs(got-tc.want) > eps {
				t.Fatalf("remainingDurationSeconds = %.9f, want %.9f (eps %v)", got, tc.want, eps)
			}
		})
	}

	// Infinite buffs return +Inf at any instant and never agree with "expired" (== 0),
	// matching the expiry check's short-circuit for an infinite buff.
	t.Run("infinite -1 returns +Inf", func(t *testing.T) {
		t.Parallel()

		const oneDayTicks = cardinal.TickNum(24 * 60 * 60 * combat.ServerTickRateHz)

		buff := combat.Buff{DurationSec: -1, Infinite: true}
		if got := combat.RemainingDurationSeconds(buff, startTick+oneDayTicks); !math.IsInf(got, 1) {
			t.Fatalf("infinite buff remaining = %v, want +Inf", got)
		}
	})

	// Agreement guard with the expiry check, pinned by mirror assertions at the same expiry
	// boundary each is tested against: 1.5s is alive at 1499 ms and dead at 1500 ms, with 1500 ms
	// reporting exactly 0 remaining.
	t.Run("1.5s expiry boundary is exactly 0 at 1500ms", func(t *testing.T) {
		t.Parallel()

		if remainingAt(t, 1.5, startMs+1499) <= 0 {
			t.Fatal("at +1499ms remaining must be > 0 (alive, matches the expiry check)")
		}

		if remainingAt(t, 1.5, startMs+1500) != 0 {
			t.Fatal("at +1500ms remaining must be exactly 0 (just expired, matches the expiry check)")
		}

		if remainingAt(t, 1.5, startMs+1501) != 0 {
			t.Fatal("at +1501ms remaining must be 0 (clamped, matches the expiry check)")
		}
	})

	// The expiry check itself, which Rampage keeps in another package: a buff lasts until the first
	// tick where it has nothing left. 1.5 s is 30 ticks; the float32 0.3 is a hair over 0.3 s, so
	// it is alive at 300 ms and lasts 7 ticks, not 6.
	t.Run("a buff lasts until the first tick with nothing left", func(t *testing.T) {
		t.Parallel()

		for duration, want := range map[float32]cardinal.TickNum{0.3: 7, 1.5: 30, 5: 100} {
			got := combat.BuffLifetimeTicks(duration)
			if got != want {
				t.Fatalf("a %vs buff lasts %d ticks, want %d", duration, got, want)
			}

			if remainingAt(t, duration, startMs+int64(got-1)*tickMs) <= 0 {
				t.Fatalf("a %vs buff has nothing left a tick before it expires", duration)
			}

			if remainingAt(t, duration, startMs+int64(got)*tickMs) != 0 {
				t.Fatalf("a %vs buff has time left on the tick it expires", duration)
			}
		}
	})
}
