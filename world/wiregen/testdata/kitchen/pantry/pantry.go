// Package pantry is a second package in the kitchen shard. It registers private tables and vars,
// including an unexported row type whose codec must live in pantry's own wire.gen.go.
package pantry

import "github.com/argus-labs/world-engine/world"

// Label is a nested struct held inside Jar.
type Label struct {
	Text string
	Code uint16
}

// Jar is a private table that kitchen's public types also hold as a field.
type Jar struct {
	Name   string
	Label  Label
	Counts map[string]int32
}

// Stock is a private var that no public type holds.
type Stock struct {
	Total int64
}

type secretNote struct {
	Memo string
	Tags map[int32]string
}

// Pantry holds pantry's registered handles.
type Pantry struct {
	Jars   world.Table[Jar]
	Stock  world.Var[Stock]
	secret world.Table[secretNote]
}

// NewPantry registers pantry's stores on reg.
func NewPantry(reg *world.Registry) *Pantry {
	return &Pantry{
		Jars:   world.NewTable[Jar](reg, "pantry.Jar"),
		Stock:  world.NewVar[Stock](reg, "pantry.Stock", world.PerWorld),
		secret: world.NewTable[secretNote](reg, "pantry.Secret"),
	}
}

// SecretTable returns the secret table handle so tests can exercise unexported codecs.
func (p *Pantry) SecretTable() any { return p.secret }
