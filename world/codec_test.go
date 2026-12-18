package world_test

import (
	"bytes"
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/world"
)

type ioInner struct {
	Name  string
	Vals  []int16
	Flags [3]bool
}

// ioDeep holds every kind of value the reflective codec encodes.
type ioDeep struct {
	B      bool
	I      int
	I8     int8
	I64    int64
	U      uint
	U8     uint8
	U64    uint64
	F32    float32
	F64    float64
	S      string
	E      world.Entity
	Arr    [2]ioInner
	Inners []ioInner
	ByName map[string]ioInner
	ByID   map[int32][]string
	Nested map[uint8]map[string]int
	Matrix [][]int
	Empty  map[string]int
	NilMap map[uint64]bool
}

// ioDeepValue returns an ioDeep with every field set, and what it decodes to: every map
// allocated, even an empty or nil one.
func ioDeepValue() (ioDeep, ioDeep) {
	in := ioDeep{
		B: true, I: -42, I8: math.MinInt8, I64: math.MinInt64, U: 7, U8: math.MaxUint8, U64: math.MaxUint64,
		F32: -1.5, F64: math.MaxFloat64, S: "héllo", E: world.EntityFromSlot(3, 9),
		Arr:    [2]ioInner{{Name: "a", Vals: []int16{-1, 2}, Flags: [3]bool{true, false, true}}, {Name: "b"}},
		Inners: []ioInner{{Name: "c", Vals: []int16{math.MaxInt16}}, {}},
		ByName: map[string]ioInner{"x": {Name: "x"}, "y": {Vals: []int16{1}}},
		ByID:   map[int32][]string{-1: {"neg"}, 5: {"a", "b"}},
		Nested: map[uint8]map[string]int{1: {"one": 1}, 2: {"two": 2, "deux": 2}},
		Matrix: [][]int{{1, 2}, {3}},
		Empty:  map[string]int{},
		NilMap: nil,
	}

	want := in
	want.NilMap = map[uint64]bool{}

	return in, want
}

type ioPos struct{ X, Y int }

type ioScore struct{ N int }

type ioWithSlice struct{ Items []int }

type ioWithMap struct{ Tags map[string]int }

type ioNested struct {
	Pos   ioPos
	Inner ioWithSlice
}

type ioArrOfSlices struct{ A [2]ioWithSlice }

type ioFixedSize struct {
	A [4]int
	E world.Entity
	P ioPos
}

type ioTree struct{ Kids []ioTree }

type ioHidden struct {
	X int
	_ int
}

type ioFloatKey struct{ M map[float32]string }

type ioDeepPtr struct{ Inner struct{ P *int } }

func TestReflectiveCodecRoundTrip(t *testing.T) {
	t.Parallel()

	var deep world.Event[ioDeep]

	w, g := ioNew(t, func(reg *world.Registry) { deep = world.NewEvent[ioDeep](reg, "io.Deep") })

	in, want := ioDeepValue()
	g.update = func(ctx *world.Context) { deep.Broadcast(ctx, in) }

	res := ioTick(t, w)

	got := world.EventsOf[ioDeep](res.Changes)
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("EventsOf round trip = %#v, want %#v", got, want)
	}

	if got[0].Empty == nil || got[0].NilMap == nil {
		t.Error("an empty map decoded nil")
	}

	if v := res.Changes.Events[0].Value; !reflect.DeepEqual(v, want) {
		t.Errorf("Value = %#v, want %#v", v, want)
	}
}

func TestReflectiveCodecIsCanonical(t *testing.T) {
	t.Parallel()

	var note world.Event[ioNote]

	w, g := ioNew(t, func(reg *world.Registry) { note = world.NewEvent[ioNote](reg, "io.Note") })

	up, down := map[string]int{}, map[string]int{}
	for i := range 50 {
		up[string(rune('A'+i))] = i
		down[string(rune('A'+49-i))] = 49 - i
	}

	g.update = func(ctx *world.Context) {
		note.Broadcast(ctx, ioNote{Counts: up})
		note.Broadcast(ctx, ioNote{Counts: down})
	}

	events := ioTick(t, w).Changes.Events
	if len(events) != 2 || !bytes.Equal(events[0].Payload, events[1].Payload) {
		t.Error("equal maps encoded to different bytes")
	}
}

