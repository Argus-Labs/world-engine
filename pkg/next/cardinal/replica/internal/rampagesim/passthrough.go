package rampagesim

import "github.com/argus-labs/world-engine/pkg/next/cardinal"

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
	Ev00 struct{ Body cardinal.List[byte] }
	// Ev01 is broadcast passthrough event type 1.
	Ev01 struct{ Body cardinal.List[byte] }
	// Ev02 is broadcast passthrough event type 2.
	Ev02 struct{ Body cardinal.List[byte] }
	// Ev03 is broadcast passthrough event type 3.
	Ev03 struct{ Body cardinal.List[byte] }
	// Ev04 is broadcast passthrough event type 4.
	Ev04 struct{ Body cardinal.List[byte] }
	// Ev05 is broadcast passthrough event type 5.
	Ev05 struct{ Body cardinal.List[byte] }
	// Ev06 is broadcast passthrough event type 6.
	Ev06 struct{ Body cardinal.List[byte] }
	// Ev07 is broadcast passthrough event type 7.
	Ev07 struct{ Body cardinal.List[byte] }
	// Ev08 is broadcast passthrough event type 8.
	Ev08 struct{ Body cardinal.List[byte] }
	// Ev09 is broadcast passthrough event type 9.
	Ev09 struct{ Body cardinal.List[byte] }
	// Ev10 is broadcast passthrough event type 10.
	Ev10 struct{ Body cardinal.List[byte] }
	// Ev11 is broadcast passthrough event type 11.
	Ev11 struct{ Body cardinal.List[byte] }
	// Ev12 is broadcast passthrough event type 12.
	Ev12 struct{ Body cardinal.List[byte] }
	// Ev13 is broadcast passthrough event type 13.
	Ev13 struct{ Body cardinal.List[byte] }
	// Ev14 is broadcast passthrough event type 14.
	Ev14 struct{ Body cardinal.List[byte] }
	// Ev15 is broadcast passthrough event type 15.
	Ev15 struct{ Body cardinal.List[byte] }
	// Ev16 is broadcast passthrough event type 16.
	Ev16 struct{ Body cardinal.List[byte] }
	// Ev17 is broadcast passthrough event type 17.
	Ev17 struct{ Body cardinal.List[byte] }
	// Ev18 is broadcast passthrough event type 18.
	Ev18 struct{ Body cardinal.List[byte] }
	// Ev19 is broadcast passthrough event type 19.
	Ev19 struct{ Body cardinal.List[byte] }
	// Ev20 is broadcast passthrough event type 20.
	Ev20 struct{ Body cardinal.List[byte] }
	// Ev21 is broadcast passthrough event type 21.
	Ev21 struct{ Body cardinal.List[byte] }
	// Ev22 is broadcast passthrough event type 22.
	Ev22 struct{ Body cardinal.List[byte] }
	// Ev23 is broadcast passthrough event type 23.
	Ev23 struct{ Body cardinal.List[byte] }
	// Ev24 is broadcast passthrough event type 24.
	Ev24 struct{ Body cardinal.List[byte] }
	// Ev25 is broadcast passthrough event type 25.
	Ev25 struct{ Body cardinal.List[byte] }
	// Ev26 is broadcast passthrough event type 26.
	Ev26 struct{ Body cardinal.List[byte] }
	// Ev27 is broadcast passthrough event type 27.
	Ev27 struct{ Body cardinal.List[byte] }
	// Ev28 is broadcast passthrough event type 28.
	Ev28 struct{ Body cardinal.List[byte] }
	// Ev29 is broadcast passthrough event type 29.
	Ev29 struct{ Body cardinal.List[byte] }
	// Ev30 is broadcast passthrough event type 30.
	Ev30 struct{ Body cardinal.List[byte] }
	// Ev31 is broadcast passthrough event type 31.
	Ev31 struct{ Body cardinal.List[byte] }
	// Ev32 is broadcast passthrough event type 32.
	Ev32 struct{ Body cardinal.List[byte] }
	// Ev33 is broadcast passthrough event type 33.
	Ev33 struct{ Body cardinal.List[byte] }
	// Ev34 is broadcast passthrough event type 34.
	Ev34 struct{ Body cardinal.List[byte] }
	// Ev35 is broadcast passthrough event type 35.
	Ev35 struct{ Body cardinal.List[byte] }
	// Ev36 is broadcast passthrough event type 36.
	Ev36 struct{ Body cardinal.List[byte] }
	// Ev37 is broadcast passthrough event type 37.
	Ev37 struct{ Body cardinal.List[byte] }
	// Ev38 is broadcast passthrough event type 38.
	Ev38 struct{ Body cardinal.List[byte] }
	// Ev39 is broadcast passthrough event type 39.
	Ev39 struct{ Body cardinal.List[byte] }
	// To0 is targeted passthrough event type 0.
	To0 struct {
		Dst  uint32
		Body cardinal.List[byte]
	}
	// To1 is targeted passthrough event type 1.
	To1 struct {
		Dst  uint32
		Body cardinal.List[byte]
	}
	// To2 is targeted passthrough event type 2.
	To2 struct {
		Dst  uint32
		Body cardinal.List[byte]
	}
	// To3 is targeted passthrough event type 3.
	To3 struct {
		Dst  uint32
		Body cardinal.List[byte]
	}
)

