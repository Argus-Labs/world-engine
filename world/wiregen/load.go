package wiregen

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/argus-labs/world-engine/world/wire"
)

// ErrSource reports Go source the generator cannot derive a schema from.
var ErrSource = errors.New("wiregen: cannot read the manifest from source")

// GenFileName is the name of the Go file the generator writes into each package.
const GenFileName = "wire.gen.go"

// The names in the world package the generator looks for.
const (
	fnModule      = "Module"
	fnComponent   = "Component"
	fnSingleton   = "Singleton"
	fnQueue       = "Queue"
	fnOutbox      = "Outbox"
	fnSignal      = "Signal"
	fnCommand     = "Command"
	fnEvent       = "Event"
	fnFrom        = "From"
	nameExt       = "External"
	nameModuleDef = "ModuleDef"
	nameEntity    = "Entity"
	nameFixed     = "Fixed"
	nameList      = "Slice"
	nameMap       = "Map"
	methodEqual   = "Equal"
)

// Source is what the generator read from a set of Go packages: every type their modules
// register, described the same way wire.Reflect describes a running shard's types.
//
// The generator reads source and does not run it. It can therefore run before the package's
// generated code exists or while that code is out of date, it never executes game code, and it
// sees what only source shows: which receiver a type's methods use, and whether a type already
// has an Equal method. The price is that a manifest must be written so that it can be read:
// world.Module called with a constant name, and every world.Component, Singleton, Queue,
// Outbox, Command, Event and Signal call either inside that Module call or in a function reached
// from the function that makes it. A component's or singleton's visibility must be written out as
// a constant, and every option passed to world.Signal must be written directly as world.External
// (or a typed constant equal to it) or a direct world.From(...) call rather than a runtime
// variable or helper call.
type Source struct {
	// Decls are the registered types, sorted by wire name.
	Decls []wire.Decl
	// Packages are the packages that register at least one type, sorted by import path.
	Packages []*SourcePackage
	// Foreign are the packages outside the ones the generator was run on whose modules those
	// packages include, such as the framework's session.Module, sorted by import path. Each
	// holds the types of the included modules only. Those types are in Decls, and so in the
	// lock, but the generator writes no file into a foreign package.
	Foreign []*SourcePackage

	types map[*wire.TypeDesc]types.Type
	// listed is what the patterns of the load named.
	listed *listing
}

// SourcePackage is one Go package that declares modules.
type SourcePackage struct {
	Name string
	Path string
	Dir  string
	// Decls are the types this package's modules register, sorted by wire name.
	Decls []wire.Decl

	pkg  *types.Package
	game *types.Func
}

// registration is one world.Component[T]() call, or one of its siblings.
type registration struct {
	kind   wire.Kind
	typ    types.Type
	pos    token.Pos
	pkg    *packages.Package
	module string
	// visibility is a component's or singleton's.
	visibility wire.Visibility
	// skip is set for a signal that is not External: it never leaves the shard.
	skip bool
	// owners is set instead of module, in a foreign package, for a registration that no one
	// module owns: the names of the modules that reach it.
	owners []string
}

// Load reads the manifests of the packages matching patterns, as `go list` would resolve them
// from dir, and of the modules those packages include from other packages.
//
// A shard's manifest may include a module that lives outside the game: session.Module,
// intershard.Module, server.DebugModule. The generator finds one by its mention: anywhere in the named
// packages, a use of a function or a package-level variable of another package that yields a
// world.ModuleDef includes the modules that function builds. Such a package is read too, the
// types of the included modules join the schema, and the package is listed in Source.Foreign.
func Load(dir string, patterns ...string) (*Source, error) {
	var extra []string

	listed, err := listPackages(dir, patterns)
	if err != nil {
		return nil, err
	}

	for {
		pkgs, err := loadPackages(dir, patterns, extra, listed)
		if err != nil {
			return nil, err
		}

		source, missing, err := read(pkgs, listed.named, patterns)
		if err != nil {
			return nil, err
		}

		if len(missing) == 0 {
			source.listed = listed

			return source, nil
		}

		// A module the game includes lives in a package that was not read from source. Read
		// everything again with it: one type-check then covers the game and the module, so a
		// type both mention is one type.
		for _, path := range missing {
			if slices.Contains(extra, path) {
				return nil, fmt.Errorf("%w: cannot read %s, a package whose module the shard includes",
					ErrSource, path)
			}
		}

		extra = append(extra, missing...)
	}
}

// listing is what the patterns of a run name: the named packages.
type listing struct {
	// named holds the import paths of the named packages.
	named map[string]struct{}
	// generated maps the path of each named package's generated file, which may not exist, to
	// the package's name.
	generated map[string]string
}

