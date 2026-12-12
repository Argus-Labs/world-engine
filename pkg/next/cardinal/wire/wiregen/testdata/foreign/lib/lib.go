// Package lib stands for a framework package: it declares several modules, each built in its own
// way, and a game includes the ones it names.
package lib

import (
	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen/testdata/foreign/deep"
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
	Names cardinal.List[string]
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
func Alpha() cardinal.ModuleDef {
	return cardinal.Module("alpha", append([]cardinal.Part{cardinal.Component[A]()}, alphaParts()...)...)
}

func alphaParts() []cardinal.Part {
	return []cardinal.Part{cardinal.Component[A2]()}
}

// Beta builds a second module.
func Beta() cardinal.ModuleDef {
	return cardinal.Module("beta", cardinal.Component[B]())
}

// Gamma is a module built in a package-level variable.
//
//nolint:gochecknoglobals // a fixture: the generator reads modules built this way too
var Gamma = cardinal.Module("gamma", cardinal.Singleton[C]())

//nolint:gochecknoglobals // a fixture: a module a function hands out
var delta = cardinal.Module("delta", cardinal.Component[D]())

// Delta returns a module that a package-level variable holds.
func Delta() cardinal.ModuleDef {
	return delta
}

// Both returns two modules, one of them another package's.
func Both() []cardinal.ModuleDef {
	return []cardinal.ModuleDef{Beta(), deep.Module()}
}

// Extra returns a part that no module of this package holds.
func Extra() cardinal.Part {
	return cardinal.Component[E]()
}

func sharedParts() []cardinal.Part {
	return []cardinal.Part{cardinal.Component[Shared]()}
}

// Left and Right both reach sharedParts, so neither owns what it registers.
func Left() cardinal.ModuleDef {
	return cardinal.Module("left", sharedParts()...)
}

// Right is the other one.
func Right() cardinal.ModuleDef {
	return cardinal.Module("right", sharedParts()...)
}
