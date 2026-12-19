package world_test

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/msgpack"
	worldsync "github.com/argus-labs/world-engine/world/sync"
	"github.com/argus-labs/world-engine/world/worldtest"
)

type (
	ergMoveCmd struct {
		X int32
		Y int32
	}
	ergBatchCmd struct {
		Steps []int32
	}
	ergUnusedCmd struct {
		Tag string
	}
	ergTaggedCmd struct {
		Value int32
	}
	ergSkippedCmd struct {
		N int32
	}
	ergUnexportedFieldCmd struct {
		N int32
	}
	ergPtrEmbedCmd struct {
		N int32
	}
	ergHostBoot struct {
		BootID string
	}
	ergHostTagged struct {
		UnixMs int64
	}
	ergHitEvent struct {
		Damage int32
		Label  string
	}
	ergNoticeEvent struct {
		Text string
	}
	ergResyncBegin struct {
		ResyncID uint32
	}
	ergResyncEnd struct {
		ResyncID   uint32
		EventCount uint32
	}
	ergUnregisteredEvent struct {
		X int32
	}
)

func (b ergBatchCmd) validBatch() bool {
	return len(b.Steps) > 0 && len(b.Steps) <= 30
}

type ergEmbeddedCmds struct {
	Move   world.Command[ergMoveCmd]
	Batch  world.Command[ergBatchCmd]
	Unused world.Command[ergUnusedCmd]
	Tagged world.Command[ergTaggedCmd]  `world:"custom.TaggedCmd"`
	Skip   world.Command[ergSkippedCmd] `world:"-"`
}

type ergEmbeddedEvents struct {
	Hit         world.Event[ergHitEvent]
	Notice      world.Event[ergNoticeEvent] `world:"custom.Notice"`
	ResyncBegin world.Event[ergResyncBegin]
	ResyncEnd   world.Event[ergResyncEnd]
}

type ergUnexportedEmbedded struct {
	Boot   world.Input[ergHostBoot]
	TickMs world.Input[ergHostTagged] `world:"receipt_time"`
	hidden world.Command[ergUnexportedFieldCmd]
}

type ergSkippedEmbedded struct {
	Ignored world.Command[ergSkippedCmd]
}

type ergPtrEmbedded struct {
	PtrCmd world.Command[ergPtrEmbedCmd]
}

type ergWrappedCmd struct {
	world.Command[ergSkippedCmd]
}

type ergContract struct {
	ergEmbeddedCmds
	ergEmbeddedEvents
	ergUnexportedEmbedded
	ergSkippedEmbedded `world:"-"`
	*ergPtrEmbedded

	NonHandle string
	Wrapped   ergWrappedCmd
	private   world.Command[ergUnexportedFieldCmd]
}

type ergNoopGame struct {
	*ergContract

	gotBoot   []string
	gotUnixMs []int64
	gotMoves  []ergMoveCmd
	gotTagged []int32
	gotPtrCmd []int32
}

func (g *ergNoopGame) Update(ctx *world.Context) {
	for in := range g.Boot.All(ctx) {
		g.gotBoot = append(g.gotBoot, in.BootID)
	}

	for in := range g.TickMs.All(ctx) {
		g.gotUnixMs = append(g.gotUnixMs, in.UnixMs)
	}

	for cmd := range g.Move.All(ctx) {
		g.gotMoves = append(g.gotMoves, cmd.Body)
		g.Hit.Broadcast(ctx, ergHitEvent{Damage: cmd.Body.X, Label: "move"})
	}

	for cmd := range g.Tagged.All(ctx) {
		g.gotTagged = append(g.gotTagged, cmd.Body.Value)
	}

	if g.ergPtrEmbedded != nil {
		for cmd := range g.PtrCmd.All(ctx) {
			g.gotPtrCmd = append(g.gotPtrCmd, cmd.Body.N)
		}
	}
}

