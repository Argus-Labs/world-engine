package world

import (
	"fmt"
	"slices"
)

// Part is one entry in a module manifest.
type Part interface {
	part()
	// install adds the part to the world being built. stage is the enclosing Stage, if any.
	install(b *worldBuilder, module moduleRef, stage *StageName) error
}

// ModuleDef is a named bundle of state, messages, and systems.
type ModuleDef struct {
	Name  string
	parts []Part
}

// Module declares a module. Its name prefixes the wire name of every type and system it declares.
func Module(name string, parts ...Part) ModuleDef {
	return ModuleDef{
		Name:  name,
		parts: slices.Clone(parts),
	}
}

// moduleRef is a module's name and its position among the world's modules.
type moduleRef struct {
	name  string
	index int
}

// worldBuilder installs the parts of each module in manifest order. Systems
// wait until all modules have registered their types before binding handles.
type worldBuilder struct {
	world   *World
	plans   *planBuilder
	pending []pendingSystem
}

func (b *worldBuilder) installModules(mods []ModuleDef) error {
	seen := make(map[string]struct{}, len(mods))

	for i, mod := range mods {
		if mod.Name == "" {
			return ErrEmptyModuleName
		}

		if _, dup := seen[mod.Name]; dup {
			return fmt.Errorf("%w: %s", ErrDuplicateModule, mod.Name)
		}

		seen[mod.Name] = struct{}{}

		for _, part := range mod.parts {
			if part == nil {
				return fmt.Errorf("%w: nil part in module %q", ErrInvalidOption, mod.Name)
			}

			if err := part.install(b, moduleRef{name: mod.Name, index: i}, nil); err != nil {
				return err
			}
		}
	}

	return nil
}
