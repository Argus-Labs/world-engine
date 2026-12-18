package world_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

// Identities the command, event and outbox tests send as.
const (
	ioAlice    world.Identity = "p:alice"
	ioBob      world.Identity = "p:bob"
	ioCarol    world.Identity = "p:carol"
	ioBanned   world.Identity = "p:banned"
	ioShard    world.Identity = "s:bank.s1"
	ioStranger world.Identity = "stranger"
)

type ioMove struct{ X int }

type ioChat struct{ Text string }

type ioOrder struct{ N int }

type ioAdmin struct{ N int }

type ioRelay struct{ N int }

type ioStray struct{ N int }

// ioGame is a test game whose Update is a func field, set per test.
type ioGame struct {
	update func(ctx *world.Context)
}

func (g *ioGame) Update(ctx *world.Context) {
	if g.update != nil {
		g.update(ctx)
	}
}

// ioTryNew builds a world whose factory calls build and returns an ioGame.
func ioTryNew(build func(reg *world.Registry), opts ...world.Options) (*world.World, *ioGame, error) {
	g := &ioGame{}

	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *ioGame {
		if build != nil {
			build(reg)
		}

		return g
	}), opts...)

	return w, g, err
}

// ioNew is ioTryNew that fails the test on error.
func ioNew(t *testing.T, build func(reg *world.Registry), opts ...world.Options) (*world.World, *ioGame) {
	t.Helper()

	w, g, err := ioTryNew(build, opts...)
	if err != nil {
		t.Fatalf("world.New: %v", err)
	}

	return w, g
}

// ioTick runs one tick and fails the test on error.
func ioTick(t *testing.T, w *world.World, inputs ...world.InputItem) world.TickResult {
	t.Helper()

	res, err := w.Tick(inputs...)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}

	return res
}

// ioDo runs fn through World.Do and fails the test on error.
func ioDo(t *testing.T, w *world.World, fn func(ctx *world.Context)) {
	t.Helper()

	if err := w.Do(fn); err != nil {
		t.Fatalf("Do: %v", err)
	}
}

// ioIn builds an input item.
func ioIn(sender world.Identity, body any) world.InputItem {
	return world.InputItem{Sender: sender, Body: body}
}

// ioCodes returns the reply codes of a tick, in input order.
func ioCodes(res world.TickResult) []world.ReplyCode {
	codes := make([]world.ReplyCode, len(res.Replies))
	for i, r := range res.Replies {
		codes[i] = r.Code
	}

	return codes
}

// ioWantCodes fails the test unless the tick replied with want.
func ioWantCodes(t *testing.T, res world.TickResult, want ...world.ReplyCode) {
	t.Helper()

	if got := ioCodes(res); !slices.Equal(got, want) {
		t.Fatalf("reply codes = %v, want %v", got, want)
	}
}

// ioLogHandler is a [slog.Handler] that keeps every record.
type ioLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *ioLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *ioLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.records = append(h.records, r.Clone())

	return nil
}

func (h *ioLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *ioLogHandler) WithGroup(string) slog.Handler { return h }

func (h *ioLogHandler) all() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.records)
}

// ioAttrs returns a record's attributes by key.
func ioAttrs(r slog.Record) map[string]slog.Value {
	attrs := make(map[string]slog.Value)

	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value
		return true
	})

	return attrs
}