// blank returns the source of an empty generated file for each named package.
func (l *listing) blank() map[string][]byte {
	out := make(map[string][]byte, len(l.generated))
	for path, name := range l.generated {
		out[path] = []byte("package " + name + "\n")
	}

	return out
}

// listPackages resolves the patterns to the named packages.
func listPackages(dir string, patterns []string) (*listing, error) {
	listed, err := packages.Load(&packages.Config{Dir: dir, Mode: packages.NeedName | packages.NeedFiles}, patterns...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSource, err)
	}

	out := &listing{named: make(map[string]struct{}, len(listed)), generated: make(map[string]string, len(listed))}

	for _, pkg := range listed {
		out.named[pkg.PkgPath] = struct{}{}

		if len(pkg.GoFiles) > 0 && pkg.Name != "" {
			out.generated[filepath.Join(filepath.Dir(pkg.GoFiles[0]), GenFileName)] = pkg.Name
		}
	}

	return out, nil
}

// loadPackages type-checks, from source, the packages matching patterns, and beside them the
// packages with the import paths in extra. What they import is read from compiled export data.
//
// A generated file from an earlier run in a named package is read as an empty one, so that
// out-of-date generated code cannot stop the generator from running. It is replaced where the
// file is parsed and not with an overlay: an overlay makes the loader distrust every export
// file and type-check the whole import graph from source, which for a game that includes the
// framework's session service is hundreds of packages.
func loadPackages(dir string, patterns, extra []string, listed *listing) ([]*packages.Package, error) {
	pkgs, err := packages.Load(&packages.Config{
		Dir: dir,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
			packages.NeedTypesInfo | packages.NeedImports,
		ParseFile: func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
			if name, generated := listed.generated[filename]; generated {
				src = []byte("package " + name + "\n")
			}

			return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments)
		},
	}, append(slices.Clone(patterns), extra...)...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSource, err)
	}

	if len(pkgs) == 0 {
		return nil, fmt.Errorf("%w: no packages match %s", ErrSource, strings.Join(patterns, " "))
	}

	for _, pkg := range pkgs {
		if pkg.Types == nil || pkg.TypesInfo == nil {
			return nil, fmt.Errorf("%w: %s did not load: %v", ErrSource, pkg.PkgPath, pkg.Errors)
		}
	}

	return pkgs, nil
}

type loader struct {
	source *Source
	// descs holds the one description of each Go type.
	descs *typeutil.Map
}

// moduleRef is a mention of something in another package that yields a world.ModuleDef: the
// package's import path, and the name of its function or variable.
type moduleRef struct {
	pkg, name string
}

func compareRefs(x, y moduleRef) int {
	if c := strings.Compare(x.pkg, y.pkg); c != 0 {
		return c
	}

	return strings.Compare(x.name, y.name)
}

// read derives the source of one load: the manifests of the named packages, whole, and the
// modules they include from other packages. When it needs a package the load did not read from
// source, it returns the import paths of all such packages instead, for the caller to load again
// with them.
func read(pkgs []*packages.Package, named map[string]struct{}, patterns []string) (*Source, []string, error) {
	l := &loader{
		source: &Source{types: make(map[*wire.TypeDesc]types.Type)},
		descs:  new(typeutil.Map),
	}

	loaded := make(map[string]*packages.Package, len(pkgs))
	for _, pkg := range pkgs {
		loaded[pkg.PkgPath] = pkg
	}

	queue, holder, err := l.readNamed(pkgs, named)
	if err != nil {
		return nil, nil, err
	}

	foreign, missing, err := include(queue, loaded, named)
	if err != nil || len(missing) > 0 {
		return nil, missing, err
	}

	for _, s := range foreign {
		out, err := l.collect(s, s.included)
		if err != nil {
			return nil, nil, err
		}

		if len(out.Decls) > 0 {
			l.source.Foreign = append(l.source.Foreign, out)
		}
	}

	if len(l.source.Decls) == 0 {
		return nil, nil, fmt.Errorf("%w: no world.Module in %s declares a state or message type",
			ErrSource, strings.Join(patterns, " "))
	}

	// A game whose every type comes from elsewhere still needs a home for its lock: the package
	// that includes the modules.
	if len(l.source.Packages) == 0 && holder != nil {
		l.source.Packages = append(l.source.Packages, &SourcePackage{
			Name: holder.Name, Path: holder.PkgPath, Dir: packageDir(holder), pkg: holder.Types,
		})
	}

	byName := func(x, y wire.Decl) int { return strings.Compare(x.Name, y.Name) }
	byPath := func(x, y *SourcePackage) int { return strings.Compare(x.Path, y.Path) }

	slices.SortFunc(l.source.Decls, byName)
	slices.SortFunc(l.source.Packages, byPath)
	slices.SortFunc(l.source.Foreign, byPath)

	for _, pkg := range slices.Concat(l.source.Packages, l.source.Foreign) {
		slices.SortFunc(pkg.Decls, byName)
	}

	return l.source, nil, nil
}

