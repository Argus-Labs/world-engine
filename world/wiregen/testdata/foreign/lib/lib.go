// Package lib stands for a foreign helper library: it declares several constructors, each built
// in its own way, and a game calls only the ones it wants.
package lib

import (
	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/wiregen/testdata/foreign/deep"
)

// A is registered directly in NewAlpha.
type A struct {
	X int32
}

// A2 is registered by an unexported helper NewAlpha calls.
type A2 struct {
	Y int32
}

// B is registered by NewBeta.
type B struct {
	Z int32
}

// C is registered by Gamma.
type C struct {
	Names []string
}

// D is registered by Delta.
type D struct {
	On bool
}

// E is registered by an unused helper nobody calls.
type E struct {
	Lost int32
}

// Shared is registered by a helper that both NewLeft and NewRight reach.
type Shared struct {
	Both int32
}

// LeftRow is NewLeft's own table.
type LeftRow struct {
	L int32
}

// RightRow is NewRight's own table.
type RightRow struct {
	R int32
}

type hidden struct {
	Secret int32
}

type noopGame struct{}

func (noopGame) Update(*world.Context) {}

// NewAlpha registers A directly and A2 via an internal helper.
func NewAlpha(reg *world.Registry) {
	world.NewTable[A](reg, "alpha.A")
	alphaParts(reg)
}

func alphaParts(reg *world.Registry) {
	world.NewTable[A2](reg, "alpha.A2")
}

// NewBeta registers B.
func NewBeta(reg *world.Registry) {
	world.NewTable[B](reg, "beta.B")
}

// Gamma is a factory held in a package-level variable.
//
//nolint:gochecknoglobals // fixture: tests scanning package-level factory vars
var Gamma world.Factory = func(reg *world.Registry) world.Game {
	world.NewVar[C](reg, "gamma.C")
	return noopGame{}
}

//nolint:gochecknoglobals // fixture: tests a factory returned via a function
var delta world.Factory = func(reg *world.Registry) world.Game {
	world.NewTable[D](reg, "delta.D")
	return noopGame{}
}

// Delta returns a factory stored in a package-level variable.
func Delta() world.Factory {
	return delta
}

// Both registers Beta and calls a third foreign package, deep.
func Both(reg *world.Registry) {
	NewBeta(reg)
	deep.NewDeep(reg)
}

// Unused registers E, which should stay out of any shard that does not call Unused.
func Unused(reg *world.Registry) {
	world.NewTable[E](reg, "lib.E")
}

func sharedParts(reg *world.Registry) {
	world.NewTable[Shared](reg, "shared.Shared")
}

// NewLeft registers LeftRow and calls sharedParts.
func NewLeft(reg *world.Registry) {
	world.NewTable[LeftRow](reg, "left.Row")
	sharedParts(reg)
}

// NewRight registers RightRow and also calls sharedParts.
func NewRight(reg *world.Registry) {
	world.NewTable[RightRow](reg, "right.Row")
	sharedParts(reg)
}

// NewHidden registers an unexported type; a caller outside lib cannot inline a codec for it unless
// lib is included in Patterns.
func NewHidden(reg *world.Registry) {
	world.NewTable[hidden](reg, "lib.Hidden")
}
