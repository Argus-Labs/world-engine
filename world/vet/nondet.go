package vet

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// The fixes the nondeterminism rule suggests.
const (
	fixClock  = "use the Tick passed to Run: its Number and Time are the same in every replay"
	fixRandom = "use a world.RNG kept in state, so the stream is part of the snapshot"
	fixSeed   = "maphash is seeded at random by design, and a Hash given no seed picks one on first use: " +
		"hash with a fixed function such as hash/fnv, or draw from a world.RNG kept in state"
	fixSerial  = "systems run one at a time: pass values with a Signal, a Queue or a table"
	fixIO      = "do I/O on the host side: data comes in as commands and leaves as events or outbox messages"
	fixRuntime = "do not let scheduler or machine facts into state"
	fixAddress = "an address is different on every run: never store or order by one"
	fixCgo     = "C code is outside every determinism check: keep it out of simulation packages"
	msgCgo     = "cgo runs C code the determinism checks cannot see"
)

// nondetSource says which package-level names of one package are sources of nondeterminism.
type nondetSource struct {
	does string // what using the package does, for the message
	fix  string
	// only limits the rule to these names. When nil, every function and variable counts.
	only []string
	// named says what a few names do, where it differs from does.
	named map[string]string
	// except lists names that are harmless: constructors that take an explicit seed.
	except []string
	// receivers lists the types of the package whose methods perform the I/O (io.Reader, os.File).
	// Methods of its other types are pure: an os.FileMode or a net.IP only holds a value.
	receivers []string
	// methods limits the rule to these methods of the receivers. When nil, every method counts.
	methods []string
	// funcsOnly leaves the package's variables alone (io.EOF is only an error value).
	funcsOnly bool
}

// nondetSources is the read-only lookup table of nondeterministic stdlib packages and symbols.
//
//nolint:gochecknoglobals // read-only analyzer lookup table
var nondetSources = buildNondetSources()

func buildNondetSources() map[string]nondetSource {
	clock := []string{"Now", "Since", "Until", "After", "AfterFunc", "Tick", "NewTimer", "NewTicker", "Sleep"}
	seeded := []string{"New", "NewSource", "NewPCG", "NewChaCha8", "NewZipf"}
	scheduler := []string{
		"NumCPU", "NumGoroutine", "GOMAXPROCS", "Gosched", "ReadMemStats", "SetFinalizer", "AddCleanup",
	}
	stdio := []string{"Print", "Printf", "Println", "Scan", "Scanf", "Scanln"}
	system := nondetSource{
		does: "does I/O or reads the environment", fix: fixIO,
		receivers: []string{"File", "Process", "Root", "Cmd"},
	}
	network := nondetSource{
		does: "does network I/O", fix: fixIO,
		receivers: []string{
			"Conn", "PacketConn", "Listener", "TCPConn", "UDPConn", "IPConn", "UnixConn", "TCPListener",
			"UnixListener", "Dialer", "Resolver", "ListenConfig", "Client", "Server", "Transport",
		},
	}
	stream := nondetSource{
		does: "does I/O", fix: fixIO, funcsOnly: true,
		// The interfaces that declare the methods: an io.ReadCloser's Read belongs to io.Reader.
		receivers: []string{
			"Reader", "Writer", "Closer", "Seeker", "ReaderFrom", "WriterTo", "ReaderAt", "WriterAt",
			"ByteReader", "ByteScanner", "ByteWriter", "RuneReader", "RuneScanner", "StringWriter",
			"PipeReader", "PipeWriter", "FS", "ReadDirFS", "ReadFileFS", "StatFS", "GlobFS", "SubFS",
		},
	}

	return map[string]nondetSource{
		"time":         {does: "reads the wall clock", fix: fixClock, only: clock},
		"math/rand":    {does: "draws from the global random source", fix: fixRandom, except: seeded},
		"math/rand/v2": {does: "draws from the global random source", fix: fixRandom, except: seeded},
		"crypto/rand":  {does: "draws crypto randomness", fix: fixRandom},
		// Every maphash seed is random: MakeSeed makes one, and a Hash given none picks one on first
		// use. What leaves the package is a hash or a seed; writing into a Hash only feeds it.
		"hash/maphash": {
			does: "hashes with a seed that is random in every process", fix: fixSeed,
			only:      []string{"MakeSeed", "Bytes", "String", "Comparable"},
			receivers: []string{"Hash"},
			methods:   []string{"Sum", "Sum64", "Seed"},
			named: map[string]string{
				"MakeSeed": "makes a seed that is random in every process",
				"Seed":     "returns a seed that is random in every process",
			},
		},
		"runtime":       {does: "reads scheduler or machine state", fix: fixRuntime, only: scheduler},
		"fmt":           {does: "does I/O on the standard streams", fix: fixIO, only: stdio},
		"os":            system,
		"os/exec":       system,
		"os/signal":     system,
		"os/user":       system,
		"syscall":       system,
		"io":            stream,
		"io/fs":         stream,
		"io/ioutil":     stream,
		"net":           network,
		"net/http":      network,
		"net/rpc":       network,
		"net/smtp":      network,
		"net/textproto": network,
	}
}

