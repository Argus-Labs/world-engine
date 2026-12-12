package rampagesim

import "github.com/argus-labs/world-engine/pkg/world"

// The passthrough event types. A trace of Rampage holds some forty kinds of events that stay
// events under row replication. The bandwidth test sends each kind as a type of its own, so that
// type IDs and the batching of a tick's events by type cost what they would in the game; the
// payload is the event's protobuf encoding, carried as bytes. Every type has the same shape and
// they differ in nothing but their name, which is why they are numbered and not named.

// Broadcasts and Targets are how many passthrough types of each kind there are.
const (
	Broadcasts = 40
	Targets    = 4
)

type (
	// Ev00 is broadcast passthrough event type 0.
	Ev00 struct{ Body world.List[byte] }
	// Ev01 is broadcast passthrough event type 1.
	Ev01 struct{ Body world.List[byte] }
	// Ev02 is broadcast passthrough event type 2.
	Ev02 struct{ Body world.List[byte] }
	// Ev03 is broadcast passthrough event type 3.
	Ev03 struct{ Body world.List[byte] }
	// Ev04 is broadcast passthrough event type 4.
	Ev04 struct{ Body world.List[byte] }
	// Ev05 is broadcast passthrough event type 5.
	Ev05 struct{ Body world.List[byte] }
	// Ev06 is broadcast passthrough event type 6.
	Ev06 struct{ Body world.List[byte] }
	// Ev07 is broadcast passthrough event type 7.
	Ev07 struct{ Body world.List[byte] }
	// Ev08 is broadcast passthrough event type 8.
	Ev08 struct{ Body world.List[byte] }
	// Ev09 is broadcast passthrough event type 9.
	Ev09 struct{ Body world.List[byte] }
	// Ev10 is broadcast passthrough event type 10.
	Ev10 struct{ Body world.List[byte] }
	// Ev11 is broadcast passthrough event type 11.
	Ev11 struct{ Body world.List[byte] }
	// Ev12 is broadcast passthrough event type 12.
	Ev12 struct{ Body world.List[byte] }
	// Ev13 is broadcast passthrough event type 13.
	Ev13 struct{ Body world.List[byte] }
	// Ev14 is broadcast passthrough event type 14.
	Ev14 struct{ Body world.List[byte] }
	// Ev15 is broadcast passthrough event type 15.
	Ev15 struct{ Body world.List[byte] }
	// Ev16 is broadcast passthrough event type 16.
	Ev16 struct{ Body world.List[byte] }
	// Ev17 is broadcast passthrough event type 17.
	Ev17 struct{ Body world.List[byte] }
	// Ev18 is broadcast passthrough event type 18.
	Ev18 struct{ Body world.List[byte] }
	// Ev19 is broadcast passthrough event type 19.
	Ev19 struct{ Body world.List[byte] }
	// Ev20 is broadcast passthrough event type 20.
	Ev20 struct{ Body world.List[byte] }
	// Ev21 is broadcast passthrough event type 21.
	Ev21 struct{ Body world.List[byte] }
	// Ev22 is broadcast passthrough event type 22.
	Ev22 struct{ Body world.List[byte] }
	// Ev23 is broadcast passthrough event type 23.
	Ev23 struct{ Body world.List[byte] }
	// Ev24 is broadcast passthrough event type 24.
	Ev24 struct{ Body world.List[byte] }
	// Ev25 is broadcast passthrough event type 25.
	Ev25 struct{ Body world.List[byte] }
	// Ev26 is broadcast passthrough event type 26.
	Ev26 struct{ Body world.List[byte] }
	// Ev27 is broadcast passthrough event type 27.
	Ev27 struct{ Body world.List[byte] }
	// Ev28 is broadcast passthrough event type 28.
	Ev28 struct{ Body world.List[byte] }
	// Ev29 is broadcast passthrough event type 29.
	Ev29 struct{ Body world.List[byte] }
	// Ev30 is broadcast passthrough event type 30.
	Ev30 struct{ Body world.List[byte] }
	// Ev31 is broadcast passthrough event type 31.
	Ev31 struct{ Body world.List[byte] }
	// Ev32 is broadcast passthrough event type 32.
	Ev32 struct{ Body world.List[byte] }
	// Ev33 is broadcast passthrough event type 33.
	Ev33 struct{ Body world.List[byte] }
	// Ev34 is broadcast passthrough event type 34.
	Ev34 struct{ Body world.List[byte] }
	// Ev35 is broadcast passthrough event type 35.
	Ev35 struct{ Body world.List[byte] }
	// Ev36 is broadcast passthrough event type 36.
	Ev36 struct{ Body world.List[byte] }
	// Ev37 is broadcast passthrough event type 37.
	Ev37 struct{ Body world.List[byte] }
	// Ev38 is broadcast passthrough event type 38.
	Ev38 struct{ Body world.List[byte] }
	// Ev39 is broadcast passthrough event type 39.
	Ev39 struct{ Body world.List[byte] }
	// To0 is targeted passthrough event type 0.
	To0 struct {
		Dst  uint32
		Body world.List[byte]
	}
	// To1 is targeted passthrough event type 1.
	To1 struct {
		Dst  uint32
		Body world.List[byte]
	}
	// To2 is targeted passthrough event type 2.
	To2 struct {
		Dst  uint32
		Body world.List[byte]
	}
	// To3 is targeted passthrough event type 3.
	To3 struct {
		Dst  uint32
		Body world.List[byte]
	}
)

