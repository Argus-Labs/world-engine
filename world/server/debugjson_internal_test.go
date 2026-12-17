package server

import (
	stdjson "encoding/json"
	"math"
	"reflect"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
	"github.com/argus-labs/world-engine/world/fixed"
)

type renderInner struct {
	Name  string
	Score int32
}

type renderEverything struct {
	Flag     bool
	Small    int16
	Wide     int64
	Count    int
	Byte     uint8
	Big      uint64
	Entity   world.Entity
	Owner    world.Identity
	Fixed    fixed.Fixed
	Half     float32
	Ratio    float64
	NotANum  float64
	Up       float64
	Down     float32
	Text     string
	Blob     []byte
	Pair     [2]uint16
	Inner    renderInner
	List     world.List[renderInner]
	Lookup   world.Map[int64, string]
	ByName   world.Map[string, world.List[uint32]]
	Empty    world.List[int64]
	hidden   int
	EmptyMap world.Map[uint32, bool]
}

// TestAppendJSON: a value is rendered by the rules debug.proto documents, and the rendering is
// JSON that any reader parses, non-finite floats and 64-bit integers included.
func TestAppendJSON(t *testing.T) {
	t.Parallel()

	value := renderEverything{
		Flag: true, Small: -7, Wide: math.MinInt64, Count: 42, Byte: 255, Big: math.MaxUint64,
		Entity: world.Entity(3<<32 | 9), Owner: world.PlayerIdentity("ann"), Fixed: fixed.Fixed(1 << 40),
		Half: 0.5, Ratio: 1e-7, NotANum: math.NaN(), Up: math.Inf(1), Down: float32(math.Inf(-1)),
		Text: "quote \" and \n newline", Blob: []byte{0, 1, 2, 255}, Pair: [2]uint16{1, 2},
		Inner:  renderInner{Name: "in", Score: 3},
		List:   world.ListOf(renderInner{Name: "a", Score: 1}, renderInner{Name: "b", Score: 2}),
		hidden: 1,
	}
	value.Lookup.Set(20, "twenty")
	value.Lookup.Set(-3, "minus three")
	value.ByName.Set("x", world.ListOf[uint32](1, 2, 3))

	got, err := appendJSON(nil, reflect.ValueOf(value))
	require.NoError(t, err)

	want := `{"Flag":true,"Small":-7,"Wide":"-9223372036854775808","Count":"42","Byte":255,` +
		`"Big":"18446744073709551615","Entity":"12884901897","Owner":"p:ann","Fixed":"1099511627776",` +
		`"Half":0.5,"Ratio":1e-07,"NotANum":"NaN","Up":"Infinity","Down":"-Infinity",` +
		`"Text":"quote \" and \n newline","Blob":"AAEC/w==","Pair":[1,2],` +
		`"Inner":{"Name":"in","Score":3},` +
		`"List":[{"Name":"a","Score":1},{"Name":"b","Score":2}],` +
		`"Lookup":[{"key":"-3","value":"minus three"},{"key":"20","value":"twenty"}],` +
		`"ByName":[{"key":"x","value":[1,2,3]}],"Empty":[],"EmptyMap":[]}`
	assert.Equal(t, want, string(got))

	// It is JSON.
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(got, &parsed))
	assert.Len(t, parsed, reflect.TypeFor[renderEverything]().NumField()-1, "every exported field, and no other")
}

// TestAppendJSONRefusesWhatStateCannotHold: a kind no registered type may have is an error, not
// a guess.
func TestAppendJSONRefusesWhatStateCannotHold(t *testing.T) {
	t.Parallel()

	_, err := appendJSON(nil, reflect.ValueOf(struct{ Bad map[string]int }{}))
	require.ErrorContains(t, err, "Bad")

	_, err = appendJSON(nil, reflect.ValueOf(struct{ Bad chan int }{}))
	require.Error(t, err)

	got, err := appendJSON(nil, reflect.ValueOf(struct{ Nothing *int }{}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"Nothing":null}`, string(got))
}

// TestAppendStringMatchesStdlibEscaping verifies our zero-alloc JSON string escaper matches
// encoding/json on ASCII, control bytes, HTML characters, line separators, Unicode and invalid UTF-8.
func TestAppendStringMatchesStdlibEscaping(t *testing.T) {
	t.Parallel()

	inputs := []string{
		"",
		"plain ascii 123",
		`quote " and backslash \`,
		"line\nfeed\rcarriage\ttab\bback\fform\x00nul\x1fus",
		"<script>&</script>",
		"unicode: 日本語 🚀",
		"separators:\u2028and\u2029end",
		"invalid utf8: \xff\xfe\x80",
	}

	for _, in := range inputs {
		want, err := stdjson.Marshal(in)
		require.NoError(t, err)

		got := appendString(nil, in)
		assert.Equal(t, string(want), string(got), "input %q", in)
	}
}
