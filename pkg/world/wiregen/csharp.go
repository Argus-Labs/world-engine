package wiregen

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/argus-labs/world-engine/pkg/world/wire"
)

// ErrCSharp reports a schema that cannot be written as C#.
var ErrCSharp = errors.New("wiregen: cannot write the schema as C#")

// csSourceSuffix ends the name of a C# file, and csFileSuffix that of a generated one.
const (
	csSourceSuffix = ".cs"
	csFileSuffix   = ".g.cs"
)

// CSharpOptions say where the C# client code goes and how it is named.
type CSharpOptions struct {
	// Dir is the directory a relative Path is resolved from. Empty is the current one.
	Dir string
	// Path is the file to write when it ends in ".cs". Any other path is a directory, and the file
	// is "<ProtoPackage in PascalCase>.g.cs" in it.
	Path string
	// ProtoPackage is the protobuf package of the lock's .proto file. A C# type has the name of
	// the message that carries it there.
	ProtoPackage string
	// Namespace is the C# namespace of the generated code. Empty is "Shard." followed by the
	// protobuf package in PascalCase.
	Namespace string
	// Public project defaults supplied by the CLI. Without a project, ShardID defaults to ProtoPackage.
	ShardID string
	GameID  string
	AuthURL string
}

// CSharpNamespace returns the C# namespace the generator uses for a protobuf package when none
// is given.
func CSharpNamespace(protoPackage string) string {
	return "Shard." + csPascal(protoPackage)
}

// CSharp returns the C# client code for the types a lock pins: one file holding a struct for
// every type a client can receive or send, their readers and writers, the schema that registers
// each by its type ID, and one API class per module with a method for each command and an event
// for each event.
//
// The code is derived from the lock alone, so the same lock always gives the same bytes. It needs
// the WorldEngine.World runtime and no protobuf library. Queues and signals never reach a
// client and are left out, with the structs only they hold. So are private components and
// singletons and the structs only they hold, which the client .proto file leaves out too
// (Lock.WithoutPrivate). The schema hash is still that of the whole lock. A shard serves a client
// whose hash is that of its own lock or of a lock its lock descends from at the same protocol
// epoch (wire.Catalog.AcceptsClient), and the client compares the hash the shard sends with the
// one generated into it (ShardSession.SchemaMatches). So a client generated before a change to a
// private type is still served and sees the two differ, though the epoch and its types and codecs
// stay the same: generating it again changes only its SchemaHash and SchemaHashHex constants.
func CSharp(lock *wire.Lock, opts CSharpOptions) (File, error) {
	if opts.Path == "" {
		return File{}, fmt.Errorf("%w: no output path", ErrCSharp)
	}

	if opts.Namespace == "" {
		opts.Namespace = CSharpNamespace(opts.ProtoPackage)
	}

	content, err := csharpSource(lock, opts)
	if err != nil {
		return File{}, err
	}

	path, err := absolute(opts.Dir, opts.Path)
	if err != nil {
		return File{}, err
	}

	if !strings.HasSuffix(path, csSourceSuffix) {
		path = filepath.Join(path, csPascal(opts.ProtoPackage)+csFileSuffix)
	}

	file := File{Path: path, Content: content, Stale: true}

	switch onDisk, err := os.ReadFile(path); {
	case err == nil:
		file.Stale = !bytes.Equal(onDisk, content)
	case !errors.Is(err, os.ErrNotExist):
		return File{}, fmt.Errorf("%w: %w", ErrSource, err)
	}

	return file, nil
}

// AddCSharp adds the C# client code to the files of a run, so that Stale and Write cover it the
// way they cover the lock, the .proto file and the Go codecs. An empty ProtoPackage is the
// package of the run's .proto file.
func (r *Result) AddCSharp(opts CSharpOptions) error {
	if opts.ProtoPackage == "" {
		opts.ProtoPackage = r.protoPackage()
	}

	file, err := CSharp(r.Lock, opts)
	if err != nil {
		return err
	}

	r.Files = append(r.Files, file)
	if err := distinctOutputs(r.Files); err != nil {
		r.Files = r.Files[:len(r.Files)-1]

		return err
	}

	return nil
}

// protoPackage reads the protobuf package back from the .proto file among the run's files.
func (r *Result) protoPackage() string {
	const clause = "package "

	for _, f := range r.Files {
		if !strings.HasSuffix(f.Path, protoSuffix) {
			continue
		}

		for line := range strings.SplitSeq(string(f.Content), "\n") {
			if rest, ok := strings.CutPrefix(line, clause); ok {
				return strings.TrimSuffix(strings.TrimSpace(rest), ";")
			}
		}
	}

	return ""
}

