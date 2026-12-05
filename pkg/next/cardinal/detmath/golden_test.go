package detmath_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/detmath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The golden tables are the cross-architecture contract of this package. Each file under
// testdata/golden holds the bit patterns of a sweep of inputs and of the outputs they must
// produce. The same files are checked on amd64, on amd64 built with GOAMD64=v3 and on arm64:
//
//	go test ./pkg/next/cardinal/detmath/
//	GOAMD64=v3 go test ./pkg/next/cardinal/detmath/
//	GOARCH=arm64 go test ./pkg/next/cardinal/detmath/     (runs under qemu-user on an amd64 host)
//
// TestGoldenTables reads the inputs from the files, so a target cannot agree with itself by
// regenerating them. TestGoldenDense hashes the outputs of a much larger sweep against a
// checked-in digest. After an intended change, rewrite both with:
//
//	go test ./pkg/next/cardinal/detmath/ -run 'TestGolden' -update

var update = flag.Bool("update", false, "rewrite the golden tables under testdata/golden")

const (
	goldenDir   = "testdata/golden"
	denseFile   = "dense.txt"
	denseCount  = 1 << 18
	tableRandom = 512
)

// goldenTable describes one golden file. A record is a row of 64-bit words: the inputs, then the
// outputs.
type goldenTable struct {
	name    string
	columns string
	// inputs is the checked-in sweep, one row of input words per record.
	inputs func() [][]uint64
	// dense returns one row of input words for the hashed sweep.
	dense func(rng *splitMix) []uint64
	// eval returns the output words for one row of inputs.
	eval func(in []uint64) []uint64
	// std returns what package math returns for the same row, for the functions that are ports
	// of pure-Go standard library code. It is nil for the others.
	std func(in []uint64) []uint64
}

func bitsOf(x float64) uint64   { return math.Float64bits(x) }
func floatOf(b uint64) float64  { return math.Float64frombits(b) }
func signedWord(n int64) uint64 { return uint64(n) }

func unaryRows(inputs []float64) [][]uint64 {
	rows := make([][]uint64, 0, len(inputs))
	for _, x := range inputs {
		rows = append(rows, []uint64{bitsOf(x)})
	}

	return rows
}

func pairRows(pairs [][2]float64) [][]uint64 {
	rows := make([][]uint64, 0, len(pairs))
	for _, p := range pairs {
		rows = append(rows, []uint64{bitsOf(p[0]), bitsOf(p[1])})
	}

	return rows
}

// denseFloat draws from the natural range of a function most of the time and from all bit
// patterns the rest.
func denseFloat(rng *splitMix, loExp, hiExp int) float64 {
	if rng.next()%8 == 0 {
		return rng.anyBits()
	}

	return rng.float(loExp, hiExp)
}

