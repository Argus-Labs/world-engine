// Package golden writes and checks the golden frame corpus that every Cardinal client is tested
// against: sequences of real session messages, and for each one what a client that follows
// pkg/next/cardinal/wire/FRAME.md must hold after it.
//
// # The corpus
//
// A scenario is one text file under corpus/. A line starting with # is a comment. The first
// other line is "schema <name>", naming the shard whose types the frames carry. After it each
// step is a line saying what happens, followed by a line saying what the client must then hold.
// A test that meets a line it does not know must fail, not pass over it:
//
//	session            a new client takes over, holding nothing (a scenario starts with one)
//	connect <hex>      the client opens a stream; the hex is the ClientMessage (its hello) it sends
//	recv <hex>         the shard sends this ServerMessage
//	command <hex>      the client sends this ClientMessage (a command)
//	ask <hex>          the application asks for the command this ClientMessage would carry, and
//	                   the client sends nothing: its numbers have run too far ahead of its oldest
//	                   command without a reply
//	close              the stream ends
//	superseded         the shard ends the stream because a newer session of the same identity
//	                   replaced this one (the status "aborted")
//	abandon            the application gives up the commands that wait for a reply
//	send <hex>         after any of the above: the client sends this ClientMessage by itself
//	                   because of the step, one line per message, in order (a command it sends
//	                   again). A step with no such line makes the client send nothing by itself
//	want <json>        the client's observable state, as canonical JSON
//	want-sha256 <hex>  the SHA-256 of that JSON, when it is too long to be worth holding
//
// The messages are built from the frame proto and the real codecs of package wire, some of them
// by hand in the ways FRAME.md allows and a stock encoder never produces: sections out of order,
// columns split or unpacked, fields nobody knows.
//
// # What a client must hold
//
// The "want" object has these members, in this order:
//
//	status       idle, connecting, syncing, live, disconnected, superseded, refused, faulted or
//	             closed
//	streamEpoch  the stream epoch of the last accepted hello
//	tickRate     its tick rate
//	helloStatus  the status of the last ServerHello, as a number
//	pending      the sequence numbers of the commands still waiting for a reply, ascending
//	trace        what the message made happen, in order (see [Client])
//	state        ready, tick, the tables that have rows and every singleton
//
// A faulted client has status and pending only: once a message turned out to be malformed, what
// it left behind is not defined.
//
// # Canonical JSON
//
// The text is exact, so that two languages can compare it byte for byte. There is no white
// space. An object's members are in the order of the schema: fields by field number, tables and
// singletons by type ID, rows by entity. A 32-bit integer is a number; a 64-bit integer, an
// entity and a fixed-point number (its raw integer) are decimal strings. A float is the string
// "f32:" or "f64:" followed by its bits in hex. Bytes are lower-case hex. A string escapes the
// quote, the backslash and the characters below U+0020, and nothing else.
//
// # Updating
//
// The tests fail when a file under corpus/ is not what the scenarios produce. Rewrite the corpus
// with:
//
//	go test ./clients/golden -run TestCorpus -update
package golden