// CSharpSource returns the text CSharp writes, for the given protobuf package and C# namespace.
func CSharpSource(lock *wire.Lock, protoPackage, namespace string) ([]byte, error) {
	return csharpSource(lock, CSharpOptions{ProtoPackage: protoPackage, Namespace: namespace})
}

func csharpSource(lock *wire.Lock, opts CSharpOptions) ([]byte, error) {
	protoPackage, namespace := opts.ProtoPackage, opts.Namespace
	if opts.ShardID == "" {
		opts.ShardID = protoPackage
	}

	if !validPackage(protoPackage) {
		return nil, fmt.Errorf("%w: %q is not a protobuf package name", ErrCSharp, protoPackage)
	}

	if !validPackage(namespace) {
		return nil, fmt.Errorf("%w: %q is not a C# namespace", ErrCSharp, namespace)
	}

	g := &csGen{
		project: opts,
		lock:    lock,
		pkg:     protoPackage,
		ns:      namespace,
		prefix:  csPascal(protoPackage),
		byName:  make(map[string]*csType),
		taken:   make(map[string]string),
		zeros:   make(map[string]string),
		unwrap:  make(map[string]string),
	}

	if err := g.model(); err != nil {
		return nil, err
	}

	return g.file(), nil
}

// csGen writes the C# file of one lock.
type csGen struct {
	project CSharpOptions
	lock    *wire.Lock
	pkg     string
	ns      string
	// prefix starts the names of the classes the file declares for the whole lock.
	prefix string

	// types are the lock's types that a client sees, in lock order, and byName finds them by
	// wire name.
	types   []*csType
	byName  map[string]*csType
	modules []*csModule
	// taken says what holds each name in the namespace.
	taken map[string]string

	// zeros holds the declaration of the zero value of each array type by its field name, and
	// zeroOrder those names with every array before the arrays that hold it.
	zeros     map[string]string
	zeroOrder []string
	// unwrap holds the reader of each collection nested in a collection, by its name.
	unwrap      map[string]string
	unwrapOrder []string
}

// csType is one lock type as C# sees it.
type csType struct {
	t *wire.Type
	// name is the C# type name and bare the Go type name, which names the type's command method
	// or event.
	name string
	bare string
	// writes is set for a command and for every struct a command holds: the types a client
	// encodes.
	writes bool
	fields []csField
}

// csField is one field of a type.
type csField struct {
	f *wire.Field
	// prop is the C# property and param the constructor parameter that sets it.
	prop  string
	param string
}

// csModule is one module that has a command or an event.
type csModule struct {
	name string
	// api is the name of the module's API class, and prop the property that holds it on the
	// shard class.
	api      string
	prop     string
	commands []*csType
	events   []*csType
}

func (g *csGen) schemaClass() string { return g.prefix + "Schema" }
func (g *csGen) wireClass() string   { return g.prefix + "Wire" }
func (g *csGen) shardClass() string  { return g.prefix + "Shard" }

// clientKind reports whether a client ever sees a type of this kind in a frame or sends one.
func clientKind(k wire.Kind) bool {
	switch k {
	case wire.KindComponent, wire.KindSingleton, wire.KindEvent, wire.KindCommand:
		return true
	case wire.KindQueue, wire.KindOutbox, wire.KindSignal, wire.KindStruct:
		return false
	}

	return false
}

// model reads the lock into the types, fields and modules the file declares, and refuses a lock
// whose names C# cannot hold apart. A private component or singleton is declared only when a type
// a client sees holds it.
func (g *csGen) model() error {
	seen := make(map[string]struct{})
	writes := make(map[string]struct{})
	client := g.lock.WithoutPrivate()

	for i := range client.Types {
		t := &client.Types[i]
		if !clientKind(t.Kind) {
			continue
		}

		g.reach(t.Name, seen)

		if t.Kind == wire.KindCommand {
			g.reach(t.Name, writes)
		}
	}

	for _, reserved := range []string{g.schemaClass(), g.wireClass(), g.shardClass()} {
		g.taken[reserved] = "a class the generated file declares"
	}

	for i := range g.lock.Types {
		t := &g.lock.Types[i]
		if _, ok := seen[t.Name]; !ok {
			continue
		}

		ct, err := g.modelType(t)
		if err != nil {
			return err
		}

		_, ct.writes = writes[t.Name]
		g.types = append(g.types, ct)
		g.byName[t.Name] = ct
	}

	return g.modelModules()
}

// reach adds the named type and every struct it holds to reached.
func (g *csGen) reach(name string, reached map[string]struct{}) {
	if _, done := reached[name]; done {
		return
	}

	t, ok := g.lock.Type(name)
	if !ok {
		return
	}

	reached[name] = struct{}{}

	for _, f := range t.Fields {
		for _, held := range refStructs(f.Type, nil) {
			g.reach(held, reached)
		}
	}
}

