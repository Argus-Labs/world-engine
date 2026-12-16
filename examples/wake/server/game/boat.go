package game

import "github.com/argus-labs/world-engine/world"

// One course definition drives simulation, prediction and the scene.
type Island struct{ X, Z, Radius int32 }
type Lagoon struct {
	HalfWidth, HalfDepth int32
	Cruise, Boost        int32
	Islands              [4]Island
}

type chart struct{ Lagoon world.WriteSingleton[Lagoon] }

func (s chart) Run(world.Tick) {
	s.Lagoon.Set(Lagoon{HalfWidth: 1240, HalfDepth: 735, Cruise: 23, Boost: 41,
		Islands: [4]Island{{-680, -90, 219}, {605, 177, 192}, {160, -560, 142}, {-330, 611, 104}}})
}

// Positions are centimetres and velocity is centimetres per fixed step.
// The browser uses the same integer rule. Resolve axes separately to slide
// along the islands even when the faster boost would cross the shoreline.
func steer(b *Skiff, in Steering, lagoon Lagoon) {
	x, z := in.X, in.Z
	if x < -100 || x > 100 || z < -100 || z > 100 || x*x+z*z > 10100 {
		x, z = 0, 0
	}

	b.Boosting = in.Boost && b.Charge >= 4 && (x != 0 || z != 0)

	speed := lagoon.Cruise
	if b.Boosting {
		speed = lagoon.Boost
		b.Charge -= 4
	} else if !in.Boost {
		b.Charge = min(100, b.Charge+2)
	}

	b.VX = (b.VX*2 + x*speed/100) / 3

	b.VZ = (b.VZ*2 + z*speed/100) / 3
	if lagoon.openWater(b.X+b.VX, b.Z) {
		b.X += b.VX
	} else {
		b.VX = 0
	}

	if lagoon.openWater(b.X, b.Z+b.VZ) {
		b.Z += b.VZ
	} else {
		b.VZ = 0
	}
}

func (lagoon Lagoon) openWater(x, z int32) bool {
	if x < -lagoon.HalfWidth || x > lagoon.HalfWidth || z < -lagoon.HalfDepth || z > lagoon.HalfDepth {
		return false
	}

	for _, rock := range lagoon.Islands {
		dx, dz := x-rock.X, z-rock.Z
		if dx*dx+dz*dz < rock.Radius*rock.Radius {
			return false
		}
	}

	return true
}
