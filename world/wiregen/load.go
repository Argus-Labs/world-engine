package wiregen

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/types/typeutil"

	"github.com/argus-labs/world-engine/world/wire"
)

// ErrSource reports Go source the generator cannot derive a schema from.
var ErrSource = errors.New("wiregen: cannot read the schema from source")

// GenFileName is the name of the Go file the generator writes into each package.
const GenFileName = "wire.gen.go"

// The names in the world and fixed packages the generator looks for.
const (
	fnNewTable            = "NewTable"
	fnNewVar              = "NewVar"
	fnNewTimers           = "NewTimers"
	fnNewOutbox           = "NewOutbox"
	fnNewCommand          = "NewCommand"
	fnNewInput            = "NewInput"
	fnNewEvent            = "NewEvent"
	fnRegisterSnapshotter = "RegisterSnapshotter"
	nameEntity            = "Entity"
	nameFixed             = "Fixed"
	nameRegistry          = "Registry"
	nameGame              = "Game"
	nameFactory           = "Factory"
	nameVisibility        = "Visibility"
	nameFlagOption        = "flagOption"
)

// Source is what the generator read from a set of Go packages: every type and snapshotter their
// constructors register, described the same way [wire.Reflect] describes a running shard's types.
//
// The generator reads source and does not run it. It can therefore run before a package's
// generated code exists or while that code is out of date, it never executes game code, and it
// works equally in package main and library packages. Every registration must pass a constant
// string wire name, and visibility options on tables and vars must be constants.
type Source struct {
	// Decls are the registered types and snapshotters, sorted by wire name.
	Decls []wire.Decl
	// Packages are the named packages that register at least one declaration or mark a
	// //world:game constructor, sorted by import path.
	Packages []*SourcePackage
	// Foreign are packages outside the named ones whose constructors the named packages call
	// (such as world/physics, world/session, world/intershard, or helper libraries), sorted by
	// import path. Their declarations are in Decls and the lock, and their codecs are generated
	// inline in the home package's wire.gen.go rather than writing into the foreign package.
	Foreign []*SourcePackage

	types  map[*wire.TypeDesc]types.Type
	listed *listing
}

// SourcePackage is one Go package participating in a shard's schema.
type SourcePackage struct {
	Name string
	Path string
	Dir  string
	// Decls are the declarations owned by this package, sorted by wire name.
	Decls []wire.Decl

	pkg  *types.Package
	game *gameSpec
}

// gameSpec describes a constructor function annotated with //world:game.
type gameSpec struct {
	fn *types.Func
	// direct is true for func(reg *world.Registry, extra...) G and false for
	// func(extra...) world.Factory or func(extra...) func(*world.Registry) G.
	direct bool
	// wrap is true when the constructor or returned function returns a concrete Game type rather
	// than world.Factory / func(*world.Registry) world.Game, so Definition wraps it with
	// world.MakeFactory.
	wrap bool
}

// registration is one statically discovered wire registration.
type registration struct {
	name       string
	kind       wire.Kind
	typ        types.Type
	visibility wire.Visibility
	pos        token.Pos
	fset       *token.FileSet
	owner      *types.Package
}

// foreignRef identifies a function, method or package-level variable in another package that may
// register wire types.
type foreignRef struct {
	pkg  string
	recv string
	name string
}

func compareForeignRefs(x, y foreignRef) int {
	if c := strings.Compare(x.pkg, y.pkg); c != 0 {
		return c
	}

	if c := strings.Compare(x.recv, y.recv); c != 0 {
		return c
	}

	return strings.Compare(x.name, y.name)
}