// refStructs appends the wire names of the structs a field type holds.
func refStructs(r wire.TypeRef, dst []string) []string {
	if r.Kind == wire.RefStruct {
		dst = append(dst, r.Name)
	}

	if r.Key != nil {
		dst = refStructs(*r.Key, dst)
	}

	if r.Elem != nil {
		dst = refStructs(*r.Elem, dst)
	}

	return dst
}

func (g *csGen) modelType(t *wire.Type) (*csType, error) {
	_, bare := wire.SplitName(t.Name)
	ct := &csType{t: t, name: csIdent(MessageName(t.Name, g.pkg)), bare: csIdent(bare)}

	if err := g.take(ct.name, t.Name); err != nil {
		return nil, err
	}

	// A registered type is a member of the schema class, beside the members that class has anyway.
	if t.Kind.Registered() && schemaMember(ct.name) {
		return nil, fmt.Errorf("%w: %s cannot be registered in C#: %s already has a member named %s; "+
			"rename the type", ErrCSharp, t.Name, g.schemaClass(), ct.name)
	}

	props := make(map[string]string, len(t.Fields))
	params := make(map[string]string, len(t.Fields))

	for i := range t.Fields {
		f := &t.Fields[i]
		field := csField{f: f, prop: f.Name, param: csIdent(csCamel(f.Name))}

		// A member may not have its type's name, and a property may not hide what every type
		// inherits.
		if csInherited(field.prop) || field.prop == ct.name {
			field.prop += "_"
		}

		if other, clash := props[field.prop]; clash {
			return nil, fmt.Errorf("%w: fields %s and %s of %s would both be the property %s; rename one",
				ErrCSharp, other, f.Name, t.Name, field.prop)
		}

		if other, clash := params[field.param]; clash {
			return nil, fmt.Errorf("%w: fields %s and %s of %s would both be the parameter %s; rename one",
				ErrCSharp, other, f.Name, t.Name, field.param)
		}

		props[field.prop], params[field.param] = f.Name, f.Name
		ct.fields = append(ct.fields, field)
	}

	return ct, nil
}

// schemaMember reports whether the schema class has a member of its own with this name.
func schemaMember(name string) bool {
	switch name {
	case "ProtocolEpoch", "SchemaHash", "SchemaHashHex", "Schema":
		return true
	}

	return csInherited(name)
}

// take claims a name in the namespace for what.
func (g *csGen) take(name, what string) error {
	if other, clash := g.taken[name]; clash {
		return fmt.Errorf("%w: %s needs the C# name %s, which is %s; rename the type or its module",
			ErrCSharp, what, name, other)
	}

	g.taken[name] = what

	return nil
}

// modelModules groups the commands and events by the module that declares them.
func (g *csGen) modelModules() error {
	byName := make(map[string]*csModule)

	for _, ct := range g.types {
		if ct.t.Kind != wire.KindCommand && ct.t.Kind != wire.KindEvent {
			continue
		}

		name, _ := wire.SplitName(ct.t.Name)

		mod, ok := byName[name]
		if !ok {
			mod = &csModule{name: name, api: csPascal(name) + "Api", prop: csPascal(name)}
			byName[name] = mod
			g.modules = append(g.modules, mod)
		}

		if ct.t.Kind == wire.KindCommand {
			mod.commands = append(mod.commands, ct)
		} else {
			mod.events = append(mod.events, ct)
		}
	}

	slices.SortFunc(g.modules, func(x, y *csModule) int { return strings.Compare(x.name, y.name) })

	props := map[string]string{"Session": "the session", "State": "the state",
		"Project": "the project", "ShardId": "the shard ID"}

	for _, mod := range g.modules {
		if err := g.take(mod.api, "the API class of module "+mod.name); err != nil {
			return err
		}

		if other, clash := props[mod.prop]; clash {
			return fmt.Errorf("%w: module %s needs the property %s of %s, which is %s; rename the module",
				ErrCSharp, mod.name, mod.prop, g.shardClass(), other)
		}

		props[mod.prop] = "module " + mod.name

		if err := mod.check(); err != nil {
			return err
		}
	}

	return nil
}

// check refuses a module whose commands and events cannot all be members of one class.
func (m *csModule) check() error {
	members := make(map[string]string, len(m.commands)+len(m.events))

	for _, ct := range slices.Concat(m.commands, m.events) {
		switch other, clash := members[ct.bare]; {
		case clash:
			return fmt.Errorf("%w: %s and %s would both be the member %s of %s; rename one",
				ErrCSharp, other, ct.t.Name, ct.bare, m.api)
		case csInherited(ct.bare), ct.bare == m.api:
			return fmt.Errorf("%w: %s cannot be a member of %s: C# gives the name %s another meaning there; "+
				"rename the type", ErrCSharp, ct.t.Name, m.api, ct.bare)
		}

		members[ct.bare] = ct.t.Name
	}

	return nil
}
