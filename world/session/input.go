package session

import (
	"math"

	"github.com/argus-labs/world-engine/world"
)

// InputCursor tracks fixed-step controls for one avatar. Store it in an owner
// component so an arriving snapshot acknowledges exactly the steps applied.
// Through is the last consumed sequence. The other fields meter catch-up time.
type InputCursor struct {
	Through   uint32
	Available uint32
	Refilled  world.TickNum
}

// ApplyInputs consumes a contiguous batch in sequence order. The first element
// has sequence first. Repeated prefixes are harmless, and a gap (for example
// after rejoining) never grants extra simulation time. The server allows one
// step per tick and saves up to window steps across stalls. Excess steps remain
// unconfirmed for the next batch. Returning from step consumes the input even
// when a game rule prevented motion.
func ApplyInputs[T any](
	t world.Tick, cursor *InputCursor, window uint32,
	first uint32, inputs world.List[T], step func(T),
) error {
	if window == 0 || window > 128 {
		panic("session: input window must be 1–128 steps")
	}

	if first == 0 || inputs.Len() == 0 || inputs.Len() > 128 || int64(first)+int64(inputs.Len()-1) > math.MaxUint32 {
		return world.Reject("invalid input batch")
	}

	if cursor.Through == 0 {
		cursor.Available = window
		cursor.Refilled = t.Number
	} else if t.Number > cursor.Refilled {
		replenished := min(world.TickNum(window), t.Number-cursor.Refilled)
		cursor.Available = min(window, cursor.Available+uint32(replenished))
		cursor.Refilled = t.Number
	}

	seq := first - 1
	for _, input := range inputs.All() {
		seq++
		if seq <= cursor.Through {
			continue
		}

		if cursor.Available == 0 {
			break
		}

		step(input)

		cursor.Available--
		cursor.Through = seq
	}

	return nil
}