// readNamed reads the named packages whole. It returns the modules of other packages they
// mention, and the first of them, in import-path order, that mentions one.
func (l *loader) readNamed(
	pkgs []*packages.Package, named map[string]struct{},
) ([]moduleRef, *packages.Package, error) {
	var (
		queue  []moduleRef
		holder *packages.Package
	)

	for _, pkg := range pkgs {
		if _, isNamed := named[pkg.PkgPath]; !isNamed {
			continue
		}

		s := newScanner(pkg)
		if err := s.walk(false); err != nil {
			return nil, nil, err
		}

		out, err := l.collect(s, nil)
		if err != nil {
			return nil, nil, err
		}

		out.game, err = s.gameFactory()
		if err != nil {
			return nil, nil, err
		}

		if len(out.Decls) > 0 || out.game != nil {
			l.source.Packages = append(l.source.Packages, out)
		}

		// Only a reference outside the selected packages can supply foreign types.
		// In a bare shard, main calls game.Modules and game includes session.Module.
		// The lock belongs to game even when the pattern also selects main.
		refs := slices.DeleteFunc(s.references(nil), func(ref moduleRef) bool {
			_, selected := named[ref.pkg]

			return selected
		})
		if len(refs) > 0 && (holder == nil || pkg.PkgPath < holder.PkgPath) {
			holder = pkg
		}

		queue = append(queue, refs...)
	}

	return queue, holder, nil
}

// include follows the mentions of other packages' modules. It scans each mentioned package,
// marks the modules the mentioned function builds, and follows what that function mentions in
// turn. It returns the scanners of those packages in import-path order, or else the import paths
// of the mentioned packages that the load did not read from source.
func include(
	queue []moduleRef, loaded map[string]*packages.Package, named map[string]struct{},
) ([]*scanner, []string, error) {
	var (
		scanners = make(map[string]*scanner)
		seen     = make(map[moduleRef]struct{})
		missing  = make(map[string]struct{})
	)

	slices.SortFunc(queue, compareRefs)

	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]

		// A named package is read whole already.
		if _, isNamed := named[ref.pkg]; isNamed {
			continue
		}

		if _, done := seen[ref]; done {
			continue
		}

		seen[ref] = struct{}{}

		pkg, ok := loaded[ref.pkg]
		if !ok || len(pkg.Syntax) == 0 {
			missing[ref.pkg] = struct{}{}

			continue
		}

		s := scanners[ref.pkg]
		if s == nil {
			s = newScanner(pkg)
			if err := s.walk(true); err != nil {
				return nil, nil, fmt.Errorf("%w (in %s, a package whose module the shard includes)", err, ref.pkg)
			}

			scanners[ref.pkg] = s
		}

		queue = append(queue, s.include(ref.name)...)
	}

	if len(missing) > 0 {
		return nil, slices.Sorted(maps.Keys(missing)), nil
	}

	out := make([]*scanner, 0, len(scanners))
	for _, path := range slices.Sorted(maps.Keys(scanners)) {
		out = append(out, scanners[path])
	}

	return out, nil, nil
}

func packageDir(pkg *packages.Package) string {
	if pkg.Dir != "" || len(pkg.GoFiles) == 0 {
		return pkg.Dir
	}

	return filepath.Dir(pkg.GoFiles[0])
}

// collect describes the types a scanned package registers and adds them to the source. only,
// when it is not nil, holds the names of the modules to take: the rest of the package is left
// out.
func (l *loader) collect(s *scanner, only map[string]struct{}) (*SourcePackage, error) {
	pkg := s.pkg
	out := &SourcePackage{Name: pkg.Name, Path: pkg.PkgPath, Dir: packageDir(pkg), pkg: pkg.Types}

	for _, reg := range s.regs {
		if only != nil {
			if err := s.undecided(reg, only); err != nil {
				return nil, err
			}

			if _, taken := only[reg.module]; !taken {
				continue
			}
		}

		if reg.skip {
			continue
		}

		desc, err := l.describe(reg.typ, s.position(reg.pos))
		if err != nil {
			return nil, err
		}

		decl := wire.Decl{
			Name:       reg.module + "." + typeName(reg.typ),
			Kind:       reg.kind,
			Visibility: reg.visibility,
			Type:       desc,
		}
		out.Decls = append(out.Decls, decl)
		l.source.Decls = append(l.source.Decls, decl)
	}

	return out, nil
}
