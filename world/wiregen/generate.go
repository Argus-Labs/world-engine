// Package wiregen is the generator behind `world gen`. From the Go packages that register a
// shard's stores and messages it derives the wire schema, brings world.lock up to date with it,
// and writes the Go codecs for the types the lock pins and a .proto file for the ones clients
// receive.
package wiregen

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/argus-labs/world-engine/world/wire"
)

// ErrBreaking reports Go types that differ from world.lock in a way that breaks the wire, when
// the caller did not say that is intended.
var ErrBreaking = errors.New("wiregen: the change breaks the wire protocol")

// ErrOldLock reports a cardinal.lock where world.lock belongs: the lock under its name from before
// the framework was called World. The generator does not read it. Without this error it would
// start a new lock and renumber every type.
var ErrOldLock = errors.New("wiregen: found cardinal.lock where world.lock belongs")

// oldLockFileName is the name the lock had before the framework was called World.
const oldLockFileName = "cardinal.lock"

// Options say what to generate and where.
type Options struct {
	// Dir is the directory the package patterns are resolved from. Empty is the current one.
	Dir string
	// Patterns name the Go packages that register the shard's state and messages, as `go list`
	// takes them. None is the package in Dir. A shard built from several packages names them all:
	// one lock pins the whole shard.
	Patterns []string
	// LockPath is the path of world.lock. A //world:game declaration places it in the game
	// package. Otherwise the default is the root package of the import graph (first in
	// import-path order). A package in the lock's directory embeds it, when the file is named
	// world.lock. A lock under another name is the caller's own. It cannot displace a package's
	// world.lock or cardinal.lock.
	LockPath string
	// ProtoPackage is the protobuf package of the .proto file. Empty is the Go name of the home
	// package.
	ProtoPackage string
	// ProtoPath is the path of the .proto file. Empty is "<ProtoPackage>.proto" next to the lock.
	ProtoPath string
	// Renames are notes that a type or field in the lock has a new name in the Go code. A note
	// is needed once, for the run that updates the lock.
	Renames []wire.Rename
	// AllowBreaking lets a run write a lock after a breaking change: one that raises the protocol
	// epoch, or one to a private type that keeps the epoch but loses data stored under the old
	// lock. Without it a breaking change is an error, so that a renamed field cannot retire its
	// number unnoticed.
	AllowBreaking bool
}

// File is one file the generator produces.
type File struct {
	Path    string
	Content []byte
	// Stale is set when the file on disk is missing or holds something else.
	Stale bool
}

// Result is what one run of the generator produces. Nothing is on disk until Write.
type Result struct {
	// Files includes the lock, protocol, Go codecs and any requested client bindings.
	Files

	// Lock is the lock the files were generated from.
	Lock *wire.Lock
	// LockPath is the path of world.lock.
	LockPath string
	// Findings are the differences between the Go types and the lock found on disk.
	Findings []wire.Finding
	// Foreign are the packages outside the named ones whose constructors the shard calls: see
	// Source.Foreign. The lock pins those types and their codecs are generated inline in the home
	// package's wire.gen.go; no file is written into a foreign package.
	Foreign []*SourcePackage

	// protoPkg caches the resolved protobuf package from Generate so client binding helpers do
	// not have to re-parse the generated .proto text.
	protoPkg string
}

// Generate reads the packages and the lock on disk and returns what the generated files should
// hold. It writes nothing.
//
// When the Go types break the wire protocol and AllowBreaking is not set, it returns an error
// wrapping ErrBreaking together with a Result that holds the findings and no files.
func Generate(opts Options) (*Result, error) {
	return generate(opts, true)
}

func generate(opts Options, checkCompile bool) (*Result, error) {
	if len(opts.Patterns) == 0 {
		opts.Patterns = []string{"."}
	}

	source, err := Load(opts.Dir, opts.Patterns...)
	if err != nil {
		return nil, err
	}

	schema, err := wire.Build(source.Decls)
	if err != nil {
		return nil, err
	}

	home := pickHome(source.Packages)

	if opts.LockPath, err = pathOr(opts.Dir, opts.LockPath, filepath.Join(home.Dir, wire.LockFileName)); err != nil {
		return nil, err
	}

	if err := checkLockName(opts.LockPath, source.Packages); err != nil {
		return nil, err
	}

	if opts.ProtoPackage == "" {
		opts.ProtoPackage = home.Name
	}

	result, err := updateLock(opts, schema)
	if err != nil {
		return result, err
	}

	if result.Files, err = generateFiles(opts, source, home, result.Lock, checkCompile); err != nil {
		return nil, err
	}

	result.protoPkg = opts.ProtoPackage
	result.Foreign = source.Foreign

	for i, f := range result.Files {
		result.Files[i], err = outputFile(f.Path, f.Content)
		if err != nil {
			return nil, err
		}
	}

	return result, nil
}

