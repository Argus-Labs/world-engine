package parity_test

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/examples/rampage/combat"
)

// diffLine is one field on which two values of a port type differ.
type diffLine struct {
	// key names the field without the entity or the place in a list: "DoT.DamagePerTick".
	key string
	// path names it with them: "DoT#82.DamagePerTick".
	path string
	want string
	got  string
}

var (
	entityType = reflect.TypeFor[cardinal.Entity]()
	kitType    = reflect.TypeFor[combat.AbilityKit]()
)

// maskedFields are the fields the comparison leaves out, by key: fields of a port type that
// Rampage's counterpart does not carry. BOUNDARY.md gives the reason for each.
//
// A damage event and a DoT carry, in Rampage, a kill trigger: the ability's OnKill and OnCrit hooks,
// and nothing at all unless the ability has one of the two (kill_trigger_snapshot.go:56). The port
// carries the ability's whole kit. What both act on after damage is OnKill and OnCrit, and those two
// lists are compared; the rest of the kit is not.
var maskedFields = func() map[string]bool {
	masked := map[string]bool{"ApplyDamageSignal.HasKit": true}

	for _, carrier := range []string{"ApplyDamageSignal", "DoT"} {
		for _, field := range []string{
			"AbilityID", "Crit", "OnProjectileHit", "OnMeleeHit", "OnStackThreshold", "OnCast",
		} {
			masked[carrier+".Kit."+field] = true
		}
	}

	return masked
}()

// keepMasked returns want with every masked field taken from got. When the port adopts a row of
// Rampage's, the fields Rampage does not carry stay as the port had them.
func keepMasked(name string, want, got any) any {
	out := reflect.New(reflect.TypeOf(want)).Elem()
	out.Set(reflect.ValueOf(want))
	copyMasked(name, out, reflect.ValueOf(got))

	return out.Interface()
}

func copyMasked(key string, into, from reflect.Value) {
	if maskedFields[key] {
		into.Set(from)

		return
	}

	t := into.Type()
	if t.Kind() != reflect.Struct || isList(t) {
		return
	}

	for i := range t.NumField() {
		copyMasked(key+"."+t.Field(i).Name, into.Field(i), from.Field(i))
	}
}

// narrowedFields are the float64 fields of the port that stand for a float32 in Rampage, by key.
// The port's value is rounded to float32 before the two are compared: Rampage sends a VFX's place
// as float32 coordinates, the port as the float64 position it holds.
var narrowedFields = map[string]bool{
	"VFXSpawned.Pos.X": true, "VFXSpawned.Pos.Y": true, "VFXSpawned.Pos.Altitude": true,
}

// firstIndexedEntity is the smallest value of a port entity whose index is not 0. An entity is its
// index in the high 32 bits and its generation in the low.
const firstIndexedEntity = 1 << 32

// readEntities rewrites a string the port built from its own entity values into the string Rampage
// would have built from its entity IDs: every number between underscores that is the value of a
// port entity the oracle knows becomes that entity's Rampage ID. Both sides build IDs for effects
// and events out of entity numbers ("hp_<tick>_<seq>_<entity>", "burning_<entity>"), and an entity
// has a different number on each side, so the strings cannot be equal as they are. A number below
// 2^32 is left alone: it is a tick or a count, and only the first entity ever spawned is that small.
func (o *oracle) readEntities(s string) string {
	tokens := strings.Split(s, "_")
	for i, token := range tokens {
		n, err := strconv.ParseUint(token, 10, 64)
		if err != nil || n < firstIndexedEntity {
			continue
		}

		if id, ok := o.back[cardinal.Entity(n)]; ok {
			tokens[i] = strconv.FormatUint(uint64(id), 10)
		}
	}

	return strings.Join(tokens, "_")
}

// isList reports whether t is a cardinal.List, which is a struct whose fields say how the items are
// stored and not what they are.
func isList(t reflect.Type) bool {
	return t.Kind() == reflect.Struct && strings.HasPrefix(t.Name(), "Slice[") &&
		strings.HasSuffix(t.PkgPath(), "/immutable")
}

func listItems(v reflect.Value) []reflect.Value {
	n := int(v.MethodByName("Len").Call(nil)[0].Int())
	at := v.MethodByName("At")
	out := make([]reflect.Value, n)

	for i := range n {
		out[i] = at.Call([]reflect.Value{reflect.ValueOf(i)})[0]
	}

	return out
}

// rawOf names a port entity by the Rampage ID it stands for. Two port entities that stand for the
// same Rampage ID compare equal: Rampage reuses an ID as soon as it is free, so a reference Rampage
// holds to a dead entity and the port's reference to its own dead entity are the same reference.
func (o *oracle) rawOf(e cardinal.Entity) string {
	if e.IsZero() {
		return "#0"
	}

	if raw, ok := o.back[e]; ok {
		return "#" + strconv.FormatUint(uint64(raw), 10)
	}

	return "?" + e.String()
}

