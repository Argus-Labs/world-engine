package internal

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/component"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d/event"
	"github.com/stretchr/testify/assert"
)

// TestContactInfoFromEventOrientsToKey checks that a raw-order contact event stored under its
// normalized key keeps every A/B field aligned with the key: filters swap and the A-to-B normal
// flips when the endpoints swap, while the world-space point stays put.
func TestContactInfoFromEventOrientsToKey(t *testing.T) {
	t.Parallel()

	filterLow := event.FixtureFilterBits{CategoryBits: 0x1, MaskBits: 0x2, GroupIndex: 1}
	filterHigh := event.FixtureFilterBits{CategoryBits: 0x4, MaskBits: 0x8, GroupIndex: 2}
	point := component.Vec2{X: 0.45, Y: -0.25}

	tests := []struct {
		name        string
		ev          contactEvent
		wantFilterA event.FixtureFilterBits
		wantFilterB event.FixtureFilterBits
		wantNormal  component.Vec2
	}{
		{
			name: "raw order matches key",
			ev: contactEvent{
				entityA: 1, entityB: 2,
				filterA: filterLow, filterB: filterHigh,
				normal: component.Vec2{X: 0.6, Y: 0.8}, normalValid: true,
				point: point, pointValid: true,
			},
			wantFilterA: filterLow,
			wantFilterB: filterHigh,
			wantNormal:  component.Vec2{X: 0.6, Y: 0.8},
		},
		{
			name: "raw order swapped by entity",
			ev: contactEvent{
				entityA: 2, entityB: 1,
				filterA: filterHigh, filterB: filterLow,
				normal: component.Vec2{X: -0.6, Y: -0.8}, normalValid: true,
				point: point, pointValid: true,
			},
			wantFilterA: filterLow,
			wantFilterB: filterHigh,
			wantNormal:  component.Vec2{X: 0.6, Y: 0.8},
		},
		{
			name: "raw order swapped by shape index",
			ev: contactEvent{
				entityA: 1, shapeIndexA: 3, entityB: 1, shapeIndexB: 0,
				filterA: filterHigh, filterB: filterLow,
				normal: component.Vec2{X: -1, Y: 0}, normalValid: true,
				point: point, pointValid: true,
			},
			wantFilterA: filterLow,
			wantFilterB: filterHigh,
			wantNormal:  component.Vec2{X: 1, Y: 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			key := normalizeContactPairKey(tt.ev.entityA, tt.ev.shapeIndexA, tt.ev.entityB, tt.ev.shapeIndexB)
			info := contactInfoFromEvent(tt.ev, key)

			assert.Equal(t, tt.wantFilterA, info.filterA, "filterA")
			assert.Equal(t, tt.wantFilterB, info.filterB, "filterB")
			assert.Equal(t, tt.wantNormal, info.normal, "normal")
			assert.True(t, info.normalValid, "normalValid")
			assert.Equal(t, point, info.point, "point")
			assert.True(t, info.pointValid, "pointValid")
		})
	}
}
