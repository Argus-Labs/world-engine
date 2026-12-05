// Package detmath holds the float64 functions a deterministic simulation may call: every one
// returns the same bits on amd64, on amd64 built with GOAMD64=v3, and on arm64.
//
// The standard math package does not promise that. Its transcendental functions are either
// written in Go, where the compiler fuses a multiply and an add into one instruction on the
// targets that have one, or in per-architecture assembly, and [math.Exp] on amd64 even picks its
// code path from the CPU it runs on. Results differ in the last few bits between machines, and a
// simulation that feeds them back into itself diverges.
//
// # How the functions stay identical
//
// Three rules, enforced by the tests of package vet and by the golden tables under testdata:
//
//   - Only exact IEEE 754 operations are used: + - * /, [math.Sqrt], [math.Remainder] and bit
//     manipulation. Each is correctly rounded, so each has one possible result.
//   - No product reaches an add or a subtract unrounded. The compiler may fuse x*y + z into a
//     single instruction with one rounding instead of two, and only an explicit float64(x*y)
//     forbids that. Functions also round the operands they receive and the products they return,
//     because a function inlined into its caller meets the caller's arithmetic.
//   - No NaN comes out of arithmetic. A NaN the hardware generates has a different sign bit on
//     amd64 and arm64, so every function tests for NaN and for the inputs that would generate
//     one, and returns the single value [NaN] instead.
//
// # Accuracy
//
// Each function's comment states how far it may be from the standard library, and the tests
// check it, on all three targets, against package math and against exact references:
//
//	Hypot    2 ulp from math.Hypot (equal on amd64); 2 ulp from the correctly rounded value
//	Exp      2 ulp from math.Exp; 1 ulp from the correctly rounded value
//	Log      1 ulp from math.Log (equal on amd64); 1 ulp from the correctly rounded value
//	PowInt   equal to math.Pow(x, float64(n))
//	Sin Cos  0.0017 absolute from math.Sin and math.Cos, for |x| up to 1e8
//	Atan2    0.00004 radians from math.Atan2
//
// Exp, Log, Hypot and PowInt are the standard library's own algorithms with the fusion taken
// out, so they are as accurate as package math. They are also right at two edges where math is
// not on amd64: [math.Exp] overflows for x above 709.44 instead of 709.78, and [math.Log] is wrong
// for subnormal arguments.
//
// Sin, Cos and Atan2 are the approximations of Box2D v3, the same ones the physics engine uses,
// so an angle turned into a direction here matches the rotation physics computes for it. They are
// fast and coarse, about three significant digits: good for directions and steering, wrong for
// anything that needs the last digits of a sine.
//
// # Conversions
//
// Go leaves the result of converting an out-of-range float to an integer up to the
// implementation, and amd64 and arm64 disagree: int64(NaN) is the minimum int64 on one and 0 on
// the other. [ToInt64], [ToInt32], [ToUint64] and [ToUint32] saturate and map NaN to 0 on every
// target.
package detmath
