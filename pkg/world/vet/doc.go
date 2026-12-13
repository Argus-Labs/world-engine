// Package vet checks the determinism rules of simulation code: the rules that make
// state(N) = F(state(N-1), input(N), config) hold on every machine that runs the same build, and
// in every replay.
//
// # What it checks
//
// Enforcement is a fixed set of named checks, all of which read source:
//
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
// A journal only has to replay on the architecture that recorded it, so nothing that differs only
// between architectures is checked: math functions, float-to-integer conversions and fused
// multiply-adds all give the same bits on every run of one build.
//
// # What counts as system code
//
// The rules apply to every function, method, function literal and package-level initializer in
// the non-test Go files of the packages named on the command line. Nothing is inferred from the
// call graph: a package is checked when it is named, so name every package the simulation is
// built from (a pattern such as ./shards/gameplay/... does it), and leave out the packages that
// wire the shard to the host. Test files are never analyzed: tests read the clock and start
// goroutines for good reasons.
//
// Build constraints choose a package's files, so the source rules check the files of every target
// build ([DefaultTargets]: linux/arm64 and linux/amd64), and of the environment's own
// build when no target has its GOOS and GOARCH: a file for one architecture is checked wherever
// vet runs, and a file that imports "C" is seen by the build that keeps cgo on. The report lists
// the builds it checked.
//
// # The escape hatch
//
// A comment allows one or more rules where a finding is known to be harmless, and must say why:
//
//	//world:allow <rule>[,<rule>...] <reason>
//
// It covers different amounts of code depending on where it stands:
//
//   - at the end of a line: that line;
//   - on a line of its own: the next line of code;
//   - in the doc comment of a function: the whole function;
//   - above the package clause: the whole file.
//
// A comment that names no rule, an unknown rule, or no reason allows nothing and is itself
// reported. The assembly rule has no escape hatch: nothing here can vouch for what an assembly
// file computes.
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
// that scope. The files of intershard whose link runs on its own goroutines, outside the tick, allow
// nondet with a directive above their package clause; the rest of intershard is gated like the core.
package vet