func TestRegisterStructPopulatesFieldsEmbeddedAndTags(t *testing.T) {
	t.Parallel()

	var contract *ergContract

	h := worldtest.New(t, func(reg *world.Registry) *ergNoopGame {
		contract = &ergContract{
			ergPtrEmbedded: &ergPtrEmbedded{},
			NonHandle:      "keep-me",
		}
		reg.RegisterStruct(contract)

		return &ergNoopGame{ergContract: contract}
	})

	schema := h.World().Schema()
	typeNames := make(map[string]msgpack.Kind, len(schema.Types))

	for _, td := range schema.Types {
		typeNames[td.Name] = td.Kind
	}

	// Verify default names, tag overrides, embedded unexported & pointer structs, and skips.
	assert.Equal(t, msgpack.KindCommand, typeNames["ergMoveCmd"])
	assert.Equal(t, msgpack.KindCommand, typeNames["ergBatchCmd"])
	assert.Equal(t, msgpack.KindCommand, typeNames["ergUnusedCmd"])
	assert.Equal(t, msgpack.KindCommand, typeNames["custom.TaggedCmd"])
	assert.Equal(t, msgpack.KindCommand, typeNames["ergPtrEmbedCmd"])
	assert.Equal(t, msgpack.KindEvent, typeNames["ergHitEvent"])
	assert.Equal(t, msgpack.KindEvent, typeNames["custom.Notice"])
	assert.Equal(t, msgpack.KindEvent, typeNames["ergResyncBegin"])
	assert.Equal(t, msgpack.KindEvent, typeNames["ergResyncEnd"])

	// Skipped, unexported, and wrapped non-world fields must NOT be registered.
	assert.NotContains(t, typeNames, "ergSkippedCmd")
	assert.NotContains(t, typeNames, "ergUnexportedFieldCmd")
	assert.Equal(t, "keep-me", contract.NonHandle)
	assert.Zero(t, contract.Skip)
	assert.Zero(t, contract.hidden)
	assert.Zero(t, contract.private)
	assert.Zero(t, contract.Wrapped)

	// Host inputs do not enter client schema, but admit cleanly by default ("host.<Type>") or tag.
	alice := h.Player("alice")
	h.Inject(ergHostBoot{BootID: "boot-1"})
	h.Inject(ergHostTagged{UnixMs: 12345})
	h.Send(alice, ergMoveCmd{X: 7, Y: 9})
	h.Send(alice, ergTaggedCmd{Value: 42})
	h.Send(alice, ergPtrEmbedCmd{N: 99})

	res := h.Tick()
	require.Len(t, res.Replies, 3)

	for _, rep := range res.Replies {
		assert.True(t, rep.OK())
	}

	assert.Equal(t, []string{"boot-1"}, h.Game().gotBoot)
	assert.Equal(t, []int64{12345}, h.Game().gotUnixMs)
	assert.Equal(t, []ergMoveCmd{{X: 7, Y: 9}}, h.Game().gotMoves)
	assert.Equal(t, []int32{42}, h.Game().gotTagged)
	assert.Equal(t, []int32{99}, h.Game().gotPtrCmd)
	assert.Equal(t, []ergHitEvent{{Damage: 7, Label: "move"}}, worldtest.Events(h, contract.Hit))

	// Also verify host inputs registered under exact expected TypeIDs.
	res2, err := h.World().Tick(
		world.InputItem{Host: true, TypeID: msgpack.TypeID("host.ergHostBoot"), Body: ergHostBoot{BootID: "by-id"}},
		world.InputItem{Host: true, TypeID: msgpack.TypeID("receipt_time"), Body: ergHostTagged{UnixMs: 67890}},
	)
	require.NoError(t, err)
	assert.Empty(t, res2.Replies)
	assert.Equal(t, []string{"boot-1", "by-id"}, h.Game().gotBoot)
	assert.Equal(t, []int64{12345, 67890}, h.Game().gotUnixMs)
}

func TestRegisterStructMatchesManualSchemaHash(t *testing.T) {
	t.Parallel()

	type manualContract struct {
		Move   world.Command[ergMoveCmd]
		Tagged world.Command[ergTaggedCmd] `world:"custom.TaggedCmd"`
		Hit    world.Event[ergHitEvent]
		Notice world.Event[ergNoticeEvent] `world:"custom.Notice"`
		Boot   world.Input[ergHostBoot]
		TickMs world.Input[ergHostTagged] `world:"receipt_time"`
	}

	wManual, err := world.New(func(reg *world.Registry) world.Game {
		_ = world.NewCommand[ergMoveCmd](reg, "ergMoveCmd")
		_ = world.NewCommand[ergTaggedCmd](reg, "custom.TaggedCmd")
		_ = world.NewEvent[ergHitEvent](reg, "ergHitEvent")
		_ = world.NewEvent[ergNoticeEvent](reg, "custom.Notice")
		_ = world.NewInput[ergHostBoot](reg, "host.ergHostBoot")
		_ = world.NewInput[ergHostTagged](reg, "receipt_time")

		return &ergNoopGame{ergContract: &ergContract{}}
	})
	require.NoError(t, err)

	wAuto, err := world.New(func(reg *world.Registry) world.Game {
		var c manualContract
		world.RegisterStruct(reg, &c)

		return &ergNoopGame{ergContract: &ergContract{}}
	})
	require.NoError(t, err)

	assert.Equal(t, wManual.Schema().SchemaHash, wAuto.Schema().SchemaHash)
	assert.Equal(t, wManual.Schema().Types, wAuto.Schema().Types)
	assert.Equal(t, wManual.Schema().Nested, wAuto.Schema().Nested)
}

