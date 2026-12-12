//go:build !race

package fullstack_test

// raceEnabled says that the tests were built with the race detector, and so build the shard they
// serve with it too.
const raceEnabled = false
