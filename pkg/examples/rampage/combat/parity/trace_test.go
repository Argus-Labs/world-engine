package parity_test

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// traceFormat is the only trace format this oracle reads. The recorder writes it in its header.
const traceFormat = "rampage-combat-trace/3"

// traceHeader is the first line of a trace.
type traceHeader struct {
	Format  string   `json:"format"`
	Run     string   `json:"run"`
	Ticks   uint64   `json:"ticks"`
	TickMS  int      `json:"tick_ms"`
	Systems []string `json:"systems"`
	Static  struct {
		Bleedout    []float64 `json:"bleedout"`
		FuseAbility string    `json:"fuse_ability"`
		Blast       map[string]struct {
			Ability  string `json:"ability"`
			Instance any    `json:"instance"`
		} `json:"blast"`
	} `json:"static"`
}

// traceTick is one recorded Rampage tick: its segments in the order the systems ran.
type traceTick struct {
	T   uint64     `json:"t"`
	Seg []traceSeg `json:"seg"`
}

// traceSeg is what one combat system did (P is its index in the header's Systems), or what the
// systems outside combat did between two combat systems (G is the index of the one that runs next).
// Q are the physics queries a combat system made, in order, each with the answer it got.
type traceSeg struct {
	P   *int     `json:"p"`
	G   *int     `json:"g"`
	Q   [][]any  `json:"q"`
	St  [][]any  `json:"st"`
	Se  [][]any  `json:"se"`
	Ev  [][]any  `json:"ev"`
	Cmd [][]any  `json:"cmd"`
	By  []string `json:"by"`
}

// trace is a whole recorded run.
type trace struct {
	header traceHeader
	ticks  []traceTick
}

func loadTrace(path string) (*trace, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	const maxLine = 64 << 20

	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 0, 1<<20), maxLine)

	tr := &trace{}

	for line := 0; sc.Scan(); line++ {
		dec := json.NewDecoder(strings.NewReader(sc.Text()))
		dec.UseNumber()

		if line == 0 {
			if err := dec.Decode(&tr.header); err != nil {
				return nil, fmt.Errorf("%s: header: %w", path, err)
			}

			if tr.header.Format != traceFormat {
				return nil, fmt.Errorf("%s: format %q, this oracle reads %q", path, tr.header.Format, traceFormat)
			}

			continue
		}

		var tick traceTick
		if err := dec.Decode(&tick); err != nil {
			return nil, fmt.Errorf("%s: line %d: %w", path, line+1, err)
		}

		tr.ticks = append(tr.ticks, tick)
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	return tr, nil
}

// rv is a raw recorded value with the path that led to it, for error messages. Its accessors panic
// on a value of another shape: a trace that does not look as the bridge expects must stop the
// replay, not feed the port a zero.
type rv struct {
	v    any
	path string
}

func raw(v any, path string) rv { return rv{v: v, path: path} }

func (r rv) fail(want string) {
	panic(fmt.Sprintf("trace value %s is %T (%v), want %s", r.path, r.v, r.v, want))
}

func (r rv) isNil() bool { return r.v == nil }

func (r rv) obj() map[string]any {
	m, ok := r.v.(map[string]any)
	if !ok {
		r.fail("an object")
	}

	return m
}

// get returns field key of an object. A missing field panics.
func (r rv) get(key string) rv {
	v, ok := r.obj()[key]
	if !ok {
		panic(fmt.Sprintf("trace value %s has no field %q", r.path, key))
	}

	return rv{v: v, path: r.path + "." + key}
}

// opt returns field key of an object, or a nil value when the object has none.
func (r rv) opt(key string) rv {
	return rv{v: r.obj()[key], path: r.path + "." + key}
}

func (r rv) has(key string) bool {
	_, ok := r.obj()[key]
	return ok
}

func (r rv) list() []rv {
	l, ok := r.v.([]any)
	if !ok {
		r.fail("a list")
	}

	out := make([]rv, len(l))
	for i, v := range l {
		out[i] = rv{v: v, path: r.path + "[" + strconv.Itoa(i) + "]"}
	}

	return out
}

func (r rv) boolean() bool {
	b, ok := r.v.(bool)
	if !ok {
		r.fail("a bool")
	}

	return b
}

// str returns a string. The recorder doubles a leading "~", which otherwise marks a typed value.
func (r rv) str() string {
	s, ok := r.v.(string)
	if !ok {
		r.fail("a string")
	}

	if strings.HasPrefix(s, "~~") {
		return s[1:]
	}

	if strings.HasPrefix(s, "~") {
		r.fail("a string, not a typed value")
	}

	return s
}

func (r rv) number() json.Number {
	n, ok := r.v.(json.Number)
	if !ok {
		r.fail("a number")
	}

	return n
}

func (r rv) i64() int64 {
	n, err := strconv.ParseInt(string(r.number()), 10, 64)
	if err != nil {
		r.fail("an integer")
	}

	return n
}

func (r rv) integer() int { return int(r.i64()) }

func (r rv) u64() uint64 {
	n, err := strconv.ParseUint(string(r.number()), 10, 64)
	if err != nil {
		r.fail("an unsigned integer")
	}

	return n
}

func (r rv) u32() uint32 {
	n, err := strconv.ParseUint(string(r.number()), 10, 32)
	if err != nil {
		r.fail("a 32-bit unsigned integer")
	}

	return uint32(n)
}

// f32 returns a value Rampage held as a float32: the recorder writes it as "~" and its shortest
// decimal form, which parses back to the same bits.
func (r rv) f32() float32 {
	s, ok := r.v.(string)
	if !ok || !strings.HasPrefix(s, "~") || strings.HasPrefix(s, "~~") {
		r.fail("a float32")
	}

	f, err := strconv.ParseFloat(s[1:], 32)
	if err != nil {
		r.fail("a float32")
	}

	return float32(f)
}

// f64 returns a value Rampage held as a float64: a JSON number in its shortest form, or "~d" and
// NaN or an infinity.
func (r rv) f64() float64 {
	if s, ok := r.v.(string); ok && strings.HasPrefix(s, "~d") {
		f, err := strconv.ParseFloat(s[2:], 64)
		if err != nil {
			r.fail("a float64")
		}

		return f
	}

	f, err := strconv.ParseFloat(string(r.number()), 64)
	if err != nil {
		r.fail("a float64")
	}

	return f
}

// widen returns a Rampage float32 as the float64 the port holds it in: the float32 widened, not its
// decimal form parsed again.
func (r rv) widen() float64 { return float64(r.f32()) }