// pickHome selects the package that owns world.lock and aggregates shard codecs: the //world:game
// package when present, otherwise the first package in import-path order that no other named
// package imports.
func pickHome(pkgs []*SourcePackage) *SourcePackage {
	for _, pkg := range pkgs {
		if pkg.game != nil {
			return pkg
		}
	}

	for _, candidate := range pkgs {
		imported := false

		for _, other := range pkgs {
			if other != candidate && importsTransitively(other.pkg, candidate.Path) {
				imported = true
				break
			}
		}

		if !imported {
			return candidate
		}
	}

	return pkgs[0]
}

// updateLock brings the lock on disk up to date with the schema, in memory.
func updateLock(opts Options, schema wire.Schema) (*Result, error) {
	current, err := readLock(opts.LockPath)
	if err != nil {
		return nil, err
	}

	lock, findings := current.Update(schema, opts.Renames...)

	for _, f := range findings {
		if f.Change == wire.RenameUnmatched {
			return nil, fmt.Errorf("%w: the rename %s -> %s names nothing in %s, or a name already in use",
				ErrSource, f.Was, f.Now, opts.LockPath)
		}
	}

	result := &Result{Lock: lock, LockPath: opts.LockPath, Findings: findings}

	// A lock that is not there yet cannot be broken.
	if current != nil && wire.Breaking(findings) && !opts.AllowBreaking {
		if lock.Epoch == current.Epoch {
			return result, fmt.Errorf("%w: data stored under the lock would be lost; protocol epoch %d stays, "+
				"since no client receives the types", ErrBreaking, current.Epoch)
		}

		return result, fmt.Errorf("%w: protocol epoch %d would become %d", ErrBreaking, current.Epoch, lock.Epoch)
	}

	return result, nil
}

// generateFiles returns the lock, the .proto file for clients and the Go file of each package,
// after checking that the packages compile with their Go files.
func generateFiles(
	opts Options, source *Source, home *SourcePackage, lock *wire.Lock, checkCompile bool,
) ([]File, error) {
	proto, err := ClientProto(lock, opts.ProtoPackage)
	if err != nil {
		return nil, err
	}

	protoPath, err := pathOr(opts.Dir, opts.ProtoPath, filepath.Join(filepath.Dir(opts.LockPath), proto.Name))
	if err != nil {
		return nil, err
	}

	files := []File{
		{Path: opts.LockPath, Content: lock.Format()},
		{Path: protoPath, Content: proto.Format()},
	}

	plain := make(map[string][]byte, len(source.Packages))

	for _, pkg := range source.Packages {
		embeds := filepath.Clean(pkg.Dir) == filepath.Dir(opts.LockPath) &&
			filepath.Base(opts.LockPath) == wire.LockFileName

		if pkg.game != nil && !embeds {
			return nil, fmt.Errorf("%w: //world:game requires world.lock in %s", ErrSource, pkg.Dir)
		}

		code, err := source.goFile(pkg, lock, pkg == home, embeds)
		if err != nil {
			return nil, err
		}

		path := filepath.Join(pkg.Dir, GenFileName)
		files = append(files, File{Path: path, Content: code})

		// The copy that is compiled as a check carries no embed directive: the lock it names may
		// not be on disk yet. It still declares WireLock, which the shard's main calls and which
		// may be one of the packages checked.
		plain[path] = bytes.Replace(code, []byte("//go:embed "+wire.LockFileName+"\n"), nil, 1)
	}

	if err := distinctOutputs(files); err != nil {
		return nil, err
	}

	if checkCompile {
		if err := compiles(opts.Dir, opts.Patterns, source.listed, plain); err != nil {
			return nil, err
		}
	}

	return files, nil
}

// distinctOutputs prevents one generated file from overwriting another in the same run.
func distinctOutputs(files []File) error {
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if seen[file.Path] {
			return fmt.Errorf("%w: multiple outputs target %s", ErrSource, file.Path)
		}

		seen[file.Path] = true
	}

	return nil
}

// pathOr returns path made absolute from dir, or fallback when no path was given.
func pathOr(dir, path, fallback string) (string, error) {
	if path == "" {
		return fallback, nil
	}

	return absolute(dir, path)
}

func absolute(dir, path string) (string, error) {
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}

	abs, err := filepath.Abs(filepath.Join(dir, path))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrSource, err)
	}

	return abs, nil
}