func TestCommandAllMarksVisitedAndSkipsDecided(t *testing.T) {
	t.Parallel()

	var move world.Command[ioMove]

	w, g := ioNew(t, func(reg *world.Registry) {
		move = world.NewCommand[ioMove](reg, "io.Move")
		world.NewCommand[ioChat](reg, "io.Chat")
	})

	var second []int

	g.update = func(ctx *world.Context) {
		for cmd := range move.All(ctx) {
			switch cmd.Body.X {
			case 1:
				cmd.Reject("no")
			case 2:
				cmd.Fail(errors.New("broken"))
			}
		}

		for cmd := range move.All(ctx) {
			second = append(second, cmd.Body.X)
		}
	}

	res := ioTick(t, w,
		world.InputItem{Sender: ioAlice, Seq: 10, Body: ioMove{X: 1}},
		world.InputItem{Sender: ioBob, Seq: 11, Body: ioMove{X: 2}},
		world.InputItem{Sender: ioAlice, Seq: 12, Body: ioMove{X: 3}},
		world.InputItem{Sender: ioBob, Seq: 13, Body: ioChat{Text: "hi"}},
	)

	ioWantCodes(t, res, world.CodeRejected, world.CodeInternal, world.CodeOK, world.CodeUnhandled)

	if !slices.Equal(second, []int{3}) {
		t.Errorf("second reader saw %v, want [3]", second)
	}

	for i, r := range res.Replies {
		if r.Seq != uint64(10+i) {
			t.Errorf("reply %d: Seq = %d, want %d", i, r.Seq, 10+i)
		}
	}

	if r := res.Replies[0]; r.Message != "no" || !world.IsRejection(r.Err) || r.Sender != ioAlice || r.OK() {
		t.Errorf("rejected reply = %+v", r)
	}

	if r := res.Replies[2]; r.Err != nil || r.Message != "" || !r.OK() {
		t.Errorf("accepted reply = %+v", r)
	}

	if r := res.Replies[3]; !errors.Is(r.Err, world.ErrUnhandled) || r.Sender != ioBob {
		t.Errorf("unhandled reply = %+v", r)
	}
}

func TestCommandAllMultipleReaders(t *testing.T) {
	t.Parallel()

	t.Run("every reader sees every undecided command", func(t *testing.T) {
		t.Parallel()

		var move world.Command[ioMove]

		w, g := ioNew(t, func(reg *world.Registry) { move = world.NewCommand[ioMove](reg, "io.Move") })

		var first, second []int

		g.update = func(ctx *world.Context) {
			for cmd := range move.All(ctx) {
				first = append(first, cmd.Body.X)
			}

			for cmd := range move.All(ctx) {
				second = append(second, cmd.Body.X)
			}
		}

		res := ioTick(t, w, ioIn(ioAlice, ioMove{X: 1}), ioIn(ioBob, ioMove{X: 2}), ioIn(ioCarol, ioMove{X: 3}))

		ioWantCodes(t, res, world.CodeOK, world.CodeOK, world.CodeOK)

		if want := []int{1, 2, 3}; !slices.Equal(first, want) || !slices.Equal(second, want) {
			t.Errorf("readers saw %v and %v, want %v each", first, second, want)
		}
	})

	t.Run("a loop that stops early leaves the rest unvisited", func(t *testing.T) {
		t.Parallel()

		var move world.Command[ioMove]

		w, g := ioNew(t, func(reg *world.Registry) { move = world.NewCommand[ioMove](reg, "io.Move") })

		g.update = func(ctx *world.Context) {
			for range move.All(ctx) {
				break
			}
		}

		res := ioTick(t, w, ioIn(ioAlice, ioMove{X: 1}), ioIn(ioBob, ioMove{X: 2}), ioIn(ioCarol, ioMove{X: 3}))

		ioWantCodes(t, res, world.CodeOK, world.CodeUnhandled, world.CodeUnhandled)
	})

	t.Run("commands do not carry over to the next tick", func(t *testing.T) {
		t.Parallel()

		var move world.Command[ioMove]

		w, g := ioNew(t, func(reg *world.Registry) { move = world.NewCommand[ioMove](reg, "io.Move") })

		var seen int

		g.update = func(ctx *world.Context) {
			for range move.All(ctx) {
				seen++
			}
		}

		ioTick(t, w, ioIn(ioAlice, ioMove{X: 1}))

		res := ioTick(t, w)
		if seen != 1 || len(res.Replies) != 0 {
			t.Errorf("seen = %d, replies = %v; want 1 and none", seen, res.Replies)
		}
	})
}

