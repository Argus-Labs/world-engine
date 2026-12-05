// Package directive is the fixture of the directive analyzer.
package directive

import "time"

func wellFormed() time.Time {
	a := time.Now() //cardinal:allow nondet profiling only; the value never reaches state

	//cardinal:allow nondet,maprange profiling only; the value never reaches state
	b := time.Now()

	c := time.Now() //cardinal:allow nondet // a reason may follow a second pair of slashes

	_, _ = a, c

	return b
}

// The expectations for a missing reason sit on the line above ("want +1"): anything written
// after the directive would be its reason.
func malformed() time.Time {
	// want +1 `cardinal:allow gives no reason: say why nondet is safe here`
	a := time.Now() //cardinal:allow nondet

	// want +1 `cardinal:allow names no rule: write //cardinal:allow <rule> <reason>`
	//cardinal:allow
	b := time.Now()

	// want +1 `cardinal:allow gives no reason: say why maprange, nondet is safe here`
	c := time.Now() //cardinal:allow maprange,nondet //

	d := time.Now() //cardinal:allow clock it is fine // want `cardinal:allow names unknown rule "clock": the rules are mathcall, floatconv, maprange, nondet, sysstate`

	e := time.Now() //cardinal:allow fma the product is exact // want `cardinal:allow names unknown rule "fma"`

	f := time.Now() //cardinal:allow nondet,everything trust me // want `cardinal:allow names unknown rule "everything"`

	_, _, _, _, _ = a, b, c, d, e

	return f
}

// Other comments that merely look similar are not directives.
func notDirectives() {
	// cardinal:allow nondet a spaced comment is prose, as with every Go directive
	//cardinal:allowance is a different word
	//nolint:something is someone else's directive
}