func goldenTables() []goldenTable {
	return []goldenTable{
		{
			// The dense sweep puts a quarter of its arguments past 2^29, where the reduction changes.
			name:    "sincos",
			columns: "x, Sin(x), Cos(x)",
			inputs:  func() [][]uint64 { return unaryRows(angleInputs(tableRandom)) },
			dense:   func(rng *splitMix) []uint64 { return []uint64{bitsOf(denseFloat(rng, -30, 40))} },
			eval: func(in []uint64) []uint64 {
				x := floatOf(in[0])

				return []uint64{bitsOf(detmath.Sin(x)), bitsOf(detmath.Cos(x))}
			},
			std: func(in []uint64) []uint64 {
				x := floatOf(in[0])

				return []uint64{bitsOf(math.Sin(x)), bitsOf(math.Cos(x))}
			},
		},
		{
			name:    "tan",
			columns: "x, Tan(x)",
			inputs:  func() [][]uint64 { return unaryRows(angleInputs(tableRandom)) },
			dense:   func(rng *splitMix) []uint64 { return []uint64{bitsOf(denseFloat(rng, -30, 40))} },
			eval:    func(in []uint64) []uint64 { return []uint64{bitsOf(detmath.Tan(floatOf(in[0])))} },
			std:     func(in []uint64) []uint64 { return []uint64{bitsOf(math.Tan(floatOf(in[0])))} },
		},
		{
			name:    "atan",
			columns: "x, Atan(x)",
			inputs:  func() [][]uint64 { return unaryRows(atanInputs(tableRandom)) },
			dense:   func(rng *splitMix) []uint64 { return []uint64{bitsOf(denseFloat(rng, -40, 40))} },
			eval:    func(in []uint64) []uint64 { return []uint64{bitsOf(detmath.Atan(floatOf(in[0])))} },
			std:     func(in []uint64) []uint64 { return []uint64{bitsOf(math.Atan(floatOf(in[0])))} },
		},
		{
			name:    "atan2",
			columns: "y, x, Atan2(y, x)",
			inputs:  func() [][]uint64 { return pairRows(pairInputs(tableRandom)) },
			dense: func(rng *splitMix) []uint64 {
				return []uint64{bitsOf(denseFloat(rng, -12, 12)), bitsOf(denseFloat(rng, -12, 12))}
			},
			eval: func(in []uint64) []uint64 {
				return []uint64{bitsOf(detmath.Atan2(floatOf(in[0]), floatOf(in[1])))}
			},
			std: func(in []uint64) []uint64 {
				return []uint64{bitsOf(math.Atan2(floatOf(in[0]), floatOf(in[1])))}
			},
		},
		{
			name:    "hypot",
			columns: "p, q, Hypot(p, q)",
			inputs:  func() [][]uint64 { return pairRows(pairInputs(tableRandom)) },
			dense: func(rng *splitMix) []uint64 {
				return []uint64{bitsOf(denseFloat(rng, -40, 40)), bitsOf(denseFloat(rng, -40, 40))}
			},
			eval: func(in []uint64) []uint64 {
				return []uint64{bitsOf(detmath.Hypot(floatOf(in[0]), floatOf(in[1])))}
			},
		},
		{
			name:    "exp",
			columns: "x, Exp(x)",
			inputs:  func() [][]uint64 { return unaryRows(expInputs(tableRandom)) },
			dense:   func(rng *splitMix) []uint64 { return []uint64{bitsOf(denseFloat(rng, -30, 9))} },
			eval:    func(in []uint64) []uint64 { return []uint64{bitsOf(detmath.Exp(floatOf(in[0])))} },
		},
		{
			name:    "log",
			columns: "x, Log(x)",
			inputs:  func() [][]uint64 { return unaryRows(logInputs(tableRandom)) },
			dense: func(rng *splitMix) []uint64 {
				return []uint64{bitsOf(math.Abs(denseFloat(rng, -1022, 1023)))}
			},
			eval: func(in []uint64) []uint64 { return []uint64{bitsOf(detmath.Log(floatOf(in[0])))} },
		},
		{
			name:    "powint",
			columns: "x, n (as a two's-complement word), PowInt(x, n)",
			inputs: func() [][]uint64 {
				sweep := powInputs(tableRandom)
				rows := make([][]uint64, 0, len(sweep))

				for _, in := range sweep {
					rows = append(rows, []uint64{bitsOf(in.x), signedWord(int64(in.n))})
				}

				return rows
			},
			dense: func(rng *splitMix) []uint64 {
				return []uint64{bitsOf(denseFloat(rng, -4, 4)), signedWord(int64(rng.between(-80, 80)))}
			},
			eval: func(in []uint64) []uint64 {
				return []uint64{bitsOf(detmath.PowInt(floatOf(in[0]), int(int64(in[1]))))}
			},
		},
		{
			name:    "toint",
			columns: "x, ToInt64(x), ToInt32(x), ToUint64(x), ToUint32(x) (integers as two's-complement words)",
			inputs:  func() [][]uint64 { return unaryRows(conversionInputs(tableRandom)) },
			dense:   func(rng *splitMix) []uint64 { return []uint64{bitsOf(denseFloat(rng, -3, 70))} },
			eval: func(in []uint64) []uint64 {
				x := floatOf(in[0])

				return []uint64{
					signedWord(detmath.ToInt64(x)), signedWord(int64(detmath.ToInt32(x))),
					detmath.ToUint64(x), uint64(detmath.ToUint32(x)),
				}
			},
		},
		{
			name:    "canonical",
			columns: "x, Canonical(x), Canonical32 of the float32 in the high half of x",
			inputs:  func() [][]uint64 { return unaryRows(nanSweep(tableRandom)) },
			dense: func(rng *splitMix) []uint64 {
				bits := rng.next()
				if bits&1 == 0 {
					bits |= 0x7FF << 52
				}

				return []uint64{bits}
			},
			eval: func(in []uint64) []uint64 {
				narrow := detmath.Canonical32(math.Float32frombits(uint32(in[0] >> 32)))

				return []uint64{bitsOf(detmath.Canonical(floatOf(in[0]))), uint64(math.Float32bits(narrow))}
			},
		},
	}
}

func formatRow(words []uint64) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = fmt.Sprintf("%016x", w)
	}

	return strings.Join(parts, " ")
}

func (g goldenTable) path() string { return filepath.Join(goldenDir, g.name+".txt") }