// Load reads the wire registrations of the packages matching patterns, as `go list` resolves them
// from dir, together with any helper or framework constructors those packages call.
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

		for _, path := range missing {
			if slices.Contains(extra, path) {
				return nil, fmt.Errorf("%w: cannot read %s, a package whose constructor the shard calls",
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

// existingBlank returns an overlay blanking only the wire.gen.go files that already exist on disk.
func (l *listing) existingBlank() map[string][]byte {
	var out map[string][]byte

	for path, name := range l.generated {
		if _, err := os.Stat(path); err == nil {
			if out == nil {
				out = make(map[string][]byte)
			}

			out[path] = []byte("package " + name + "\n")
		}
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

// loadPackages type-checks, from source, the packages matching patterns and any foreign helper
// packages in extra. Existing wire.gen.go files in named packages are blanked via Overlay and
// ParseFile so stale generated code never prevents regeneration, even across package imports.
func loadPackages(dir string, patterns, extra []string, listed *listing) ([]*packages.Package, error) {
	pkgs, err := packages.Load(&packages.Config{
		Dir: dir,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
			packages.NeedTypesInfo | packages.NeedImports,
		Overlay: listed.existingBlank(),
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
		for _, pkgErr := range pkg.Errors {
			if pkgErr.Kind == packages.ParseError {
				return nil, fmt.Errorf("%w: %s did not load: %w", ErrSource, pkg.PkgPath, pkgErr)
			}
		}

		if pkg.Types == nil || pkg.TypesInfo == nil {
			return nil, fmt.Errorf("%w: %s did not load: %v", ErrSource, pkg.PkgPath, pkg.Errors)
		}
	}

	return pkgs, nil
}

type loader struct {
	source *Source
	descs  *typeutil.Map
}

func packageDirs(pkgs []*packages.Package) (map[string]*packages.Package, map[string]string) {
	loaded := make(map[string]*packages.Package, len(pkgs))
	dirs := make(map[string]string, len(pkgs))

	for _, pkg := range pkgs {
		loaded[pkg.PkgPath] = pkg
		if d := packageDir(pkg); d != "" {
			dirs[pkg.PkgPath] = d
		}

		for path, imp := range pkg.Imports {
			if dirs[path] == "" {
				if d := packageDir(imp); d != "" {
					dirs[path] = d
				}
			}
		}
	}

	return loaded, dirs
}

// read derives the schema source from one packages.Load pass. When a named package calls a foreign
// helper constructor whose package was not yet loaded from source, read returns those missing
// import paths so Load can reload with them.
func read(pkgs []*packages.Package, named map[string]struct{}, patterns []string) (*Source, []string, error) {
	l := &loader{
		source: &Source{types: make(map[*wire.TypeDesc]types.Type)},
		descs:  new(typeutil.Map),
	}

	loaded, dirs := packageDirs(pkgs)

	namedOut, foreignRegs, queue, holder, err := l.readNamed(pkgs, named)
	if err != nil {
		return nil, nil, err
	}

	tracedRegs, missing, err := traceForeign(queue, loaded, named)
	if err != nil || len(missing) > 0 {
		return nil, missing, err
	}

	foreignByPath := make(map[string]*SourcePackage)
	for _, reg := range slices.Concat(foreignRegs, tracedRegs) {
		if err := l.addForeignReg(foreignByPath, dirs, reg); err != nil {
			return nil, nil, err
		}
	}

	l.source.Packages = namedOut

	for _, sp := range foreignByPath {
		if len(sp.Decls) > 0 {
			l.source.Foreign = append(l.source.Foreign, sp)
		}
	}

	if len(l.source.Decls) == 0 {
		return nil, nil, fmt.Errorf("%w: no world registrations found in %s",
			ErrSource, strings.Join(patterns, " "))
	}

	// A game whose every type comes from framework or foreign constructors still needs a home
	// package for its lock and wire.gen.go.
	if len(l.source.Packages) == 0 && holder != nil {
		l.source.Packages = append(l.source.Packages, &SourcePackage{
			Name: holder.Name, Path: holder.PkgPath, Dir: packageDir(holder), pkg: holder.Types,
		})
	}

	sortSource(l.source)

	if err := checkSingleGame(l.source.Packages); err != nil {
		return nil, nil, err
	}

	return l.source, nil, nil
}

func sortSource(s *Source) {
	byName := func(x, y wire.Decl) int { return strings.Compare(x.Name, y.Name) }
	byPath := func(x, y *SourcePackage) int { return strings.Compare(x.Path, y.Path) }

	slices.SortFunc(s.Decls, byName)
	slices.SortFunc(s.Packages, byPath)
	slices.SortFunc(s.Foreign, byPath)

	for _, pkg := range slices.Concat(s.Packages, s.Foreign) {
		slices.SortFunc(pkg.Decls, byName)
	}
}

func checkSingleGame(pkgs []*SourcePackage) error {
	var first *SourcePackage

	for _, pkg := range pkgs {
		if pkg.game == nil {
			continue
		}

		if first != nil {
			return fmt.Errorf("%w: only one //world:game per schema (%s and %s)",
				ErrSource, first.Path, pkg.Path)
		}

		first = pkg
	}

	return nil
}

// readNamed scans every named package whole. It returns the named packages that participate in the
// schema, any framework registrations emitted under foreign packages, the queue of foreign helper
// references to trace, and the first named package in import-path order that references a foreign
// or framework constructor.
func (l *loader) readNamed(
	pkgs []*packages.Package, named map[string]struct{},
) ([]*SourcePackage, []registration, []foreignRef, *packages.Package, error) {
	var (
		namedPkgs   []*packages.Package
		out         []*SourcePackage
		foreignRegs []registration
		queue       []foreignRef
		holder      *packages.Package
	)

	for _, pkg := range pkgs {
		if _, ok := named[pkg.PkgPath]; ok {
			namedPkgs = append(namedPkgs, pkg)
		}
	}

	slices.SortFunc(namedPkgs, func(x, y *packages.Package) int { return strings.Compare(x.PkgPath, y.PkgPath) })

	for _, pkg := range namedPkgs {
		sp, fregs, refs, err := l.readOneNamed(pkg, named)
		if err != nil {
			return nil, nil, nil, nil, err
		}

		foreignRegs = append(foreignRegs, fregs...)
		queue = append(queue, refs...)

		if len(sp.Decls) > 0 || sp.game != nil {
			out = append(out, sp)
		}

		if (len(fregs) > 0 || len(refs) > 0) && holder == nil {
			holder = pkg
		}
	}

	return out, foreignRegs, queue, holder, nil
}

func (l *loader) readOneNamed(
	pkg *packages.Package, named map[string]struct{},
) (*SourcePackage, []registration, []foreignRef, error) {
	s := newScanner(pkg)
	if err := s.scanAll(); err != nil {
		return nil, nil, nil, err
	}

	game, err := s.gameFactory()
	if err != nil {
		return nil, nil, nil, err
	}

	sp := &SourcePackage{
		Name: pkg.Name,
		Path: pkg.PkgPath,
		Dir:  packageDir(pkg),
		pkg:  pkg.Types,
		game: game,
	}

	var foreignRegs []registration

	for _, reg := range s.regs {
		if reg.owner != pkg.Types {
			foreignRegs = append(foreignRegs, reg)
			continue
		}

		decl, err := l.makeDecl(reg)
		if err != nil {
			return nil, nil, nil, err
		}

		sp.Decls = append(sp.Decls, decl)
		l.source.Decls = append(l.source.Decls, decl)
	}

	refs := slices.DeleteFunc(s.foreign, func(ref foreignRef) bool {
		_, isNamed := named[ref.pkg]

		return isNamed
	})

	return sp, foreignRegs, refs, nil
}

// traceForeign follows calls into foreign helper packages, scanning only declarations reachable
// from the called constructors.
func traceForeign(
	queue []foreignRef, loaded map[string]*packages.Package, named map[string]struct{},
) ([]registration, []string, error) {
	scanners := make(map[string]*scanner)
	seen := make(map[foreignRef]struct{})
	missing := make(map[string]struct{})

	slices.SortFunc(queue, compareForeignRefs)

	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]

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
			scanners[ref.pkg] = s
		}

		more, err := s.scanReachable(ref)
		if err != nil {
			return nil, nil, fmt.Errorf("%w (in %s, a package whose constructor the shard calls)", err, ref.pkg)
		}

		slices.SortFunc(more, compareForeignRefs)
		queue = append(queue, more...)
	}

	if len(missing) > 0 {
		return nil, slices.Sorted(maps.Keys(missing)), nil
	}

	var regs []registration
	for _, path := range slices.Sorted(maps.Keys(scanners)) {
		regs = append(regs, scanners[path].regs...)
	}

	return regs, nil, nil
}

func (l *loader) addForeignReg(
	byPath map[string]*SourcePackage, dirs map[string]string, reg registration,
) error {
	decl, err := l.makeDecl(reg)
	if err != nil {
		return err
	}

	path := reg.owner.Path()

	sp := byPath[path]
	if sp == nil {
		sp = &SourcePackage{
			Name: reg.owner.Name(),
			Path: path,
			Dir:  dirs[path],
			pkg:  reg.owner,
		}
		byPath[path] = sp
	}

	sp.Decls = append(sp.Decls, decl)
	l.source.Decls = append(l.source.Decls, decl)

	return nil
}

func (l *loader) makeDecl(reg registration) (wire.Decl, error) {
	var (
		desc *wire.TypeDesc
		err  error
	)

	if reg.kind != wire.KindSnapshotter {
		desc, err = l.describe(reg.typ, formatPos(reg.fset, reg.pos))
		if err != nil {
			return wire.Decl{}, err
		}
	}

	return wire.Decl{
		Name:       reg.name,
		Kind:       reg.kind,
		Visibility: reg.visibility,
		Type:       desc,
	}, nil
}

func formatPos(fset *token.FileSet, pos token.Pos) string {
	if fset == nil || !pos.IsValid() {
		return "<unknown>"
	}

	p := fset.Position(pos)

	return fmt.Sprintf("%s:%d", filepath.Base(p.Filename), p.Line)
}

func packageDir(pkg *packages.Package) string {
	if pkg == nil {
		return ""
	}

	if pkg.Dir != "" {
		return pkg.Dir
	}

	if len(pkg.GoFiles) > 0 {
		return filepath.Dir(pkg.GoFiles[0])
	}

	if len(pkg.CompiledGoFiles) > 0 {
		return filepath.Dir(pkg.CompiledGoFiles[0])
	}

	return ""
}