func TestForEachPlayerCommandSeesOnlyPlayerCommands(t *testing.T) {
	t.Parallel()

	w, g := ioNew(t, func(reg *world.Registry) {
		world.NewCommand[ioMove](reg, "io.Move")
		world.NewCommand[ioChat](reg, "io.Chat")
		world.NewCommand[ioOrder](reg, "io.Order", world.From(world.Players|world.Shards|world.Host))
		world.NewInput[ioAdmin](reg, "io.Admin", world.From(world.Players|world.Host))
	})

	var seen []string

	g.update = func(ctx *world.Context) {
		ctx.ForEachPlayerCommand(func(cmd world.RawCmd) {
			if cmd.Entry().Kind != world.KindCommand || cmd.Entry().Name != cmd.TypeName() {
				t.Errorf("entry of %s = %+v", cmd.TypeName(), cmd.Entry())
			}

			seen = append(seen, cmd.TypeName()+"/"+string(cmd.Sender))
		})
	}

	res := ioTick(t, w,
		ioIn(ioAlice, ioMove{X: 1}),
		ioIn(world.HostIdentity, ioAdmin{N: 1}),
		ioIn(ioBob, ioChat{Text: "hi"}),
		ioIn(world.HostIdentity, ioOrder{N: 1}),
		ioIn(ioShard, ioOrder{N: 2}),
		ioIn(ioAlice, ioAdmin{N: 2}),
		ioIn(ioCarol, ioOrder{N: 3}),
	)

	want := []string{"io.Move/p:alice", "io.Chat/p:bob", "io.Order/p:carol"}
	if !slices.Equal(seen, want) {
		t.Errorf("ForEachPlayerCommand saw %v, want %v", seen, want)
	}

	// Seeing a command is not handling it: no typed All visited any of them.
	ioWantCodes(t, res, world.CodeUnhandled, world.CodeOK, world.CodeUnhandled, world.CodeUnhandled,
		world.CodeUnhandled, world.CodeOK, world.CodeUnhandled)
}

func TestForEachPlayerCommandVerdictIsFinal(t *testing.T) {
	t.Parallel()

	var move world.Command[ioMove]

	w, g := ioNew(t, func(reg *world.Registry) { move = world.NewCommand[ioMove](reg, "io.Move") })

	var again, typed []world.Identity

	g.update = func(ctx *world.Context) {
		ctx.ForEachPlayerCommand(func(cmd world.RawCmd) {
			if cmd.Sender == ioBanned {
				cmd.Reject("banned")
				cmd.Fail(errors.New("ignored"))
			}
		})

		ctx.ForEachPlayerCommand(func(cmd world.RawCmd) { again = append(again, cmd.Sender) })

		for cmd := range move.All(ctx) {
			typed = append(typed, cmd.Sender)

			if cmd.Sender == ioAlice {
				cmd.Reject("first")
				cmd.Reject("second")
				cmd.Fail(errors.New("third"))
			}
		}
	}

	res := ioTick(t, w, ioIn(ioBanned, ioMove{X: 1}), ioIn(ioAlice, ioMove{X: 2}), ioIn(ioCarol, ioMove{X: 3}))

	ioWantCodes(t, res, world.CodeRejected, world.CodeRejected, world.CodeOK)

	if want := []world.Identity{ioAlice, ioCarol}; !slices.Equal(again, want) || !slices.Equal(typed, want) {
		t.Errorf("after the ban, ForEachPlayerCommand saw %v and All saw %v, want %v", again, typed, want)
	}

	if got := res.Replies[0].Message; got != "banned" {
		t.Errorf("banned reply message = %q, want %q", got, "banned")
	}

	if got := res.Replies[1].Message; got != "first" {
		t.Errorf("alice reply message = %q, want %q", got, "first")
	}
}

func TestCmdFailIsInternalAndLogged(t *testing.T) {
	t.Parallel()

	var move world.Command[ioMove]

	logs := &ioLogHandler{}
	w, g := ioNew(t, func(reg *world.Registry) {
		move = world.NewCommand[ioMove](reg, "io.Move")
		world.NewCommand[ioChat](reg, "io.Chat")
	}, world.Options{Log: logs})

	boom := errors.New("boom")
	raw := errors.New("raw boom")

	g.update = func(ctx *world.Context) {
		ctx.ForEachPlayerCommand(func(cmd world.RawCmd) {
			if cmd.TypeName() == "io.Chat" {
				cmd.Fail(raw)
			}
		})

		for cmd := range move.All(ctx) {
			cmd.Fail(boom)
			cmd.Reject("too late")
		}
	}

	res := ioTick(t, w, ioIn(ioAlice, ioMove{X: 1}), ioIn(ioBob, ioChat{Text: "hi"}))

	ioWantCodes(t, res, world.CodeInternal, world.CodeInternal)

	for i, wantErr := range []error{boom, raw} {
		r := res.Replies[i]
		if r.Message != "" || !errors.Is(r.Err, wantErr) || world.IsRejection(r.Err) {
			t.Errorf("reply %d = %+v, want CodeInternal with no message and Err %v", i, r, wantErr)
		}
	}

	type logged struct {
		command, sender string
		err             error
	}

	var got []logged

	for _, rec := range logs.all() {
		if rec.Message != "world: command failed" {
			continue
		}

		if rec.Level != slog.LevelError {
			t.Errorf("command failure logged at %v, want ERROR", rec.Level)
		}

		attrs := ioAttrs(rec)
		err, _ := attrs["error"].Any().(error)
		got = append(got, logged{command: attrs["command"].String(), sender: attrs["sender"].String(), err: err})
	}

	want := []logged{{"io.Chat", "p:bob", raw}, {"io.Move", "p:alice", boom}}
	if !slices.Equal(got, want) {
		t.Errorf("logged failures %+v, want %+v", got, want)
	}
}

