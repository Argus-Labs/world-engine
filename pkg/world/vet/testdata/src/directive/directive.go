// Package directive is the fixture of the directive analyzer.
package directive

import "time"

func wellFormed() time.Time {
	a := time.Now() //world:allow nondet profiling only; the value never reaches state

	//world:allow nondet,maprange profiling only; the value never reaches state
	b := time.Now()

	c := time.Now() //world:allow nondet // a reason may follow a second pair of slashes

	_, _ = a, c

	return b
}

// The expectations for a missing reason sit on the line above ("want +1"): anything written
// after the directive would be its reason.
func malformed() time.Time {
	// want +1 `world:allow gives no reason: say why nondet is safe here`
	a := time.Now() //world:allow nondet

	// want +1 `world:allow names no rule: write //world:allow <rule> <reason>`
	//world:allow
	b := time.Now()

	// want +1 `world:allow gives no reason: say why maprange, nondet is safe here`
	c := time.Now() //world:allow maprange,nondet //

	d := time.Now() //world:allow clock it is fine // want `world:allow names unknown rule "clock": the rules are mathcall, floatconv, maprange, nondet, sysstate`

	e := time.Now() //world:allow fma the product is exact // want `world:allow names unknown rule "fma"`

	f := time.Now() //world:allow nondet,everything trust me // want `world:allow names unknown rule "everything"`

	_, _, _, _, _ = a, b, c, d, e

	return f
}

// Other comments that merely look similar are not directives.
func notDirectives() {
	// world:allow nondet a spaced comment is prose, as with every Go directive
	//world:allowance is a different word
	//nolint:something is someone else's directive
}
