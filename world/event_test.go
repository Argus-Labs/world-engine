package world_test

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/argus-labs/world-engine/world"
)

type ioHit struct{ Damage int }

type ioNote struct {
	Tags   []string
	Counts map[string]int
}

type ioCoded struct{ Items []int }

// ioCodedMagic starts every payload ioCodedCodec encodes, so a test can tell its bytes apart.
const ioCodedMagic = 0xC0

// ioCodedCodec is a test codec for ioCoded: the magic byte, the item count, then one byte per item.
type ioCodedCodec struct{}

func (ioCodedCodec) Append(dst []byte, ptr unsafe.Pointer) []byte {
	v := (*ioCoded)(ptr)

	dst = append(dst, ioCodedMagic, byte(len(v.Items)))
	for _, item := range v.Items {
		dst = append(dst, byte(item))
	}

	return dst
}

func (ioCodedCodec) Decode(src []byte, ptr unsafe.Pointer) error {
	if len(src) < 2 || src[0] != ioCodedMagic || int(src[1]) != len(src)-2 {
		return errors.New("io: not an ioCoded payload")
	}

	v := (*ioCoded)(ptr)
	v.Items = nil

	for _, b := range src[2:] {
		v.Items = append(v.Items, int(b))
	}

	return nil
}

// ioCodedPayload returns what ioCodedCodec encodes items as.
func ioCodedPayload(items ...int) []byte {
	return ioCodedCodec{}.Append(nil, unsafe.Pointer(&ioCoded{Items: items}))
}

func TestEventsOneOrderedList(t *testing.T) {
	t.Parallel()

	var (
		hit  world.Event[ioHit]
		note world.Event[ioNote]
	)

	w, g := ioNew(t, func(reg *world.Registry) {
		hit = world.NewEvent[ioHit](reg, "io.Hit")
		note = world.NewEvent[ioNote](reg, "io.Note")
	})

	var target world.Entity

	g.update = func(ctx *world.Context) {
		if ctx.Tick != 1 {
			return
		}

		target = ctx.Entities.Spawn(ioAlice)

		hit.Broadcast(ctx, ioHit{Damage: 1})
		note.To(ctx, ioBob, ioNote{Tags: []string{"x"}})
		hit.About(ctx, target, ioHit{Damage: 2})
		note.Broadcast(ctx, ioNote{Tags: []string{"y"}, Counts: map[string]int{"n": 1}})
		hit.To(ctx, ioAlice, ioHit{Damage: 3})
	}

	res := ioTick(t, w)

	want := []struct {
		name     string
		audience world.AudienceKind
		target   world.Identity
		entity   world.Entity
		value    any
	}{
		{"io.Hit", world.AudienceBroadcast, "", 0, ioHit{Damage: 1}},
		{"io.Note", world.AudienceIdentity, ioBob, 0, ioNote{Tags: []string{"x"}, Counts: map[string]int{}}},
		{"io.Hit", world.AudienceEntity, "", target, ioHit{Damage: 2}},
		{"io.Note", world.AudienceBroadcast, "", 0, ioNote{Tags: []string{"y"}, Counts: map[string]int{"n": 1}}},
		{"io.Hit", world.AudienceIdentity, ioAlice, 0, ioHit{Damage: 3}},
	}

	events := res.Changes.Events
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d", len(events), len(want))
	}

	for i, ev := range events {
		wantEv := want[i]
		if ev.Entry.Name != wantEv.name || ev.Audience != wantEv.audience || ev.Target != wantEv.target ||
			ev.Entity != wantEv.entity {
			t.Errorf("event %d = {%s %v %q %v}, want %+v", i, ev.Entry.Name, ev.Audience, ev.Target, ev.Entity, wantEv)
		}

		if !reflect.DeepEqual(ev.Value, wantEv.value) {
			t.Errorf("event %d Value = %#v, want %#v", i, ev.Value, wantEv.value)
		}

		if len(ev.Payload) == 0 {
			t.Errorf("event %d has no payload", i)
		}
	}

	if got := world.EventsOf[ioHit](res.Changes); !slices.Equal(got, []ioHit{{1}, {2}, {3}}) {
		t.Errorf("EventsOf[ioHit] = %v, want [1 2 3]", got)
	}

	if got := world.EventsOf[ioNote](res.Changes); len(got) != 2 || got[0].Tags[0] != "x" || got[1].Tags[0] != "y" {
		t.Errorf("EventsOf[ioNote] = %v", got)
	}

	if got := world.EventsOf[ioStray](res.Changes); got != nil {
		t.Errorf("EventsOf an unregistered type = %v, want nil", got)
	}

	if next := ioTick(t, w); len(next.Changes.Events) != 0 {
		t.Errorf("the next tick lists %d events, want none", len(next.Changes.Events))
	}
}

func TestAudienceKindString(t *testing.T) {
	t.Parallel()

	for kind, want := range map[world.AudienceKind]string{
		world.AudienceBroadcast: "broadcast",
		world.AudienceIdentity:  "identity",
		world.AudienceEntity:    "entity",
		world.AudienceKind(9):   "unknown",
	} {
		if got := kind.String(); got != want {
			t.Errorf("AudienceKind(%d).String() = %q, want %q", kind, got, want)
		}
	}
}

