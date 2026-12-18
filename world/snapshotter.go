package world

// Snapshotter is durable state a game keeps in its own format, versioned. It is saved with every
// snapshot and loaded on restore. Register one with [RegisterSnapshotter].
type Snapshotter interface {
	// SaveSnapshot returns the state's current format version and its bytes.
	SaveSnapshot() (version uint32, data []byte, err error)
	// LoadSnapshot replaces the state with data, saved in format version. Version 0 with no data
	// means the empty state of a fresh world: it is what a state without this section loads, and
	// what a reset of the run loads unless the snapshotter is PerWorld.
	LoadSnapshot(version uint32, data []byte) error
}

// CustomSection is one snapshotter's saved state.
type CustomSection struct {
	Name    string
	Version uint32
	Data    []byte
}

// RegisterSnapshotter registers s under name, which is a wire name such as "scripting.upgrades"
// and is unique among every registration. It takes PerWorld.
func RegisterSnapshotter(reg *Registry, name string, s Snapshotter, opts ...Option) {
	reg.open("RegisterSnapshotter")

	w := reg.w
	custom := &customStore{name: name, s: s}

	for _, opt := range opts {
		if opt != PerWorld || custom.perWorld {
			reg.fail(errorf(ErrInvalidOption, "%T(%v) on snapshotter %s", opt, opt, name))
			continue
		}

		custom.perWorld = true
	}

	switch {
	case s == nil:
		reg.fail(errorf(ErrInvalidOption, "snapshotter %s is nil", name))
	case !validName(name):
		reg.fail(errorf(ErrInvalidName, "snapshotter %q: want dotted identifiers such as \"scripting.state\"", name))
	case w.byName[name] != nil || w.customNames[name]:
		reg.fail(errorf(ErrDuplicateName, "snapshotter %s", name))
	default:
		w.customNames[name] = true
		w.customs = append(w.customs, custom)
	}
}

type customStore struct {
	name     string
	s        Snapshotter
	perWorld bool
}

func (c *customStore) save() (CustomSection, error) {
	version, data, err := c.s.SaveSnapshot()
	if err != nil {
		return CustomSection{}, errorf(err, "snapshotter %s", c.name)
	}

	return CustomSection{Name: c.name, Version: version, Data: data}, nil
}

func (c *customStore) load(version uint32, data []byte) error {
	if err := c.s.LoadSnapshot(version, data); err != nil {
		return errorf(err, "snapshotter %s: version %d", c.name, version)
	}

	return nil
}
