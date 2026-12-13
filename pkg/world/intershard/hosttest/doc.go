// Package hosttest holds the tests that run the inter-shard link in the real thing: two host
// processes, each with a file journal and an intershard.Link in server.Options.Links, one embedded NATS
// server with JetStream, and SIGKILL.
//
// Package intershard's own tests play the host themselves and model a crash inside one process. The
// tests here start the test binary again as a shard (server.Main, as a game's main calls it), as
// the broker, or as a replay of a journal, and kill those processes.
//
// # The fixture
//
// The game is mail between two shards, "test.east" and "test.west". Each posts numbered messages
// to the other and keeps, in its state, an order-sensitive tally of what it posted and of what it
// applied. A tick that a crash takes back takes its entries back too, so the two tallies of one
// direction agree exactly when every message of a surviving tick was applied once, in order.
// Both manifests include intershard.Module and session.Module, and the wire lock is built in code from
// the schema of all of them.
//
// A shard process has two links. The first is the intershard.Link inside a wrapper that checks every
// call the host makes against the link's contract and can kill the process at a named point. The
// second, the probe, admits a signal of its own in every tick through one reused value, carries
// the test's orders to the game as signals, and reports the shard's state after every tick on
// file descriptor 3.
//
// # Kill points
//
// A process is killed by its parent at a time the seed picks, or by itself, with SIGKILL, at a
// point the parent armed. The points are named after the windows of intershard/DESIGN.md:
//
//	posted            W1  a tick that posted has committed; the host has not reported durability
//	posted-durable    W1  the posting tick is durable; the link has not been told, so nothing is published
//	lost-posted       W1  the journal's storage has hung, and forty ticks after that have posted
//	published         W2  the broker has accepted a message; its OutboxAck has not been admitted
//	acked             W2  the tick with an OutboxAck has committed; the host has not reported durability
//	applied           W3  a tick that took inbound messages has committed; not reported durable
//	lost-applied      W3  the storage has hung, and forty ticks after that have taken inbound messages
//	applied-durable   W4  the applying tick is durable; the link has not been told, so no broker ack
//	recovered             the link has just recovered, at the start of a process
//
// A process that follows a kill draws a new salt, and what a shard posts depends on it: a tick
// that the kill took back and the new process runs again posts something else under the same
// message IDs. So a message of a lost tick that had left the shard, or an acknowledgement of a
// message a lost tick had applied, shows at the end of the scenario, when the two shards' tallies
// are compared.
//
// # Running
//
// The package's tests start processes and so run under a memory cap:
//
//	systemd-run --user --scope -q -p MemoryMax=4G -p MemorySwapMax=0 -- \
//	    go test -timeout 15m ./pkg/world/intershard/hosttest/
//
// ISC_HOSTTEST_SEED sets the seed of the kill matrix, ISC_HOSTTEST_KILLS how many rounds of kills
// each of its halves runs, ISC_HOSTTEST_TICKS how many ticks the steady exchange lasts, and
// ISC_HOSTTEST_WAIT how long a test waits for anything, three minutes unless set. Nothing binds a
// fixed port: every shard listens on 127.0.0.1:0 and the broker on a port the system picks.
// BenchmarkLinkCost measures what the link adds to a host's tick.
package hosttest