func TestInputSendersAndReplies(t *testing.T) {
	t.Parallel()

	var (
		admin world.Input[ioAdmin]
		relay world.Input[ioRelay]
	)

	w, g := ioNew(t, func(reg *world.Registry) {
		admin = world.NewInput[ioAdmin](reg, "io.Admin")
		relay = world.NewInput[ioRelay](reg, "io.Relay", world.From(world.Host|world.Shards))
	})

	var (
		gotAdmin, gotRelay []world.In[int]
		playerCmds         int
	)

	g.update = func(ctx *world.Context) {
		ctx.ForEachPlayerCommand(func(world.RawCmd) { playerCmds++ })

		for in := range admin.All(ctx) {
			gotAdmin = append(gotAdmin, world.In[int]{Sender: in.Sender, Body: in.Body.N})
		}

		for in := range relay.All(ctx) {
			gotRelay = append(gotRelay, world.In[int]{Sender: in.Sender, Body: in.Body.N})
		}
	}

	res := ioTick(t, w,
		ioIn(world.HostIdentity, ioAdmin{N: 1}),
		ioIn(ioShard, ioAdmin{N: 2}),
		ioIn(ioAlice, ioAdmin{N: 3}),
		ioIn(world.HostIdentity, ioRelay{N: 4}),
		ioIn(ioShard, ioRelay{N: 5}),
		ioIn(ioAlice, ioRelay{N: 6}),
		ioIn(ioStranger, ioRelay{N: 7}),
		ioIn(world.HostIdentity, &ioAdmin{N: 8}),
	)

	ioWantCodes(t, res, world.CodeOK, world.CodeForbidden, world.CodeForbidden, world.CodeOK, world.CodeOK,
		world.CodeForbidden, world.CodeForbidden, world.CodeOK)

	for _, r := range res.Replies {
		if r.Code == world.CodeForbidden && !errors.Is(r.Err, world.ErrSenderNotAllowed) {
			t.Errorf("forbidden reply Err = %v, want ErrSenderNotAllowed", r.Err)
		}
	}

	wantAdmin := []world.In[int]{{Sender: world.HostIdentity, Body: 1}, {Sender: world.HostIdentity, Body: 8}}
	if !slices.Equal(gotAdmin, wantAdmin) {
		t.Errorf("admin inputs = %v, want %v", gotAdmin, wantAdmin)
	}

	wantRelay := []world.In[int]{{Sender: world.HostIdentity, Body: 4}, {Sender: ioShard, Body: 5}}
	if !slices.Equal(gotRelay, wantRelay) {
		t.Errorf("relay inputs = %v, want %v", gotRelay, wantRelay)
	}

	if playerCmds != 0 {
		t.Errorf("ForEachPlayerCommand saw %d inputs, want none", playerCmds)
	}
}

func TestInputNeverUnhandled(t *testing.T) {
	t.Parallel()

	w, _ := ioNew(t, func(reg *world.Registry) { world.NewInput[ioAdmin](reg, "io.Admin") })

	res := ioTick(t, w, ioIn(world.HostIdentity, ioAdmin{N: 1}), ioIn(world.HostIdentity, ioAdmin{N: 2}))

	ioWantCodes(t, res, world.CodeOK, world.CodeOK)
}

