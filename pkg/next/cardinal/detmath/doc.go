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
//   - Only exact IEEE 754 operations are used: + - * /, [math.Sqrt], integer arithmetic and
//     bit manipulation. Each is correctly rounded, so each has one possible result.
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
// Every function is the standard library's own algorithm with the fusion taken out, so it is as
// accurate as package math. Each function's comment states its bounds, and the tests check them
// on all three targets against exact references computed with math/big:
//
//	Sin Cos   1 ulp for |x| below 2^29, except next to a zero, where the argument reduction
//	          adds up to |x| × 5e-31; 3e-16 absolute from 2^29 on
//	Tan       2 ulp for |x| below 2^29, except next to a zero or a pole; from 2^29 on, the
//	          tangent of an angle that is off by up to 3e-16
//	Atan      1 ulp
//	Atan2     1 ulp
//	Hypot     2 ulp
//	Exp       1 ulp
//	Log       1 ulp
//	PowInt    |n| ulp for |n| up to 70
//
// # Replacing package math
//
// Sin, Cos, Sincos, Tan, Atan, Atan2 and PowInt are ports of functions that package math
// implements in Go on amd64 and on arm64. On amd64 built without GOAMD64=v3 the compiler has no
// fused instruction to emit, so there math runs the same operations these functions run, and
// they return the bits math returns: replacing [math.Sin] with [Sin] changes no result on that
// target. The tests require it over more than 260,000 arguments of each trigonometric function
// and 60,000 of PowInt. The one exception is a NaN result, which here is always [NaN].
//
// On amd64 at GOAMD64=v3 and on arm64 the compiler fuses multiply-adds in the standard library's
// own code, so there math returns other bits than it does on plain amd64. With Go 1.27 the
// tests measure a difference in up to 2.4% of the results of a function: 1 or 2 ulp, and on
// arm64, for Sin, Cos and Tan next to a zero, hundreds of ulp, because the fused argument
// reduction rounds differently. The functions here return the plain amd64 bits everywhere.
//
// Hypot, Exp and Log replace functions that package math implements in assembly on amd64 or on
// arm64, so they are close to it, not equal:
//
//	Hypot    equal to math.Hypot on amd64; within 2 ulp of it on arm64
//	Log      equal to math.Log on amd64 for normal arguments; within 1 ulp of it on arm64
//	Exp      within 2 ulp of math.Exp
//
// They are also right at two edges where math is not on amd64: [math.Exp] overflows for x above
// 709.44 instead of 709.78, and [math.Log] is wrong for subnormal arguments.
//
// # Conversions
//
// Go leaves the result of converting an out-of-range float to an integer up to the
// implementation, and amd64 and arm64 disagree: int64(NaN) is the minimum int64 on one and 0 on
// the other. [ToInt64], [ToInt32], [ToUint64] and [ToUint32] saturate and map NaN to 0 on every
// target.
package detmath