// newNondetAnalyzer reports sources of nondeterminism in simulation code: the wall clock, global
// and crypto randomness, random hash seeds, goroutines, channel operations and select, I/O,
// environment reads, scheduler and machine state, addresses turned into integers, and cgo.
//
// Every reference counts, not only calls: a function value is called later, out of sight. Types
// and constants of the listed packages are not reported, so a [time.Duration] or an [os.FileMode] is
// fine.
func newNondetAnalyzer(allow *analysis.Analyzer) *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: RuleNondet,
		Doc: "report nondeterminism sources: wall clock, global or crypto randomness, random hash seeds, " +
			"goroutines, channels and select, I/O and environment reads, scheduler state, addresses, cgo",
		Requires: []*analysis.Analyzer{allow},
		Run: func(pass *analysis.Pass) (any, error) {
			return runNondet(pass, allow)
		},
	}
}

func runNondet(pass *analysis.Pass, allow *analysis.Analyzer) (any, error) {
	rep := newReporter(pass, allow, RuleNondet)
	sources := nondetSources

	for _, file := range sourceFiles(pass) {
		reportCgo(rep, file)

		inMemory := hashWrites(pass.TypesInfo, file)

		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.Ident:
				if !inMemory[node] {
					reportNondetUse(pass.TypesInfo, rep, sources, node)
				}
			case *ast.GoStmt:
				rep.report(nodeRange{pos: node.Go, end: node.Go + token.Pos(len("go"))},
					"go statement: goroutines run in an order the scheduler picks", fixSerial)
			case *ast.SelectStmt:
				rep.report(nodeRange{pos: node.Select, end: node.Select + token.Pos(len("select"))},
					"select picks among ready channels at random", fixSerial)
			case *ast.SendStmt:
				rep.report(nodeRange{pos: node.Arrow, end: node.Arrow + token.Pos(len("<-"))},
					"channel send: its timing depends on another goroutine", fixSerial)
			case *ast.UnaryExpr:
				if node.Op == token.ARROW {
					rep.report(node, "channel receive: what arrives depends on another goroutine", fixSerial)
				}
			case *ast.RangeStmt:
				if isChan(pass.TypesInfo.TypeOf(node.X)) {
					rep.report(nodeRange{pos: node.For, end: node.X.End()},
						"range over a channel: what arrives depends on another goroutine", fixSerial)
				}
			case *ast.CallExpr:
				reportNondetCall(pass.TypesInfo, rep, node)
			}

			return true
		})
	}

	return nil, nil //nolint:nilnil // an analyzer without a result returns (nil, nil) by contract
}

// reportCgo reports an import of "C", including raw-string imports such as `C`.
func reportCgo(rep *reporter, file *ast.File) {
	for _, imp := range cgoImports(file) {
		rep.report(imp, msgCgo, fixCgo)
	}
}

// cgoImports returns every import spec in file whose unquoted path is "C".
func cgoImports(file *ast.File) []*ast.ImportSpec {
	var found []*ast.ImportSpec

	for _, imp := range file.Imports {
		if path, err := strconv.Unquote(imp.Path.Value); err == nil && path == "C" {
			found = append(found, imp)
		}
	}

	return found
}