// forgottenID is the ID Rampage writes over a queued hook's reference to an entity that has died
// (spawnserial.Gone), so that the reference cannot land on whatever entity is given the ID next.
const forgottenID = math.MaxUint32

// forgot reports whether theirs is Rampage's forgotten reference and ours a dead entity of the
// port. The port's entity values are never handed to another entity, so the port keeps a reference
// to a dead entity as it is; a lookup through either finds nothing.
func (o *oracle) forgot(theirs, ours cardinal.Entity) bool {
	return !theirs.IsZero() && theirs == o.forgotten && !ours.IsZero() && !o.alive(ours)
}

func sameFloat(a, b float64) bool {
	if math.IsNaN(a) && math.IsNaN(b) {
		return true
	}

	return math.Float64bits(a) == math.Float64bits(b)
}

func floatText(v reflect.Value) string {
	bits := 64
	if v.Kind() == reflect.Float32 {
		bits = 32
	}

	return strconv.FormatFloat(v.Float(), 'g', -1, bits)
}

// diff appends every field on which want and got, two values of one port type, differ. Floats are
// compared bit for bit, entities by the Rampage ID they stand for, lists item by item.
func (o *oracle) diff(key, path string, want, got reflect.Value, out *[]diffLine) {
	if maskedFields[key] {
		return
	}

	t := want.Type()

	switch {
	case t == entityType:
		theirs, ours := cardinal.Entity(want.Uint()), cardinal.Entity(got.Uint())

		a, b := o.rawOf(theirs), o.rawOf(ours)
		if a != b && !o.forgot(theirs, ours) {
			*out = append(*out, diffLine{key: key, path: path, want: a, got: b})
		}
	case isList(t):
		a, b := listItems(want), listItems(got)
		if len(a) != len(b) {
			*out = append(*out, diffLine{
				key: key + " (count)", path: path,
				want: strconv.Itoa(len(a)) + " " + o.renderAll(a), got: strconv.Itoa(len(b)) + " " + o.renderAll(b),
			})

			return
		}

		for i := range a {
			o.diff(key, path+"["+strconv.Itoa(i)+"]", a[i], b[i], out)
		}
	case t.Kind() == reflect.Struct:
		for i := range t.NumField() {
			name := t.Field(i).Name
			o.diff(key+"."+name, path+"."+name, want.Field(i), got.Field(i), out)
		}
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		a, b := want.Float(), got.Float()
		if narrowedFields[key] {
			b = float64(float32(b))
		}

		if !sameFloat(a, b) {
			*out = append(*out, diffLine{key: key, path: path, want: floatText(want), got: floatText(got)})
		}
	case t.Kind() == reflect.String:
		a, b := want.String(), got.String()
		if a != b {
			b = o.readEntities(b)
		}

		if a != b {
			*out = append(*out, diffLine{key: key, path: path, want: strconv.Quote(a), got: strconv.Quote(b)})
		}
	default:
		if want.Interface() != got.Interface() {
			*out = append(*out, diffLine{
				key: key, path: path, want: fmt.Sprint(want.Interface()), got: fmt.Sprint(got.Interface()),
			})
		}
	}
}

// differ returns the fields on which two values of one port type differ.
func (o *oracle) differ(name, path string, want, got any) []diffLine {
	if reflect.DeepEqual(want, got) {
		return nil
	}

	var out []diffLine

	o.diff(name, path, reflect.ValueOf(want), reflect.ValueOf(got), &out)

	return out
}

// render writes a value of a port type for a person to read: fields that are zero left out,
// entities by their Rampage ID, an ability's hooks by the ability's name.
func (o *oracle) render(v reflect.Value) string {
	t := v.Type()

	switch {
	case t == entityType:
		return o.rawOf(cardinal.Entity(v.Uint()))
	case t == kitType:
		return "<" + v.FieldByName("AbilityID").String() + ">"
	case isList(t):
		return o.renderAll(listItems(v))
	case t.Kind() == reflect.Struct:
		var parts []string

		for i := range t.NumField() {
			if f := v.Field(i); !f.IsZero() {
				parts = append(parts, t.Field(i).Name+":"+o.render(f))
			}
		}

		return "{" + strings.Join(parts, " ") + "}"
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		return floatText(v)
	case t.Kind() == reflect.String:
		return strconv.Quote(v.String())
	}

	return fmt.Sprint(v.Interface())
}

func (o *oracle) renderAll(items []reflect.Value) string {
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = o.render(item)
	}

	return "[" + strings.Join(parts, " ") + "]"
}

func (o *oracle) show(v any) string { return o.render(reflect.ValueOf(v)) }