func TestReflectiveCodecLoadDoesNotAlias(t *testing.T) {
	t.Parallel()

	newWorld := func() (*world.World, world.Var[ioDeep]) {
		var v world.Var[ioDeep]

		w, _ := ioNew(t, func(reg *world.Registry) { v = world.NewVar[ioDeep](reg, "io.Deep") })

		return w, v
	}

	src, srcVar := newWorld()
	in, _ := ioDeepValue()
	_, want := ioDeepValue() // shares no storage with in, which the var holds

	ioDo(t, src, func(*world.Context) { srcVar.Set(in) })

	dst, dstVar := newWorld()
	if err := dst.Load(src.View()); err != nil {
		t.Fatalf("Load: %v", err)
	}

	ioDo(t, src, func(*world.Context) {
		v := srcVar.Mut()
		v.Inners[0].Name = "changed"
		v.ByName["z"] = ioInner{}
		v.Matrix[0][0] = 99
	})

	if got := dstVar.Get(); !reflect.DeepEqual(got, want) {
		t.Errorf("loaded var = %#v, want %#v", got, want)
	}
}

func TestBindCodecs(t *testing.T) {
	t.Parallel()

	codecs := map[reflect.Type]world.Codec{
		reflect.TypeFor[ioCoded](): ioCodedCodec{},
		reflect.TypeFor[ioStray](): ioCodedCodec{}, // not registered: ignored
		reflect.TypeFor[ioNote]():  nil,            // nil: ignored
	}

	t.Run("before the world starts", func(t *testing.T) {
		t.Parallel()

		var coded world.Event[ioCoded]

		w, g := ioNew(t, func(reg *world.Registry) {
			coded = world.NewEvent[ioCoded](reg, "io.Coded")
			world.NewEvent[ioNote](reg, "io.Note")
		})

		if err := w.BindCodecs(codecs); err != nil {
			t.Fatalf("BindCodecs: %v", err)
		}

		for _, entry := range w.Schema() {
			if bound := entry.Codec() != nil; bound != (entry.Name == "io.Coded") {
				t.Errorf("%s: codec bound = %v", entry.Name, bound)
			}
		}

		g.update = func(ctx *world.Context) { coded.Broadcast(ctx, ioCoded{Items: []int{4, 5}}) }

		ev := ioTick(t, w).Changes.Events[0]
		if !bytes.Equal(ev.Payload, ioCodedPayload(4, 5)) || ev.Value != nil {
			t.Errorf("event Payload = %x, Value = %v; want the bound codec's bytes and no Value", ev.Payload, ev.Value)
		}
	})

	started := map[string]func(t *testing.T, w *world.World){
		"tick": func(t *testing.T, w *world.World) {
			t.Helper()
			ioTick(t, w)
		},
		"do": func(t *testing.T, w *world.World) {
			t.Helper()
			ioDo(t, w, func(*world.Context) {})
		},
		"load": func(t *testing.T, w *world.World) {
			t.Helper()

			src, _ := ioNew(t, func(reg *world.Registry) { world.NewEvent[ioCoded](reg, "io.Coded") })
			if err := w.Load(src.View()); err != nil {
				t.Fatalf("Load: %v", err)
			}
		},
	}

	for name, start := range started {
		t.Run("after "+name, func(t *testing.T) {
			t.Parallel()

			w, _ := ioNew(t, func(reg *world.Registry) { world.NewEvent[ioCoded](reg, "io.Coded") })
			start(t, w)

			if err := w.BindCodecs(codecs); !errors.Is(err, world.ErrStarted) {
				t.Errorf("BindCodecs after %s: err = %v, want ErrStarted", name, err)
			}

			if w.Schema()[0].Codec() != nil {
				t.Error("a refused BindCodecs bound a codec")
			}
		})
	}
}