// hashWrites returns the selectors in file that call an io method on a hash: a [hash.Hash] is an
// [io.Writer], but writing to it stays in memory.
func hashWrites(info *types.Info, file *ast.File) map[*ast.Ident]bool {
	writes := map[*ast.Ident]bool{}

	ast.Inspect(file, func(n ast.Node) bool {
		if expr, ok := n.(*ast.SelectorExpr); ok {
			if sel := info.Selections[expr]; sel != nil && isHash(sel.Recv()) {
				if path, _ := methodReceiver(sel.Obj()); path == "io" {
					writes[expr.Sel] = true
				}
			}
		}

		return true
	})

	return writes
}

// reportNondetUse reports an identifier that names a nondeterministic function or variable.
func reportNondetUse(info *types.Info, rep *reporter, sources map[string]nondetSource, id *ast.Ident) {
	obj := info.Uses[id]

	if path, receiver := methodReceiver(obj); path != "" {
		if src, ok := sources[path]; ok && src.coversMethod(receiver, obj.Name()) {
			rep.report(id, pathBase(path)+"."+receiver+"."+obj.Name()+" "+src.what(obj.Name()), src.fix)
		}

		return
	}

	path, name, ok := packageLevel(obj)
	if !ok {
		return
	}

	src, ok := sources[path]
	if !ok || (src.only != nil && !slices.Contains(src.only, name)) {
		return
	}

	if _, isVar := obj.(*types.Var); slices.Contains(src.except, name) || (isVar && src.funcsOnly) {
		return
	}

	rep.report(id, pathBase(path)+"."+name+" "+src.what(name), src.fix)
}

// coversMethod reports whether the method name of the package's type receiver is a source.
func (src nondetSource) coversMethod(receiver, name string) bool {
	return slices.Contains(src.receivers, receiver) && (src.methods == nil || slices.Contains(src.methods, name))
}

// what says what using name does.
func (src nondetSource) what(name string) string {
	if does, ok := src.named[name]; ok {
		return does
	}

	return src.does
}

// reportNondetCall reports channel builtins and the conversion of an address to an integer.
func reportNondetCall(info *types.Info, rep *reporter, call *ast.CallExpr) {
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if builtin, isBuiltin := info.Uses[id].(*types.Builtin); isBuiltin && len(call.Args) > 0 {
			switch {
			case builtin.Name() == "make" && isChan(info.TypeOf(call.Args[0])):
				rep.report(call, "make of a channel: channels carry values between goroutines", fixSerial)
			case builtin.Name() == "close" && isChan(info.TypeOf(call.Args[0])):
				rep.report(call, "close of a channel: channels carry values between goroutines", fixSerial)
			}

			return
		}
	}

	// uintptr(unsafe.Pointer(p)): the address of an object.
	if target, ok := info.Types[call.Fun]; ok && target.IsType() && len(call.Args) == 1 {
		to, isBasic := target.Type.Underlying().(*types.Basic)
		from, fromBasic := info.TypeOf(call.Args[0]).Underlying().(*types.Basic)

		if isBasic && fromBasic && to.Kind() == types.Uintptr && from.Kind() == types.UnsafePointer {
			rep.report(call, "conversion of a pointer to an integer exposes an address", fixAddress)
		}
	}
}

// isHash reports whether t, or the type t points to, is declared in package hash or below it,
// such as the [hash.Hash64] hash/fnv returns.
func isHash(t types.Type) bool {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}

	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}

	path := named.Obj().Pkg().Path()

	return path == "hash" || strings.HasPrefix(path, "hash/")
}

func isChan(t types.Type) bool {
	if t == nil {
		return false
	}

	_, ok := t.Underlying().(*types.Chan)

	return ok
}

// pathBase returns the name code uses for the package at an import path: the last element, or
// the one before a version suffix such as /v2.
func pathBase(path string) string {
	if cut, ok := strings.CutSuffix(path, "/v2"); ok {
		path = cut
	}

	return path[strings.LastIndex(path, "/")+1:]
}