// passthrough registers the passthrough event types and the systems that send them.
func passthrough(feed *Feed) []world.Part {
	return []world.Part{
		world.Event[Ev00](), world.System(relay[Ev00]{Feed: feed, Index: 0}),
		world.Event[Ev01](), world.System(relay[Ev01]{Feed: feed, Index: 1}),
		world.Event[Ev02](), world.System(relay[Ev02]{Feed: feed, Index: 2}),
		world.Event[Ev03](), world.System(relay[Ev03]{Feed: feed, Index: 3}),
		world.Event[Ev04](), world.System(relay[Ev04]{Feed: feed, Index: 4}),
		world.Event[Ev05](), world.System(relay[Ev05]{Feed: feed, Index: 5}),
		world.Event[Ev06](), world.System(relay[Ev06]{Feed: feed, Index: 6}),
		world.Event[Ev07](), world.System(relay[Ev07]{Feed: feed, Index: 7}),
		world.Event[Ev08](), world.System(relay[Ev08]{Feed: feed, Index: 8}),
		world.Event[Ev09](), world.System(relay[Ev09]{Feed: feed, Index: 9}),
		world.Event[Ev10](), world.System(relay[Ev10]{Feed: feed, Index: 10}),
		world.Event[Ev11](), world.System(relay[Ev11]{Feed: feed, Index: 11}),
		world.Event[Ev12](), world.System(relay[Ev12]{Feed: feed, Index: 12}),
		world.Event[Ev13](), world.System(relay[Ev13]{Feed: feed, Index: 13}),
		world.Event[Ev14](), world.System(relay[Ev14]{Feed: feed, Index: 14}),
		world.Event[Ev15](), world.System(relay[Ev15]{Feed: feed, Index: 15}),
		world.Event[Ev16](), world.System(relay[Ev16]{Feed: feed, Index: 16}),
		world.Event[Ev17](), world.System(relay[Ev17]{Feed: feed, Index: 17}),
		world.Event[Ev18](), world.System(relay[Ev18]{Feed: feed, Index: 18}),
		world.Event[Ev19](), world.System(relay[Ev19]{Feed: feed, Index: 19}),
		world.Event[Ev20](), world.System(relay[Ev20]{Feed: feed, Index: 20}),
		world.Event[Ev21](), world.System(relay[Ev21]{Feed: feed, Index: 21}),
		world.Event[Ev22](), world.System(relay[Ev22]{Feed: feed, Index: 22}),
		world.Event[Ev23](), world.System(relay[Ev23]{Feed: feed, Index: 23}),
		world.Event[Ev24](), world.System(relay[Ev24]{Feed: feed, Index: 24}),
		world.Event[Ev25](), world.System(relay[Ev25]{Feed: feed, Index: 25}),
		world.Event[Ev26](), world.System(relay[Ev26]{Feed: feed, Index: 26}),
		world.Event[Ev27](), world.System(relay[Ev27]{Feed: feed, Index: 27}),
		world.Event[Ev28](), world.System(relay[Ev28]{Feed: feed, Index: 28}),
		world.Event[Ev29](), world.System(relay[Ev29]{Feed: feed, Index: 29}),
		world.Event[Ev30](), world.System(relay[Ev30]{Feed: feed, Index: 30}),
		world.Event[Ev31](), world.System(relay[Ev31]{Feed: feed, Index: 31}),
		world.Event[Ev32](), world.System(relay[Ev32]{Feed: feed, Index: 32}),
		world.Event[Ev33](), world.System(relay[Ev33]{Feed: feed, Index: 33}),
		world.Event[Ev34](), world.System(relay[Ev34]{Feed: feed, Index: 34}),
		world.Event[Ev35](), world.System(relay[Ev35]{Feed: feed, Index: 35}),
		world.Event[Ev36](), world.System(relay[Ev36]{Feed: feed, Index: 36}),
		world.Event[Ev37](), world.System(relay[Ev37]{Feed: feed, Index: 37}),
		world.Event[Ev38](), world.System(relay[Ev38]{Feed: feed, Index: 38}),
		world.Event[Ev39](), world.System(relay[Ev39]{Feed: feed, Index: 39}),
		world.Event[To0](world.To(func(e To0) world.Identity { return Viewer(e.Dst) })),
		world.System(relayTo[To0]{Feed: feed, Index: 0}),
		world.Event[To1](world.To(func(e To1) world.Identity { return Viewer(e.Dst) })),
		world.System(relayTo[To1]{Feed: feed, Index: 1}),
		world.Event[To2](world.To(func(e To2) world.Identity { return Viewer(e.Dst) })),
		world.System(relayTo[To2]{Feed: feed, Index: 2}),
		world.Event[To3](world.To(func(e To3) world.Identity { return Viewer(e.Dst) })),
		world.System(relayTo[To3]{Feed: feed, Index: 3}),
	}
}