// write regenerates the table from the sweep.
func (g goldenTable) write(t *testing.T) {
	t.Helper()

	var b strings.Builder

	fmt.Fprintf(&b, "# detmath golden table: %s\n", g.columns)
	b.WriteString("# Every word is the hexadecimal bit pattern of a float64 or of a 64-bit integer.\n")
	b.WriteString("# Regenerate: go test ./pkg/next/cardinal/detmath/ -run TestGolden -update\n")

	for _, in := range g.inputs() {
		b.WriteString(formatRow(append(in, g.eval(in)...)))
		b.WriteByte('\n')
	}

	require.NoError(t, os.MkdirAll(goldenDir, 0o755))
	require.NoError(t, os.WriteFile(g.path(), []byte(b.String()), 0o644))
}

// read returns the rows of the checked-in table.
func (g goldenTable) read(t *testing.T) [][]uint64 {
	t.Helper()

	file, err := os.Open(g.path())
	require.NoError(t, err, "missing golden table; run the tests with -update")

	defer file.Close()

	var rows [][]uint64

	sc := bufio.NewScanner(file)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		var row []uint64

		for field := range strings.FieldsSeq(line) {
			word, parseErr := strconv.ParseUint(field, 16, 64)
			require.NoError(t, parseErr, "%s: bad word %q", g.path(), field)

			row = append(row, word)
		}

		rows = append(rows, row)
	}

	require.NoError(t, sc.Err())

	return rows
}

// TestGoldenTables evaluates every function on the inputs stored in its table and requires the
// stored output bits. The inputs come from the file, never from this target's arithmetic.
func TestGoldenTables(t *testing.T) {
	t.Parallel()

	for _, table := range goldenTables() {
		t.Run(table.name, func(t *testing.T) {
			t.Parallel()

			if *update {
				table.write(t)
			}

			rows := table.read(t)
			sweep := table.inputs()

			require.Len(t, rows, len(sweep), "the table is stale: it does not hold the current sweep")

			mismatches := 0

			for i, row := range rows {
				inputs := len(sweep[i])
				require.Equal(t, sweep[i], row[:inputs],
					"row %d: the sweep regenerated on this target differs from the checked-in inputs", i)

				got := table.eval(row[:inputs])
				if assert.ObjectsAreEqual(row[inputs:], got) {
					continue
				}

				mismatches++
				if mismatches <= 10 {
					t.Errorf("row %d: %s(%s) = %s, want %s",
						i, table.name, formatRow(row[:inputs]), formatRow(got), formatRow(row[inputs:]))
				}
			}

			require.Zero(t, mismatches, "%d of %d rows differ from the golden table", mismatches, len(rows))
			t.Logf("%s: %d rows identical", table.name, len(rows))
		})
	}
}

// eachDense calls visit with every row of input words of the table's large sweep.
func (g goldenTable) eachDense(visit func(in []uint64)) {
	rng := &splitMix{state: 0xDE45E ^ uint64(len(g.name))<<32 ^ uint64(g.name[0])}

	for range denseCount {
		visit(g.dense(rng))
	}
}

// denseDigest hashes the outputs of the table's large sweep.
func (g goldenTable) denseDigest() string {
	hash := sha256.New()

	var word [8]byte

	g.eachDense(func(in []uint64) {
		for _, out := range g.eval(in) {
			binary.LittleEndian.PutUint64(word[:], out)
			hash.Write(word[:])
		}
	})

	return hex.EncodeToString(hash.Sum(nil))
}

// TestGoldenDense checks a sweep too large to store row by row: 262,144 inputs per function,
// generated with integer arithmetic so they are the same on every target, with the SHA-256 of all
// output bits compared against the checked-in digest.
func TestGoldenDense(t *testing.T) {
	t.Parallel()

	path := filepath.Join(goldenDir, denseFile)
	tables := goldenTables()
	digests := make([]string, len(tables))

	for i, table := range tables {
		digests[i] = table.denseDigest()
	}

	if *update {
		var b strings.Builder

		fmt.Fprintf(&b, "# detmath dense sweep: function, inputs, SHA-256 of the output words (little-endian)\n")

		for i, table := range tables {
			fmt.Fprintf(&b, "%s %d %s\n", table.name, denseCount, digests[i])
		}

		require.NoError(t, os.MkdirAll(goldenDir, 0o755))
		require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
	}

	raw, err := os.ReadFile(path)
	require.NoError(t, err, "missing dense digests; run the tests with -update")

	want := map[string]string{}

	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) != 3 || strings.HasPrefix(line, "#") {
			continue
		}

		require.Equal(t, strconv.Itoa(denseCount), fields[1], "%s: sweep size changed; regenerate", fields[0])

		want[fields[0]] = fields[2]
	}

	require.Len(t, want, len(tables))

	for i, table := range tables {
		assert.Equal(t, want[table.name], digests[i], "%s: dense sweep differs from the golden digest", table.name)
	}
}
