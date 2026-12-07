// Package fullstack holds the tests of the Rampage example as one process a game would ship: the
// shard binary of the directory beside this one, started as a second process on a loopback port
// the system picks, with a file journal in a temporary directory, and clients that play it over
// the real transport.
//
// The tests build the binary themselves. They never start a shard on its default port, and every
// process they start is killed with the test that started it, however the test ends.
//
//   - TestFullStack: sixteen clients play for at least two thousand ticks, with reconnects and
//     supersedes. The journal is then replayed in this process, and every client's mirror must
//     have held, at every sampled tick and at the end, what its identity may see of the replayed
//     state. Every command has exactly one reply.
//   - TestKillAndRestart: the shard is killed again and again in the middle of that, each time at
//     a chosen point of its work, and started again on the same directory. The clients keep
//     their sequence spaces and send every unanswered command again after every restart: no
//     command may run twice, and no durable command (Cast) may have been answered from a tick
//     the kill took back. The acknowledgements of other commands that a kill took back are
//     counted. Its shard is the test binary itself, which is how a kill can be aimed.
//     FULLSTACK_KILLS makes it a soak: two hundred kills take five minutes.
//   - TestCommandLatency: a measurement, run on request, of how long a command waits for its
//     reply, for a durable command and for one that is not.
//   - TestAnAbortTheKillCutOff: the one state such a kill can leave that a replay does not take,
//     made on purpose and in this process: a last tick that aborted, with no marker to say so.
//   - TestReplayMatrix: one journal replayed by the binary that wrote it, by a build for another
//     amd64 level and by an arm64 build under qemu.
//   - TestRecordedSession: the server messages of one real session, as a corpus file the C#
//     client's tests decode.
//   - BenchmarkTierS: the time budget of a tick boundary at 20 Hz.
//
// See the README of the example for how to run them.
package fullstack