func TestRegisterStructCyclicAndNilEmbeddedPointers(t *testing.T) {
	t.Parallel()

	type cycA struct {
		*cycA
		*ergPtrEmbedded

		Move world.Command[ergMoveCmd]
	}

	a := &cycA{}
	a.cycA = a // self-cycle + nil *ergPtrEmbedded must terminate without panic!

	w, err := world.New(func(reg *world.Registry) world.Game {
		world.RegisterStruct(reg, a)
		return &ergNoopGame{ergContract: &ergContract{}}
	})
	require.NoError(t, err)
	assert.Equal(t, msgpack.TypeID("ergMoveCmd"), a.Move.TypeID())
	require.Len(t, w.Schema().Types, 1)
}

func TestRegisterStructValidationErrorsNoPanic(t *testing.T) {
	t.Parallel()

	// Nil registry must not panic.
	assert.NotPanics(t, func() {
		var c ergContract
		world.RegisterStruct(nil, &c)
	})

	cases := []struct {
		name   string
		target any
		wantIs error
	}{
		{name: "nil target", target: nil, wantIs: world.ErrInvalidConfig},
		{name: "non-pointer struct", target: ergContract{}, wantIs: world.ErrInvalidConfig},
		{name: "typed nil pointer", target: (*ergContract)(nil), wantIs: world.ErrInvalidConfig},
		{name: "pointer to non-struct", target: new(int), wantIs: world.ErrInvalidConfig},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := world.New(func(reg *world.Registry) world.Game {
				world.RegisterStruct(reg, tc.target)
				return &ergNoopGame{ergContract: &ergContract{}}
			})
			require.ErrorIs(t, err, tc.wantIs)
		})
	}

	t.Run("anonymous payload without tag records error", func(t *testing.T) {
		t.Parallel()

		type badCmdStruct struct {
			Anon world.Command[struct{ X int32 }]
		}

		_, err := world.New(func(reg *world.Registry) world.Game {
			var s badCmdStruct
			reg.RegisterStruct(&s)

			return &ergNoopGame{ergContract: &ergContract{}}
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty wire name")

		type badInputStruct struct {
			Anon world.Input[struct{ X int32 }]
		}

		_, err = world.New(func(reg *world.Registry) world.Game {
			var s badInputStruct
			reg.RegisterStruct(&s)

			return &ergNoopGame{ergContract: &ergContract{}}
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty wire name")
	})

	t.Run("duplicate wire name records error", func(t *testing.T) {
		t.Parallel()

		type dupStruct struct {
			A world.Event[ergHitEvent]    `world:"dup.Name"`
			B world.Event[ergNoticeEvent] `world:"dup.Name"`
		}

		_, err := world.New(func(reg *world.Registry) world.Game {
			var s dupStruct
			reg.RegisterStruct(&s)

			return &ergNoopGame{ergContract: &ergContract{}}
		})
		require.ErrorIs(t, err, msgpack.ErrDuplicateName)
	})
}

type intakeGame struct {
	ergEmbeddedCmds

	Boot world.Input[ergHostBoot]

	roster      map[world.Identity]bool
	seenInGate  []string
	handledMove []world.Identity
	handledBat  []world.Identity
	gotBoots    []string
}

func (g *intakeGame) Init(*world.Context) {
	// Populate roster in Init to verify OnCommand runs AFTER Init on tick 1.
	g.roster["alice"] = true
}

func (g *intakeGame) Update(ctx *world.Context) {
	for b := range g.Boot.All(ctx) {
		g.gotBoots = append(g.gotBoots, b.BootID)
	}

	for cmd := range g.Move.All(ctx) {
		g.handledMove = append(g.handledMove, cmd.Sender)
	}

	for cmd := range g.Batch.All(ctx) {
		g.handledBat = append(g.handledBat, cmd.Sender)
	}

	// Intentionally do NOT iterate g.Unused to verify rejected vs allowed ReplyUnhandled!
}

func TestOnCommandIntakeGate(t *testing.T) {
	t.Parallel()

	h := worldtest.New(t, func(reg *world.Registry) *intakeGame {
		g := &intakeGame{roster: make(map[world.Identity]bool)}
		reg.RegisterStruct(g)

		// Gate 1: roster membership.
		reg.OnCommand(func(ctx *world.Context, sender world.Identity, cmd any) string {
			g.seenInGate = append(g.seenInGate, fmt.Sprintf("g1:%s:%T@%d", sender, cmd, ctx.Tick))

			if sender.IsZero() || !g.roster[sender] {
				return "not_in_session"
			}

			return ""
		})

		// Gate 2: batch payload validation (only runs if Gate 1 passed).
		reg.OnCommand(func(_ *world.Context, sender world.Identity, cmd any) string {
			g.seenInGate = append(g.seenInGate, fmt.Sprintf("g2:%s:%T", sender, cmd))

			if batch, ok := cmd.(ergBatchCmd); ok && !batch.validBatch() {
				return "invalid_move_batch"
			}

			return ""
		})

		return g
	})

	alice := h.Player("alice")
	intruder := h.Player("intruder")

	res, err := h.World().Tick(
		// Host input bypasses OnCommand completely.
		world.InputItem{Host: true, Body: ergHostBoot{BootID: "b1"}},
		// 0: Allowed Move from alice (rostered in Init).
		world.InputItem{Sender: alice, Seq: 1, Body: ergMoveCmd{X: 1}},
		// 1: Rejected Move from intruder -> never reaches Update handler.
		world.InputItem{Sender: intruder, Seq: 1, Body: ergMoveCmd{X: 2}},
		// 2: Rejected Unused from intruder -> keeps ReplyRejected (not ReplyUnhandled!).
		world.InputItem{Sender: intruder, Seq: 2, Body: ergUnusedCmd{Tag: "nope"}},
		// 3: Allowed Unused from alice -> still gets ReplyUnhandled!
		world.InputItem{Sender: alice, Seq: 2, Body: ergUnusedCmd{Tag: "unhandled"}},
		// 4: Invalid batch (value) from alice -> rejected by Gate 2.
		world.InputItem{Sender: alice, Seq: 3, Body: ergBatchCmd{Steps: nil}},
		// 5: Invalid batch (pointer) from alice -> normalized to value and rejected by Gate 2!
		world.InputItem{Sender: alice, Seq: 4, Body: &ergBatchCmd{Steps: make([]int32, 31)}},
		// 6: Valid batch (pointer) from alice -> normalized and delivered to Update!
		world.InputItem{Sender: alice, Seq: 5, Body: &ergBatchCmd{Steps: []int32{1, 2}}},
		// 7: Unknown command -> ReplyBadRequest, bypasses OnCommand!
		world.InputItem{Sender: intruder, Seq: 3, Body: ergUnregisteredEvent{X: 1}},
	)
	require.NoError(t, err)
	require.Len(t, res.Replies, 8)

	assert.Equal(t, world.ReplyOK, res.Replies[0].Code)
	assert.Equal(t, world.ReplyRejected, res.Replies[1].Code)
	assert.Equal(t, "not_in_session", res.Replies[1].Message)
	assert.Equal(t, world.ReplyRejected, res.Replies[2].Code)
	assert.Equal(t, "not_in_session", res.Replies[2].Message)
	assert.Equal(t, world.ReplyUnhandled, res.Replies[3].Code)
	assert.Equal(t, world.ReplyRejected, res.Replies[4].Code)
	assert.Equal(t, "invalid_move_batch", res.Replies[4].Message)
	assert.Equal(t, world.ReplyRejected, res.Replies[5].Code)
	assert.Equal(t, "invalid_move_batch", res.Replies[5].Message)
	assert.Equal(t, world.ReplyOK, res.Replies[6].Code)
	assert.Equal(t, world.ReplyBadRequest, res.Replies[7].Code)

	assert.Equal(t, []string{"b1"}, h.Game().gotBoots)
	assert.Equal(t, []world.Identity{alice}, h.Game().handledMove)
	assert.Equal(t, []world.Identity{alice}, h.Game().handledBat)

	// Gate 2 was short-circuited on intruder commands rejected by Gate 1, and unknown command bypassed gates.
	assert.Equal(t, []string{
		"g1:alice:world_test.ergMoveCmd@1",
		"g2:alice:world_test.ergMoveCmd",
		"g1:intruder:world_test.ergMoveCmd@1",
		"g1:intruder:world_test.ergUnusedCmd@1",
		"g1:alice:world_test.ergUnusedCmd@1",
		"g2:alice:world_test.ergUnusedCmd",
		"g1:alice:world_test.ergBatchCmd@1",
		"g2:alice:world_test.ergBatchCmd",
		"g1:alice:world_test.ergBatchCmd@1",
		"g2:alice:world_test.ergBatchCmd",
		"g1:alice:world_test.ergBatchCmd@1",
		"g2:alice:world_test.ergBatchCmd",
	}, h.Game().seenInGate)
}

type emitTestGame struct {
	ergEmbeddedEvents

	targets      []world.Identity
	onTick       func(ctx *world.Context, g *emitTestGame)
	onResetEmit  bool
	resetRan     int
	suppressedIn bool
}

func (g *emitTestGame) Update(ctx *world.Context) {
	if g.onTick != nil {
		g.onTick(ctx, g)
	}
}

func (g *emitTestGame) OnReset(ctx *world.Context) {
	g.resetRan++
	g.suppressedIn = ctx.EmitsSuppressed()

	if g.onResetEmit {
		g.Hit.Broadcast(ctx, ergHitEvent{Damage: 999, Label: "leaked-on-reset"})
		world.Emit(ctx, ergNoticeEvent{Text: "leaked-on-reset"})
	}
}

func TestSetBroadcastTargetsAndOrderIdxWithSyncMirror(t *testing.T) {
	t.Parallel()

	var g *emitTestGame

	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *emitTestGame {
		g = &emitTestGame{}
		reg.RegisterStruct(g)
		reg.SetBroadcastTargets(func() []world.Identity {
			return g.targets
		})

		return g
	}))
	require.NoError(t, err)

	alice := world.Identity("alice")
	bob := world.Identity("bob")
	outsider := world.Identity("outsider")

	// Include duplicates and HostIdentity to verify deduplication & empty filtering.
	g.targets = []world.Identity{alice, "", bob, alice, bob}
	g.onTick = func(ctx *world.Context, game *emitTestGame) {
		game.Hit.Broadcast(ctx, ergHitEvent{Damage: 10, Label: "b0"})
		world.EmitTo(ctx, alice, ergNoticeEvent{Text: "to-alice-1"})
		world.Emit(ctx, &ergHitEvent{Damage: 20, Label: "b2"})
		game.Notice.To(ctx, bob, ergNoticeEvent{Text: "to-bob-3"})
	}

	b := worldsync.NewBuilder(w)
	res, err := w.Tick()
	require.NoError(t, err)

	// 2 targets for b0 + 1 for to-alice-1 + 2 targets for b2 + 1 for to-bob-3 = 6 emitted events.
	require.Len(t, res.Events, 6)

	for i, ev := range res.Events {
		assert.Equal(t, uint32(i), ev.OrderIdx)
		assert.NotEqual(t, world.HostIdentity, ev.Target, "roster-scoped broadcasts must not emit global HostIdentity")
	}

	frames := b.BuildTick(res)
	require.Contains(t, frames.PerPlayer, alice)
	require.Contains(t, frames.PerPlayer, bob)
	assert.NotContains(t, frames.PerPlayer, outsider)

	hitCoder, err := msgpack.CompileTyped[ergHitEvent]()
	require.NoError(t, err)
	noticeCoder, err := msgpack.CompileTyped[ergNoticeEvent]()
	require.NoError(t, err)

	decodeLabels := func(events []worldsync.DecodedEvent) []string {
		out := make([]string, 0, len(events))

		for _, ev := range events {
			switch ev.TypeID {
			case g.Hit.TypeID():
				var v ergHitEvent
				require.NoError(t, hitCoder.Decode(ev.Payload, unsafe.Pointer(&v)))
				out = append(out, v.Label)
			case g.Notice.TypeID():
				var v ergNoticeEvent
				require.NoError(t, noticeCoder.Decode(ev.Payload, unsafe.Pointer(&v)))
				out = append(out, v.Text)
			default:
				t.Fatalf("unexpected event typeID %#x", ev.TypeID)
			}
		}

		return out
	}

	mAlice := worldsync.NewMirror()
	_, dtAlice, err := mAlice.ApplyFrame(frames.FrameFor(alice))
	require.NoError(t, err)
	assert.Equal(t, []string{"b0", "to-alice-1", "b2"}, decodeLabels(dtAlice.Events))

	mBob := worldsync.NewMirror()
	_, dtBob, err := mBob.ApplyFrame(frames.FrameFor(bob))
	require.NoError(t, err)
	assert.Equal(t, []string{"b0", "b2", "to-bob-3"}, decodeLabels(dtBob.Events))

	mOutsider := worldsync.NewMirror()
	_, dtOutsider, err := mOutsider.ApplyFrame(frames.FrameFor(outsider))
	require.NoError(t, err)
	assert.Empty(t, dtOutsider.Events, "unseated socket must receive zero roster-scoped events")

	// Empty or all-HostIdentity target lists emit nothing.
	g.targets = []world.Identity{"", ""}
	g.onTick = func(ctx *world.Context, game *emitTestGame) {
		game.Hit.Broadcast(ctx, ergHitEvent{Damage: 1, Label: "dropped"})
		world.Emit(ctx, ergNoticeEvent{Text: "dropped"})
		assert.Equal(t, uint32(0), ctx.EmitCount())
	}

	resEmpty, err := w.Tick()
	require.NoError(t, err)
	assert.Empty(t, resEmpty.Events)

	// Large roster (>32 targets) exercises map deduplication path cleanly.
	large := make([]world.Identity, 0, 80)

	for i := range 40 {
		id := world.Identity(fmt.Sprintf("p%02d", i))
		large = append(large, id, id)
	}

	large = append(large, "")
	g.targets = large
	g.onTick = func(ctx *world.Context, _ *emitTestGame) {
		world.Emit(ctx, ergHitEvent{Damage: 5, Label: "large"})
	}

	resLarge, err := w.Tick()
	require.NoError(t, err)
	require.Len(t, resLarge.Events, 40)
	assert.Equal(t, world.Identity("p00"), resLarge.Events[0].Target)
	assert.Equal(t, world.Identity("p39"), resLarge.Events[39].Target)

	// Passing nil to SetBroadcastTargets restores default all-session broadcast behavior.
	wDefault, err := world.New(world.MakeFactory(func(reg *world.Registry) *emitTestGame {
		dg := &emitTestGame{}
		reg.RegisterStruct(dg)
		reg.SetBroadcastTargets(func() []world.Identity { return []world.Identity{alice} })
		reg.SetBroadcastTargets(nil)

		dg.onTick = func(ctx *world.Context, _ *emitTestGame) {
			world.Emit(ctx, ergHitEvent{Damage: 1, Label: "all"})
		}

		return dg
	}))
	require.NoError(t, err)

	resDefault, err := wDefault.Tick()
	require.NoError(t, err)
	require.Len(t, resDefault.Events, 1)
	assert.Equal(t, world.HostIdentity, resDefault.Events[0].Target)
}

func TestDynamicEmitEmitToEmitCountFenceAndPanics(t *testing.T) {
	t.Parallel()

	var (
		g          *emitTestGame
		fenceCount uint32
	)

	h := worldtest.New(t, func(reg *world.Registry) *emitTestGame {
		g = &emitTestGame{}
		reg.RegisterStruct(g)

		return g
	})

	alice := h.Player("alice")

	// Resync fence pattern using EmitTo + EmitCount without manual counter.
	g.onTick = func(ctx *world.Context, game *emitTestGame) {
		game.ResyncBegin.To(ctx, alice, ergResyncBegin{ResyncID: 7})

		before := ctx.EmitCount()
		world.EmitTo(ctx, alice, ergHitEvent{Damage: 1, Label: "val"})
		world.EmitTo(ctx, alice, &ergNoticeEvent{Text: "ptr"})
		world.EmitTo(ctx, alice, nil)                                                        // ignored
		world.EmitTo(ctx, alice, (*ergHitEvent)(nil))                                        // ignored
		world.EmitTo(ctx, world.HostIdentity, ergHitEvent{Damage: 9, Label: "empty-target"}) // ignored
		game.Hit.To(ctx, alice, ergHitEvent{Damage: 2, Label: "typed"})

		fenceCount = ctx.EmitCount() - before
		game.ResyncEnd.To(ctx, alice, ergResyncEnd{ResyncID: 7, EventCount: fenceCount})

		// Also verify Emit with nil and typed nil is ignored.
		world.Emit(ctx, nil)
		world.Emit(ctx, (*ergNoticeEvent)(nil))
		world.Emit(ctx, ergNoticeEvent{Text: "bcast-val"})
		world.Emit(ctx, &ergNoticeEvent{Text: "bcast-ptr"})
	}

	res := h.Tick()

	assert.Equal(t, uint32(3), fenceCount)
	require.Len(t, res.Events, 7) // ResyncBegin + 3 enclosed + ResyncEnd + 2 broadcasts

	ends := worldtest.Events(h, g.ResyncEnd)
	require.Len(t, ends, 1)
	assert.Equal(t, uint32(3), ends[0].EventCount)
	assert.Equal(t, world.HostIdentity, res.Events[5].Target)
	assert.Equal(t, world.HostIdentity, res.Events[6].Target)

	// Panic checks: nil context, unregistered type, outside writable tick, and ambiguous event type.
	assert.Panics(t, func() { world.Emit(nil, ergHitEvent{}) })
	assert.Panics(t, func() { world.EmitTo(nil, alice, ergHitEvent{}) })

	var capturedCtx *world.Context

	g.onTick = func(ctx *world.Context, _ *emitTestGame) {
		capturedCtx = ctx

		assert.PanicsWithValue(t, "world: unregistered event type world_test.ergUnregisteredEvent", func() {
			world.Emit(ctx, ergUnregisteredEvent{X: 1})
		})
		assert.PanicsWithValue(t, "world: unregistered event type *world_test.ergUnregisteredEvent", func() {
			world.EmitTo(ctx, alice, (*ergUnregisteredEvent)(nil))
		})
	}

	h.Tick()

	assert.Panics(t, func() { world.Emit(capturedCtx, ergHitEvent{Damage: 1}) })
	assert.Panics(t, func() { world.EmitTo(capturedCtx, alice, ergHitEvent{Damage: 1}) })
	assert.Panics(t, func() { capturedCtx.SuppressFurtherEmits() })

	// Ambiguous Go type registered under two wire names: typed handles work, dynamic Emit panics.
	type dupEvGame struct {
		A world.Event[ergHitEvent] `world:"hit.A"`
		B world.Event[ergHitEvent] `world:"hit.B"`
	}

	var dg *dupEvGame

	wDup, err := world.New(func(reg *world.Registry) world.Game {
		dg = &dupEvGame{}
		reg.RegisterStruct(dg)

		return &ergNoopGame{ergContract: &ergContract{}}
	})
	require.NoError(t, err)

	wDup.Do(func(ctx *world.Context) {
		dg.A.Broadcast(ctx, ergHitEvent{Damage: 1})
		dg.B.Broadcast(ctx, ergHitEvent{Damage: 2})
		assert.Panics(t, func() { world.Emit(ctx, ergHitEvent{Damage: 3}) })
		assert.Panics(t, func() { world.EmitTo(ctx, alice, &ergHitEvent{Damage: 4}) })
	})
}

func TestSuppressFurtherEmitsCleanupCutoff(t *testing.T) {
	t.Parallel()

	var g *emitTestGame

	h := worldtest.New(t, func(reg *world.Registry) *emitTestGame {
		g = &emitTestGame{onResetEmit: true}
		reg.RegisterStruct(g)
		reg.SetBroadcastTargets(func() []world.Identity {
			return g.targets
		})

		return g
	})

	alice := h.Player("alice")
	bob := h.Player("bob")
	g.targets = []world.Identity{alice, bob}

	// Tick 1: emit teardown before cutoff, suppress, unbind, request reset; post-cutoff & OnReset emits dropped.
	g.onTick = func(ctx *world.Context, game *emitTestGame) {
		assert.False(t, ctx.EmitsSuppressed())

		world.Emit(ctx, ergHitEvent{Damage: 1, Label: "pre-cutoff-bcast"})
		world.EmitTo(ctx, alice, ergNoticeEvent{Text: "pre-cutoff-to"})
		assert.Equal(t, uint32(3), ctx.EmitCount())

		ctx.SuppressFurtherEmits()
		assert.True(t, ctx.EmitsSuppressed())

		// Post-cutoff emits (typed and dynamic, broadcast and unicast) must all be suppressed.
		game.Hit.Broadcast(ctx, ergHitEvent{Damage: 2, Label: "post-cutoff"})
		game.Notice.To(ctx, bob, ergNoticeEvent{Text: "post-cutoff"})
		world.Emit(ctx, ergHitEvent{Damage: 3, Label: "post-cutoff"})
		world.EmitTo(ctx, alice, ergNoticeEvent{Text: "post-cutoff"})
		assert.Equal(t, uint32(3), ctx.EmitCount())

		ctx.RequestReset()
	}

	res1 := h.Tick()
	assert.True(t, res1.Reset)
	assert.Equal(t, 1, g.resetRan)
	assert.True(t, g.suppressedIn, "suppression must remain active during OnReset on the cleanup tick")
	require.Len(t, res1.Events, 3)

	// Suppression inside Do must not leak to the following tick.
	h.Do(func(ctx *world.Context) {
		ctx.SuppressFurtherEmits()
		assert.True(t, ctx.EmitsSuppressed())
	})

	// Tick 2: suppression automatically cleared at start of next tick.
	g.onTick = func(ctx *world.Context, _ *emitTestGame) {
		assert.False(t, ctx.EmitsSuppressed())
		world.Emit(ctx, ergNoticeEvent{Text: "fresh-tick"})
	}

	res2 := h.Tick()
	require.Len(t, res2.Events, 2)
}

func TestErgonomicsHotPathAllocationsZero(t *testing.T) {
	var g *emitTestGame

	roster := []world.Identity{"alice", "bob", "charlie"}
	allowed := make(map[world.Identity]bool, 2)
	allowed["alice"] = true
	allowed["bob"] = true

	var moveCmd world.Command[ergMoveCmd]

	w, err := world.New(world.MakeFactory(func(reg *world.Registry) *emitTestGame {
		g = &emitTestGame{targets: roster}
		reg.RegisterStruct(g)
		moveCmd = world.NewCommand[ergMoveCmd](reg, "ergMoveCmd")
		reg.SetBroadcastTargets(func() []world.Identity {
			return g.targets
		})
		reg.OnCommand(func(_ *world.Context, sender world.Identity, cmd any) string {
			if !allowed[sender] {
				return "not_in_session"
			}

			if m, ok := cmd.(ergMoveCmd); ok && m.X < 0 {
				return "bad_x"
			}

			return ""
		})

		return g
	}))
	require.NoError(t, err)

	hitPtr := &ergHitEvent{Damage: 12, Label: "hit"}
	noticePtr := &ergNoticeEvent{Text: "hi"}

	var hitVal any = ergHitEvent{Damage: 7, Label: "val"}

	g.onTick = func(ctx *world.Context, game *emitTestGame) {
		for cmd := range moveCmd.All(ctx) {
			game.Hit.Broadcast(ctx, ergHitEvent{Damage: cmd.Body.X, Label: "typed"})
			game.Notice.To(ctx, cmd.Sender, ergNoticeEvent{Text: "ack"})
			world.Emit(ctx, hitPtr)
			world.Emit(ctx, hitVal)
			world.EmitTo(ctx, cmd.Sender, noticePtr)
			_ = ctx.EmitCount()
		}
	}

	inputs := []world.InputItem{
		{Sender: "alice", Seq: 1, Body: ergMoveCmd{X: 5, Y: 1}},
		{Sender: "bob", Seq: 1, Body: ergMoveCmd{X: -1, Y: 0}},
		{Sender: "intruder", Seq: 1, Body: ergMoveCmd{X: 1, Y: 0}},
	}

	// Warm up internal scratch buffers.
	_, err = w.Tick(inputs...)
	require.NoError(t, err)

	allocs := testing.AllocsPerRun(50, func() {
		res, tickErr := w.Tick(inputs...)
		if tickErr != nil {
			t.Fatal(tickErr)
		}

		if len(res.Events) != 11 || len(res.Replies) != 3 {
			t.Fatalf("unexpected tick counts: events=%d replies=%d", len(res.Events), len(res.Replies))
		}
	})
	assert.Zero(t, allocs)

	// Also verify large-roster (>32) map deduplication allocates nothing once warmed.
	largeRoster := make([]world.Identity, 40)
	for i := range largeRoster {
		largeRoster[i] = world.Identity(fmt.Sprintf("p%02d", i))
	}

	g.targets = largeRoster

	_, err = w.Tick(inputs...)
	require.NoError(t, err)

	allocsLarge := testing.AllocsPerRun(50, func() {
		res, tickErr := w.Tick(inputs...)
		if tickErr != nil {
			t.Fatal(tickErr)
		}

		if len(res.Events) != 122 {
			t.Fatalf("unexpected large roster event count: %d", len(res.Events))
		}
	})
	assert.Zero(t, allocsLarge)

	// Pointer-bodied commands with no OnCommand gate registered must allocate nothing.
	var noGateCmd world.Command[ergMoveCmd]

	wNoGate, err := world.New(world.MakeFactory(func(reg *world.Registry) *emitTestGame {
		noGateCmd = world.NewCommand[ergMoveCmd](reg, "ergMoveCmd")

		ng := &emitTestGame{}
		ng.onTick = func(ctx *world.Context, _ *emitTestGame) {
			for range noGateCmd.All(ctx) {
			}
		}

		return ng
	}))
	require.NoError(t, err)

	ptrInputs := []world.InputItem{
		{Sender: "alice", Seq: 1, Body: &ergMoveCmd{X: 5, Y: 1}},
	}

	_, err = wNoGate.Tick(ptrInputs...)
	require.NoError(t, err)

	allocsPtrNoGate := testing.AllocsPerRun(50, func() {
		res, tickErr := wNoGate.Tick(ptrInputs...)
		if tickErr != nil {
			t.Fatal(tickErr)
		}

		if len(res.Replies) != 1 || !res.Replies[0].OK() {
			t.Fatalf("unexpected reply: %+v", res.Replies)
		}
	})
	assert.Zero(t, allocsPtrNoGate)
}