func TestRegistrationErrors(t *testing.T) {
	t.Parallel()

	type ioCase struct {
		name  string
		build func(reg *world.Registry)
		want  error
	}

	cases := []ioCase{
		{"duplicate name", func(reg *world.Registry) {
			world.NewTable[ioScore](reg, "io.A")
			world.NewVar[ioHit](reg, "io.A")
		}, world.ErrDuplicateName},
		{"duplicate type across kinds", func(reg *world.Registry) {
			world.NewTable[ioScore](reg, "io.A")
			world.NewEvent[ioScore](reg, "io.B")
		}, world.ErrDuplicateType},
		{"duplicate type in one kind", func(reg *world.Registry) {
			world.NewCommand[ioScore](reg, "io.A")
			world.NewCommand[ioScore](reg, "io.B")
		}, world.ErrDuplicateType},
		{"pointer", func(reg *world.Registry) { world.NewVar[*ioScore](reg, "io.A") }, world.ErrInvalidType},
		{"interface", func(reg *world.Registry) { world.NewVar[any](reg, "io.A") }, world.ErrInvalidType},
		{"func", func(reg *world.Registry) { world.NewEvent[func()](reg, "io.A") }, world.ErrInvalidType},
		{"chan", func(reg *world.Registry) { world.NewEvent[chan int](reg, "io.A") }, world.ErrInvalidType},
		{"complex", func(reg *world.Registry) { world.NewVar[complex128](reg, "io.A") }, world.ErrInvalidType},
		{"uintptr", func(reg *world.Registry) { world.NewVar[uintptr](reg, "io.A") }, world.ErrInvalidType},
		{"unexported field", func(reg *world.Registry) { world.NewTable[ioHidden](reg, "io.A") }, world.ErrInvalidType},
		{"float map key", func(reg *world.Registry) {
			world.NewVar[map[float64]int](reg, "io.A")
		}, world.ErrInvalidType},
		{"nested float map key", func(reg *world.Registry) {
			world.NewTimers[ioFloatKey](reg, "io.A")
		}, world.ErrInvalidType},
		{"bool map key", func(reg *world.Registry) { world.NewVar[map[bool]int](reg, "io.A") }, world.ErrInvalidType},
		{
			"struct map key",
			func(reg *world.Registry) { world.NewVar[map[ioPos]int](reg, "io.A") },
			world.ErrInvalidType,
		},
		{"slice of pointers", func(reg *world.Registry) { world.NewOutbox[[]*int](reg, "io.A") }, world.ErrInvalidType},
		{"array of funcs", func(reg *world.Registry) { world.NewInput[[2]func()](reg, "io.A") }, world.ErrInvalidType},
		{"nested pointer", func(reg *world.Registry) { world.NewVar[ioDeepPtr](reg, "io.A") }, world.ErrInvalidType},
		{
			"Owner on a var",
			func(reg *world.Registry) { world.NewVar[ioScore](reg, "io.A", world.Owner) },
			world.ErrInvalidOption,
		},
		{"PerWorld on a table", func(reg *world.Registry) {
			world.NewTable[ioScore](reg, "io.A", world.PerWorld)
		}, world.ErrInvalidOption},
		{"From on a table", func(reg *world.Registry) {
			world.NewTable[ioScore](reg, "io.A", world.From(world.Players))
		}, world.ErrInvalidOption},
		{"From on a var", func(reg *world.Registry) {
			world.NewVar[ioScore](reg, "io.A", world.From(world.Host))
		}, world.ErrInvalidOption},
		{"visibility on a command", func(reg *world.Registry) {
			world.NewCommand[ioScore](reg, "io.A", world.Public)
		}, world.ErrInvalidOption},
		{"PerWorld on a command", func(reg *world.Registry) {
			world.NewCommand[ioScore](reg, "io.A", world.PerWorld)
		}, world.ErrInvalidOption},
		{"visibility on timers", func(reg *world.Registry) {
			world.NewTimers[ioScore](reg, "io.A", world.Public)
		}, world.ErrInvalidOption},
		{"unknown visibility", func(reg *world.Registry) {
			world.NewTable[ioScore](reg, "io.A", world.Visibility(7))
		}, world.ErrInvalidOption},
		{"repeated visibility", func(reg *world.Registry) {
			world.NewTable[ioScore](reg, "io.A", world.Public, world.Public)
		}, world.ErrInvalidOption},
		{"two visibilities", func(reg *world.Registry) {
			world.NewTable[ioScore](reg, "io.A", world.Public, world.Owner)
		}, world.ErrInvalidOption},
		{"repeated PerWorld", func(reg *world.Registry) {
			world.NewVar[ioScore](reg, "io.A", world.PerWorld, world.PerWorld)
		}, world.ErrInvalidOption},
		{"repeated From", func(reg *world.Registry) {
			world.NewCommand[ioScore](reg, "io.A", world.From(world.Players), world.From(world.Host))
		}, world.ErrInvalidOption},
		{"From no one", func(reg *world.Registry) {
			world.NewCommand[ioScore](reg, "io.A", world.From(0))
		}, world.ErrInvalidOption},
		{"From an unknown sender kind", func(reg *world.Registry) {
			world.NewInput[ioScore](reg, "io.A", world.From(world.Senders(8)))
		}, world.ErrInvalidOption},
	}

	for _, name := range []string{"", "nodot", "io.", ".io", "io..A", "1io.A", "io.1A", "io.A-B", "io A.B", "io.Á"} {
		cases = append(cases, ioCase{"name " + name, func(reg *world.Registry) {
			world.NewVar[ioScore](reg, name)
		}, world.ErrInvalidName})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, _, err := ioTryNew(tc.build); !errors.Is(err, tc.want) {
				t.Errorf("New: err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRegistrationErrorsAreJoined(t *testing.T) {
	t.Parallel()

	_, _, err := ioTryNew(func(reg *world.Registry) {
		world.NewVar[ioScore](reg, "bad")
		world.NewVar[*ioPos](reg, "io.Ptr")
		world.NewTable[ioHit](reg, "io.Hit", world.PerWorld)
		world.NewEvent[ioNote](reg, "io.Hit")
	})

	wants := []error{world.ErrInvalidName, world.ErrInvalidType, world.ErrInvalidOption, world.ErrDuplicateName}
	for _, want := range wants {
		if !errors.Is(err, want) {
			t.Errorf("New: err = %v, want it to wrap %v", err, want)
		}
	}
}

func TestValidRegistrations(t *testing.T) {
	t.Parallel()

	w, _ := ioNew(t, func(reg *world.Registry) {
		world.NewTable[ioScore](reg, "io.Score", world.Owner)
		world.NewTable[ioPos](reg, "io.Pos", world.Private)
		world.NewVar[ioWithSlice](reg, "io.WithSlice", world.Public, world.PerWorld)
		world.NewVar[ioWithMap](reg, "io.WithMap")
		world.NewTimers[ioNested](reg, "io.Nested", world.PerWorld)
		world.NewEvent[ioArrOfSlices](reg, "io.ArrOfSlices")
		world.NewEvent[ioFixedSize](reg, "io.FixedSize")
		world.NewOutbox[ioTree](reg, "io.Tree")
		world.NewCommand[ioMove](reg, "io.Move")
		world.NewCommand[ioOrder](reg, "io.Order", world.From(world.Players|world.Shards|world.Host))
		world.NewInput[ioAdmin](reg, "io.Admin")
		world.NewInput[ioRelay](reg, "io.v2.Relay_1", world.From(world.Shards))
	})

	want := []world.SchemaEntry{
		{Name: "io.Score", Kind: world.KindTable, Type: reflect.TypeFor[ioScore](), Visibility: world.Owner},
		{Name: "io.Pos", Kind: world.KindTable, Type: reflect.TypeFor[ioPos]()},
		{
			Name: "io.WithSlice", Kind: world.KindVar, Type: reflect.TypeFor[ioWithSlice](), Visibility: world.Public,
			PerWorld: true, HasRefFields: true,
		},
		{Name: "io.WithMap", Kind: world.KindVar, Type: reflect.TypeFor[ioWithMap](), HasRefFields: true},
		{
			Name:         "io.Nested",
			Kind:         world.KindTimers,
			Type:         reflect.TypeFor[ioNested](),
			PerWorld:     true,
			HasRefFields: true,
		},
		{Name: "io.ArrOfSlices", Kind: world.KindEvent, Type: reflect.TypeFor[ioArrOfSlices](), HasRefFields: true},
		{Name: "io.FixedSize", Kind: world.KindEvent, Type: reflect.TypeFor[ioFixedSize]()},
		{Name: "io.Tree", Kind: world.KindOutbox, Type: reflect.TypeFor[ioTree](), PerWorld: true, HasRefFields: true},
		{Name: "io.Move", Kind: world.KindCommand, Type: reflect.TypeFor[ioMove](), Senders: world.Players},
		{
			Name: "io.Order", Kind: world.KindCommand, Type: reflect.TypeFor[ioOrder](),
			Senders: world.Players | world.Shards | world.Host,
		},
		{Name: "io.Admin", Kind: world.KindInput, Type: reflect.TypeFor[ioAdmin](), Senders: world.Host},
		{Name: "io.v2.Relay_1", Kind: world.KindInput, Type: reflect.TypeFor[ioRelay](), Senders: world.Shards},
	}

	schema := w.Schema()
	if len(schema) != len(want) {
		t.Fatalf("Schema has %d entries, want %d", len(schema), len(want))
	}

	type ioFields struct {
		name                   string
		kind                   world.Kind
		typ                    reflect.Type
		visibility             world.Visibility
		senders                world.Senders
		perWorld, hasRefFields bool
	}

	fields := func(e world.SchemaEntry) ioFields {
		return ioFields{e.Name, e.Kind, e.Type, e.Visibility, e.Senders, e.PerWorld, e.HasRefFields}
	}

	for i := range want {
		if got, wantFields := fields(schema[i]), fields(want[i]); got != wantFields {
			t.Errorf("schema[%d] = %+v, want %+v", i, got, wantFields)
		}
	}

	if !slices.EqualFunc(
		schema,
		w.View().Schema(),
		func(a, b world.SchemaEntry) bool { return fields(a) == fields(b) },
	) {
		t.Error("View().Schema() differs from Schema()")
	}
}