func TestCommandForbiddenSender(t *testing.T) {
	t.Parallel()

	var move world.Command[ioMove]

	w, g := ioNew(t, func(reg *world.Registry) { move = world.NewCommand[ioMove](reg, "io.Move") })

	var seen []int

	g.update = func(ctx *world.Context) {
		for cmd := range move.All(ctx) {
			seen = append(seen, cmd.Body.X)
		}
	}

	res := ioTick(t, w,
		ioIn(world.HostIdentity, ioMove{X: 1}),
		ioIn(ioShard, ioMove{X: 2}),
		ioIn(ioStranger, ioMove{X: 3}),
		ioIn(ioAlice, ioMove{X: 4}),
	)

	ioWantCodes(t, res, world.CodeForbidden, world.CodeForbidden, world.CodeForbidden, world.CodeOK)

	if !errors.Is(res.Replies[0].Err, world.ErrSenderNotAllowed) {
		t.Errorf("forbidden Err = %v, want ErrSenderNotAllowed", res.Replies[0].Err)
	}

	if !slices.Equal(seen, []int{4}) {
		t.Errorf("All saw %v, want [4]", seen)
	}
}

func TestUnknownInputsAndPointerBodies(t *testing.T) {
	t.Parallel()

	var (
		move  world.Command[ioMove]
		admin world.Input[ioAdmin]
	)

	w, g := ioNew(t, func(reg *world.Registry) {
		move = world.NewCommand[ioMove](reg, "io.Move")
		admin = world.NewInput[ioAdmin](reg, "io.Admin")
	})

	ptr := &ioMove{X: 4}

	var moves, admins []int

	g.update = func(ctx *world.Context) {
		// The world copied what the pointer points at before the tick ran.
		ptr.X = 99

		for cmd := range move.All(ctx) {
			moves = append(moves, cmd.Body.X)
		}

		for in := range admin.All(ctx) {
			admins = append(admins, in.Body.N)
		}
	}

	res := ioTick(t, w,
		ioIn(ioAlice, ioStray{N: 1}),
		ioIn(ioAlice, &ioStray{N: 1}),
		ioIn(ioAlice, (*ioMove)(nil)),
		ioIn(world.HostIdentity, (*ioAdmin)(nil)),
		ioIn(ioAlice, nil),
		ioIn(ioAlice, ptr),
		ioIn(world.HostIdentity, &ioAdmin{N: 5}),
	)

	ioWantCodes(t, res, world.CodeUnknown, world.CodeUnknown, world.CodeUnknown, world.CodeUnknown,
		world.CodeUnknown, world.CodeOK, world.CodeOK)

	for i, r := range res.Replies[:5] {
		if !errors.Is(r.Err, world.ErrUnknownInput) {
			t.Errorf("reply %d Err = %v, want ErrUnknownInput", i, r.Err)
		}
	}

	if !slices.Equal(moves, []int{4}) || !slices.Equal(admins, []int{5}) {
		t.Errorf("moves = %v, admins = %v; want [4] and [5]", moves, admins)
	}
}

func TestDurableInputNeedsSnapshot(t *testing.T) {
	t.Parallel()

	var move world.Command[ioMove]

	w, g := ioNew(t, func(reg *world.Registry) {
		move = world.NewCommand[ioMove](reg, "io.Move")
		world.NewInput[ioAdmin](reg, "io.Admin")
	})

	var handled int

	g.update = func(ctx *world.Context) {
		for range move.All(ctx) {
			handled++
		}
	}

	if res := ioTick(t, w, ioIn(world.HostIdentity, ioAdmin{N: 1})); res.SnapshotNeeded {
		t.Error("a tick with no durable input needs a snapshot")
	}

	durable := world.InputItem{Sender: world.HostIdentity, Body: ioAdmin{N: 2}, Durable: true}
	if res := ioTick(t, w, durable); !res.SnapshotNeeded || !res.Replies[0].OK() {
		t.Errorf("durable input: SnapshotNeeded = %v, reply %+v; want true and OK", res.SnapshotNeeded, res.Replies[0])
	}

	if res := ioTick(t, w); res.SnapshotNeeded {
		t.Error("SnapshotNeeded carried over to the next tick")
	}

	durableCmd := world.InputItem{Sender: ioAlice, Body: ioMove{X: 1}, Durable: true}
	if res := ioTick(t, w, durableCmd); !res.SnapshotNeeded || !res.Replies[0].OK() {
		t.Errorf(
			"durable command: SnapshotNeeded = %v, reply %+v; want true and OK",
			res.SnapshotNeeded,
			res.Replies[0],
		)
	}

	if handled != 1 {
		t.Errorf("handled %d commands, want 1", handled)
	}
}