// A run replaces the codecs of every participating package. Redirecting the lock must
// not silently strip WireLock or start a new numbering beside an existing lock.
func checkLockName(path string, pkgs []*SourcePackage) error {
	dir := filepath.Dir(path)
	if filepath.Base(path) == oldLockFileName {
		return fmt.Errorf("%w: %s; rename it first: git mv %s %s, and pass %s",
			ErrOldLock, path, oldLockFileName, wire.LockFileName, filepath.Join(dir, wire.LockFileName))
	}

	if err := checkLockDir(path, dir); err != nil {
		return err
	}

	for _, pkg := range pkgs {
		if pkg.Dir != dir {
			if err := checkLockDir(path, pkg.Dir); err != nil {
				return err
			}
		}
	}

	return nil
}

func checkLockDir(path, dir string) error {
	current := filepath.Join(dir, wire.LockFileName)
	switch _, err := os.Lstat(current); {
	case err == nil:
		if path != current {
			return fmt.Errorf("%w: --lock %s would displace %s; use --lock %s", ErrSource, path, current, current)
		}

		if _, err := os.Stat(current); err != nil {
			return fmt.Errorf("%w: %w", ErrSource, err)
		}

		return nil
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%w: %w", ErrSource, err)
	}

	switch _, err := os.Lstat(filepath.Join(dir, oldLockFileName)); {
	case err == nil:
		return fmt.Errorf("%w: %s has %s and no %s; rename it first: git mv %s %s",
			ErrOldLock, dir, oldLockFileName, wire.LockFileName, oldLockFileName, wire.LockFileName)
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%w: %w", ErrSource, err)
	}

	return nil
}

// readLock returns the lock on disk, or nil when there is none yet.
func readLock(path string) (*wire.Lock, error) {
	text, err := os.ReadFile(path)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil //nolint:nilnil // no lock yet is not an error, and a nil lock is an empty one
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrSource, err)
	}

	lock, err := wire.ParseLock(string(text))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	return lock, nil
}

// compiles checks that the named packages compile with the generated files in place. A named
// package that gets no generated file is compiled with an empty one, as the generator read it.
//
// The go command does the compiling, with the files as an overlay: it compiles the packages the
// overlay touches and takes the rest from its build cache, and nothing is type-checked here.
func compiles(dir string, patterns []string, listed *listing, generated map[string][]byte) error {
	overlay := listed.blank()
	maps.Copy(overlay, generated)

	pkgs, err := packages.Load(&packages.Config{
		Dir:     dir,
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedExportFile,
		Overlay: overlay,
	}, patterns...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSource, err)
	}

	for _, pkg := range pkgs {
		if len(pkg.Errors) > 0 {
			return fmt.Errorf(
				"%w: %s does not compile with its generated code: %w",
				ErrSource,
				pkg.PkgPath,
				pkg.Errors[0],
			)
		}
	}

	return nil
}

// Summary describes the run in a few lines, for the command to print.
func (r *Result) Summary() string {
	var b strings.Builder

	for _, f := range r.Findings {
		b.WriteString(f.String() + "\n")
	}

	for _, pkg := range r.Foreign {
		names := make([]string, len(pkg.Decls))
		for i, decl := range pkg.Decls {
			names[i] = decl.Name
		}

		fmt.Fprintf(&b, "included from %s: %s (in the lock; codecs generated inline)\n",
			pkg.Path, strings.Join(names, ", "))
	}

	registered := 0

	for i := range r.Lock.Types {
		if r.Lock.Types[i].Kind.Registered() {
			registered++
		}
	}

	hash := r.Lock.Hash()
	fmt.Fprintf(&b, "%d registered types, protocol epoch %d, schema hash %x, revision %s\n",
		registered, r.Lock.Epoch, hash[:6], r.Lock.Revision())

	return b.String()
}

func outputFile(path string, content []byte) (File, error) {
	file := File{Path: path, Content: content, Stale: true}

	switch onDisk, err := os.ReadFile(path); {
	case err == nil:
		file.Stale = !bytes.Equal(onDisk, content)
	case !errors.Is(err, os.ErrNotExist):
		return File{}, fmt.Errorf("%w: %w", ErrSource, err)
	}

	return file, nil
}

func (r *Result) addClient(file File) error {
	r.Files = append(r.Files, file)
	if err := distinctOutputs(r.Files); err != nil {
		r.Files = r.Files[:len(r.Files)-1]

		return err
	}

	return nil
}

// protoPackage returns the protobuf package of the run, falling back to reading the .proto file
// when Result was constructed directly outside Generate.
func (r *Result) protoPackage() string {
	if r.protoPkg != "" {
		return r.protoPkg
	}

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
