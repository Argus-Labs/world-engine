package combat_test

// Ported from Rampage's shards/gameplay/internal/abilities/systems/player_authorization_test.go.
//
// The rule is the same pure function here, and the table runs against it unchanged. Entity IDs are
// 64-bit here, which the rule does not look into: it only compares them.

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// Mobs/bosses are always valid status-effect targets (that is the command's gameplay purpose),
// but a player target is only valid when it is the sender's own. An empty sender (the identity
// owns no live player) must allow no player target at all, and a non-player entity is allowed
// regardless of the sender — this is the rule that turns a spoofed Target naming another
// player into a dropped target without touching mob targeting.
func TestInflictTargetAllowed(t *testing.T) {
	t.Parallel()

	const (
		sender cardinal.Entity = 7
		victim cardinal.Entity = 9
		mob    cardinal.Entity = 42
	)

	for name, tc := range map[string]struct {
		isPlayer bool
		target   cardinal.Entity
		sender   cardinal.Entity
		want     bool
	}{
		"mob target is always allowed": {
			isPlayer: false, target: mob, sender: sender,
			want: true,
		},
		"sender's own player is allowed": {
			isPlayer: true, target: sender, sender: sender,
			want: true,
		},
		"another player is rejected even with a valid sender": {
			isPlayer: true, target: victim, sender: sender,
			want: false,
		},
		"a player target is rejected when the sender owns no player": {
			isPlayer: true, target: sender, sender: 0,
			want: false,
		},
		"mob target is allowed even when the sender owns no player": {
			isPlayer: false, target: mob, sender: 0,
			want: true,
		},
		"a zero player entity is never an allowed player target": {
			isPlayer: true, target: 0, sender: sender,
			want: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := combat.InflictTargetAllowed(tc.isPlayer, tc.target, tc.sender); got != tc.want {
				t.Fatalf("inflictTargetAllowed(isPlayer=%v, target=%d, sender=%d) = %v, want %v",
					tc.isPlayer, tc.target, tc.sender, got, tc.want)
			}
		})
	}
}
