package world

// Game is implemented by a shard's root simulation object. Only the root implements Update: it
// calls into the game's features in an explicit order, as plain Go.
type Game interface {
	// Update advances the game by one tick.
	Update(ctx *Context)
}

// Initializer is implemented by a game that builds starting state. Init runs at the top of the
// first tick of a fresh world, and of the first tick after a reset of the run, before Update. It
// does not run after a restore, unless the restored state was left by a reset whose next tick had
// not yet run.
type Initializer interface {
	Init(ctx *Context)
}

// Restorer is implemented by a game that rebuilds what it keeps outside the world's stores after
// a [World.Load]. OnRestore runs after the state is loaded and every hook registered with
// [Registry.OnRestore] has run, before the next tick.
type Restorer interface {
	OnRestore(ctx *Context)
}

// Closer is implemented by a game that releases resources on shutdown. [World.Close] calls it.
type Closer interface {
	Close() error
}

// Factory builds a game: it registers the game's stores and messages with reg and returns the
// root object. Registration must not depend on the environment, flags or data: the schema a
// factory registers is the schema the code generator reads from its source.
type Factory func(reg *Registry) Game

// MakeFactory adapts a constructor that returns a concrete game type to a [Factory].
func MakeFactory[G Game](fn func(reg *Registry) G) Factory {
	return func(reg *Registry) Game { return fn(reg) }
}

// Definition is a runnable game: its factory, the options it runs with in memory, and the entry
// point that serves it. A server package builds one with [Define]; generated code hands it to
// [Main].
type Definition struct {
	factory Factory
	options Options
	main    func(Definition)
}

// Define binds a factory and options to the entry point [Main] calls.
func Define(factory Factory, opts Options, main func(Definition)) Definition {
	return Definition{factory: factory, options: opts, main: main}
}

// Factory returns the definition's factory.
func (d Definition) Factory() Factory { return d.factory }

// Options returns the options the definition runs with in memory.
func (d Definition) Options() Options { return d.options }

// NewDefinition builds an in-memory world from a definition, as [New] does from its parts.
func NewDefinition(def Definition) (*World, error) {
	return New(def.factory, def.options)
}

// Main runs a game binary through the entry point its definition was built with. The server
// behind it chooses the command-line mode, restores or starts the world, and owns the process exit
// status. Use [NewDefinition] for an in-memory world.
func Main(def Definition) {
	if def.main == nil {
		panic("world.Main requires a definition built with Define")
	}

	def.main(def)
}