// passthrough registers the passthrough event types and the systems that send them.
func passthrough(feed *Feed) []cardinal.Part {
	return []cardinal.Part{
		cardinal.Event[Ev00](), cardinal.System(relay[Ev00]{Feed: feed, Index: 0}),
		cardinal.Event[Ev01](), cardinal.System(relay[Ev01]{Feed: feed, Index: 1}),
		cardinal.Event[Ev02](), cardinal.System(relay[Ev02]{Feed: feed, Index: 2}),
		cardinal.Event[Ev03](), cardinal.System(relay[Ev03]{Feed: feed, Index: 3}),
		cardinal.Event[Ev04](), cardinal.System(relay[Ev04]{Feed: feed, Index: 4}),
		cardinal.Event[Ev05](), cardinal.System(relay[Ev05]{Feed: feed, Index: 5}),
		cardinal.Event[Ev06](), cardinal.System(relay[Ev06]{Feed: feed, Index: 6}),
		cardinal.Event[Ev07](), cardinal.System(relay[Ev07]{Feed: feed, Index: 7}),
		cardinal.Event[Ev08](), cardinal.System(relay[Ev08]{Feed: feed, Index: 8}),
		cardinal.Event[Ev09](), cardinal.System(relay[Ev09]{Feed: feed, Index: 9}),
		cardinal.Event[Ev10](), cardinal.System(relay[Ev10]{Feed: feed, Index: 10}),
		cardinal.Event[Ev11](), cardinal.System(relay[Ev11]{Feed: feed, Index: 11}),
		cardinal.Event[Ev12](), cardinal.System(relay[Ev12]{Feed: feed, Index: 12}),
		cardinal.Event[Ev13](), cardinal.System(relay[Ev13]{Feed: feed, Index: 13}),
		cardinal.Event[Ev14](), cardinal.System(relay[Ev14]{Feed: feed, Index: 14}),
		cardinal.Event[Ev15](), cardinal.System(relay[Ev15]{Feed: feed, Index: 15}),
		cardinal.Event[Ev16](), cardinal.System(relay[Ev16]{Feed: feed, Index: 16}),
		cardinal.Event[Ev17](), cardinal.System(relay[Ev17]{Feed: feed, Index: 17}),
		cardinal.Event[Ev18](), cardinal.System(relay[Ev18]{Feed: feed, Index: 18}),
		cardinal.Event[Ev19](), cardinal.System(relay[Ev19]{Feed: feed, Index: 19}),
		cardinal.Event[Ev20](), cardinal.System(relay[Ev20]{Feed: feed, Index: 20}),
		cardinal.Event[Ev21](), cardinal.System(relay[Ev21]{Feed: feed, Index: 21}),
		cardinal.Event[Ev22](), cardinal.System(relay[Ev22]{Feed: feed, Index: 22}),
		cardinal.Event[Ev23](), cardinal.System(relay[Ev23]{Feed: feed, Index: 23}),
		cardinal.Event[Ev24](), cardinal.System(relay[Ev24]{Feed: feed, Index: 24}),
		cardinal.Event[Ev25](), cardinal.System(relay[Ev25]{Feed: feed, Index: 25}),
		cardinal.Event[Ev26](), cardinal.System(relay[Ev26]{Feed: feed, Index: 26}),
		cardinal.Event[Ev27](), cardinal.System(relay[Ev27]{Feed: feed, Index: 27}),
		cardinal.Event[Ev28](), cardinal.System(relay[Ev28]{Feed: feed, Index: 28}),
		cardinal.Event[Ev29](), cardinal.System(relay[Ev29]{Feed: feed, Index: 29}),
		cardinal.Event[Ev30](), cardinal.System(relay[Ev30]{Feed: feed, Index: 30}),
		cardinal.Event[Ev31](), cardinal.System(relay[Ev31]{Feed: feed, Index: 31}),
		cardinal.Event[Ev32](), cardinal.System(relay[Ev32]{Feed: feed, Index: 32}),
		cardinal.Event[Ev33](), cardinal.System(relay[Ev33]{Feed: feed, Index: 33}),
		cardinal.Event[Ev34](), cardinal.System(relay[Ev34]{Feed: feed, Index: 34}),
		cardinal.Event[Ev35](), cardinal.System(relay[Ev35]{Feed: feed, Index: 35}),
		cardinal.Event[Ev36](), cardinal.System(relay[Ev36]{Feed: feed, Index: 36}),
		cardinal.Event[Ev37](), cardinal.System(relay[Ev37]{Feed: feed, Index: 37}),
		cardinal.Event[Ev38](), cardinal.System(relay[Ev38]{Feed: feed, Index: 38}),
		cardinal.Event[Ev39](), cardinal.System(relay[Ev39]{Feed: feed, Index: 39}),
		cardinal.Event[To0](cardinal.To(func(e To0) cardinal.Identity { return Viewer(e.Dst) })),
		cardinal.System(relayTo[To0]{Feed: feed, Index: 0}),
		cardinal.Event[To1](cardinal.To(func(e To1) cardinal.Identity { return Viewer(e.Dst) })),
		cardinal.System(relayTo[To1]{Feed: feed, Index: 1}),
		cardinal.Event[To2](cardinal.To(func(e To2) cardinal.Identity { return Viewer(e.Dst) })),
		cardinal.System(relayTo[To2]{Feed: feed, Index: 2}),
		cardinal.Event[To3](cardinal.To(func(e To3) cardinal.Identity { return Viewer(e.Dst) })),
		cardinal.System(relayTo[To3]{Feed: feed, Index: 3}),
	}
}
