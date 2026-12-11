// Package lib stands for a framework package: it declares several modules, each built in its own
// way, and a game includes the ones it names.
package lib

import (
	"github.com/argus-labs/world-engine/pkg/world"
	"github.com/argus-labs/world-engine/pkg/world/wire/wiregen/testdata/foreign/deep"
)

// A is registered inside Alpha's Module call.
type A struct {
	X int32
}

// A2 is registered by a function Alpha reaches.
type A2 struct {
	Y int32
}

// B is Beta's.
type B struct {
	Z int32
}

// C is Gamma's.
type C struct {
	Names world.List[string]
}

// D is Delta's.
type D struct {
	On bool
}

// E is registered where no module reaches it.
type E struct {
	Lost int32
}

// Shared is registered by a function that two modules reach.
type Shared struct {
	Both int32
}

// Alpha builds a module in a function, with a part that another function returns.
func Alpha() world.ModuleDef {
	return world.Module("alpha", append([]world.Part{world.Component[A]()}, alphaParts()...)...)
}

func alphaParts() []world.Part {
	return []world.Part{world.Component[A2]()}
}

// Beta builds a second module.
func Beta() world.ModuleDef {
	return world.Module("beta", world.Component[B]())
}

// Gamma is a module built in a package-level variable.
//
//nolint:gochecknoglobals // a fixture: the generator reads modules built this way too
var Gamma = world.Module("gamma", world.Singleton[C]())

//nolint:gochecknoglobals // a fixture: a module a function hands out
var delta = world.Module("delta", world.Component[D]())

// Delta returns a module that a package-level variable holds.
func Delta() world.ModuleDef {
	return delta
}

// Both returns two modules, one of them another package's.
func Both() []world.ModuleDef {
	return []world.ModuleDef{Beta(), deep.Module()}
}

// Extra returns a part that no module of this package holds.
func Extra() world.Part {
	return world.Component[E]()
}

func sharedParts() []world.Part {
	return []world.Part{world.Component[Shared]()}
}

// Left and Right both reach sharedParts, so neither owns what it registers.
func Left() world.ModuleDef {
	return world.Module("left", sharedParts()...)
}

// Right is the other one.
func Right() world.ModuleDef {
	return world.Module("right", sharedParts()...)
}
