// Package vet checks the determinism rules of simulation code: the rules that make
// state(N) = F(state(N-1), input(N), config) hold on every machine and in every replay.
//
// # What it checks
//
// Enforcement is a fixed set of named checks. One reads compiled code and the rest read source:
//
//   - fma: [ScanFMA] compiles the packages for arm64 and for amd64 at GOAMD64=v3 and reports
//     every fused multiply-add instruction. A fused a*b+c rounds once where the plain operations
//     round twice, so it gives other bits than a target without the instruction, and the two
//     fusing targets do not even fuse the same products. Only the compiler knows what it fused:
//     a product fuses through a local, a field, or a function inlined into its caller.
//   - mathcall: references to math functions outside the exact set. The rest are either
//     assembly that differs per architecture or Go code the compiler fuses.
//   - floatconv: float-to-integer conversions, whose result for NaN and out-of-range values is
//     left to the implementation and differs between amd64 and arm64.
//   - maprange: iteration in map order, unless the keys are provably sorted first.
//   - nondet: the wall clock, global and crypto randomness, random hash seeds (hash/maphash),
//     goroutines, channels and select, I/O, environment reads, scheduler state, addresses and
//     cgo.
//   - sysstate: writes to non-handle fields of a system from its own methods, plain fields kept
//     beside handles included; such fields are immutable configuration. The framework and its
//     handle types are recognised by import path, so a game package may share the framework's
//     name.
//   - assembly: hand-written assembly files, which no check can see into.
//   - directive: malformed escape hatch comments.
//
// The three ways float results diverge that the scan cannot see (per-architecture math
// functions, out-of-range conversions, and the bits of a NaN the hardware generates) are covered
// by mathcall, by floatconv and by package detmath.
//
// # What counts as system code
//
// The rules apply to every function, method, function literal and package-level initializer in
// the non-test Go files of the packages named on the command line. Nothing is inferred from the
// call graph: a package is checked when it is named, so name every package the simulation is
// built from (a pattern such as ./shards/gameplay/... does it), and leave out the packages that
// wire the shard to the host. Test files are never analyzed: tests read the clock and start
// goroutines for good reasons. The assembly scan covers a test binary only when asked to,
// because golden values computed by test code diverge like any other.
//
// Build constraints choose a package's files, so the source rules check the files of every build
// the scan targets (linux/arm64, and linux/amd64 at GOAMD64=v3), and of the environment's own
// build when no target has its GOOS and GOARCH: a file for one architecture is checked wherever
// vet runs, and a file that imports "C" is seen by the build that keeps cgo on. The report lists
// the builds it checked.
//
// # The escape hatch
//
// A comment allows one or more rules where a finding is known to be harmless, and must say why:
//
//	//cardinal:allow <rule>[,<rule>...] <reason>
//
// It covers different amounts of code depending on where it stands:
//
//   - at the end of a line: that line;
//   - on a line of its own: the next line of code;
//   - in the doc comment of a function: the whole function;
//   - above the package clause: the whole file.
//
// A comment that names no rule, an unknown rule, or no reason allows nothing and is itself
// reported. The fma and assembly rules have no escape hatch: rounding a product costs no
// instruction, and nothing here can vouch for what an assembly file computes.
//
// # What a clean run means
//
// A clean run means that none of the checks above found anything in the packages it was given,
// and nothing more. It does not prove that the simulation replays: the checks cannot see a
// package that was not named, a mutable package variable, or a write hidden behind a method call
// or an alias. Replay is a separate requirement. A game that relies on it needs replay tests that
// run the same inputs twice and compare digests, on every architecture it deploys to.
//
// # Report and enforce
//
// [Run] returns structured findings and [Result.WriteReport] renders them, starting with the
// checks that ran. By default a run only reports. With [Options.Enforce] the findings fail it:
// that is the mode for a game that gates its builds on the checks.
//
// Framework code has no choice: the tests of this package run every check over every framework
// package a simulation is built from, fail on any finding but a map range in the core, and log
// that scope. The files of isc whose link runs on its own goroutines, outside the tick, allow
// nondet with a directive above their package clause; the rest of isc is gated like the core.
package vet