func TestEventsEncodeEagerlyWithoutCodec(t *testing.T) {
	t.Parallel()

	var note world.Event[ioNote]

	w, g := ioNew(t, func(reg *world.Registry) { note = world.NewEvent[ioNote](reg, "io.Note") })

	scratch := make([]string, 0, 4)
	counts := map[string]int{"k": 1}

	g.update = func(ctx *world.Context) {
		scratch = append(scratch[:0], "a", "b")
		note.Broadcast(ctx, ioNote{Tags: scratch, Counts: counts})

		scratch[0] = "mutated"
		scratch = append(scratch[:0], "c")
		counts["k"] = 2
		counts["new"] = 3
		note.Broadcast(ctx, ioNote{Tags: scratch, Counts: counts})

		scratch[0] = "z"
		counts["k"] = 4
	}

	res := ioTick(t, w)

	want := []ioNote{
		{Tags: []string{"a", "b"}, Counts: map[string]int{"k": 1}},
		{Tags: []string{"c"}, Counts: map[string]int{"k": 2, "new": 3}},
	}

	events := res.Changes.Events
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d", len(events), len(want))
	}

	for i, ev := range events {
		got, ok := ev.Value.(ioNote)
		if !ok || !slices.Equal(got.Tags, want[i].Tags) || !maps.Equal(got.Counts, want[i].Counts) {
			t.Errorf("event %d Value = %#v, want %#v", i, ev.Value, want[i])
		}
	}

	for i, got := range world.EventsOf[ioNote](res.Changes) {
		if !slices.Equal(got.Tags, want[i].Tags) || !maps.Equal(got.Counts, want[i].Counts) {
			t.Errorf("EventsOf[%d] = %#v, want %#v", i, got, want[i])
		}
	}
}

func TestEventsEncodeEagerlyWithCodec(t *testing.T) {
	t.Parallel()

	var (
		coded world.Event[ioCoded]
		note  world.Event[ioNote]
	)

	codecs := map[reflect.Type]world.Codec{reflect.TypeFor[ioCoded](): ioCodedCodec{}}
	w, g := ioNew(t, func(reg *world.Registry) {
		coded = world.NewEvent[ioCoded](reg, "io.Coded")
		note = world.NewEvent[ioNote](reg, "io.Note")
	}, world.Options{Codecs: codecs})

	scratch := make([]int, 0, 4)

	g.update = func(ctx *world.Context) {
		scratch = append(scratch[:0], 1, 2, 3)
		coded.Broadcast(ctx, ioCoded{Items: scratch})

		scratch[0] = 9
		scratch = append(scratch[:0], 7)
		coded.To(ctx, ioAlice, ioCoded{Items: scratch})

		scratch[0] = 8

		note.Broadcast(ctx, ioNote{Tags: []string{"plain"}})
	}

	res := ioTick(t, w)

	events := res.Changes.Events
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}

	for i, want := range [][]byte{ioCodedPayload(1, 2, 3), ioCodedPayload(7)} {
		ev := events[i]
		if ev.Value != nil {
			t.Errorf("event %d Value = %#v, want nil with a codec bound", i, ev.Value)
		}

		if !bytes.Equal(ev.Payload, want) {
			t.Errorf("event %d Payload = %x, want %x from the bound codec", i, ev.Payload, want)
		}

		if ev.Entry.Codec() == nil {
			t.Errorf("event %d entry has no codec", i)
		}
	}

	if ev := events[2]; ev.Entry.Codec() != nil || ev.Value == nil {
		t.Errorf("the event without a codec: Codec() = %v, Value = %v", ev.Entry.Codec(), ev.Value)
	}

	got := world.EventsOf[ioCoded](res.Changes)
	if len(got) != 2 || !slices.Equal(got[0].Items, []int{1, 2, 3}) || !slices.Equal(got[1].Items, []int{7}) {
		t.Errorf("EventsOf[ioCoded] = %v, want [{[1 2 3]} {[7]}]", got)
	}
}

func TestEventsInDoAreDropped(t *testing.T) {
	t.Parallel()

	var hit world.Event[ioHit]

	w, g := ioNew(t, func(reg *world.Registry) { hit = world.NewEvent[ioHit](reg, "io.Hit") })

	ioDo(t, w, func(ctx *world.Context) { hit.Broadcast(ctx, ioHit{Damage: 1}) })

	g.update = func(ctx *world.Context) {
		if ctx.Tick == 1 {
			hit.Broadcast(ctx, ioHit{Damage: 2})
		}
	}

	if got := world.EventsOf[ioHit](ioTick(t, w).Changes); !slices.Equal(got, []ioHit{{2}}) {
		t.Errorf("tick 1 events = %v, want [2]", got)
	}

	ioDo(t, w, func(ctx *world.Context) { hit.Broadcast(ctx, ioHit{Damage: 3}) })

	if res := ioTick(t, w); len(res.Changes.Events) != 0 {
		t.Errorf("tick 2 lists %d events, want none", len(res.Changes.Events))
	}
}
