// Package parity is the parity oracle of the Rampage combat port in the parent package. Its tests
// replay traces recorded from real Rampage runs through the port, one port tick for every Rampage
// tick, and compare what the port wrote and emitted with what Rampage's own combat systems did.
//
// BOUNDARY.md says what crosses the combat boundary and how each Rampage type maps to a port type.
// DIVERGENCES.md lists what the oracle found. testdata/recorder holds the recorder that made the
// traces under testdata, with the commands that run it.
package parity
