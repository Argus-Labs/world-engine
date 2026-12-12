package parity_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// runs are the recorded Rampage runs under testdata: <run>.jsonl.gz is the trace and <run>.gate the
// divergences known when the gate was last written. testdata/recorder/README.md has the commands
// that record them.
var runs = []string{"coop", "combat-commands", "dungeon", "arsenal"}

// gateEnv, set to "write", makes TestParity write each run's gate file from what it finds instead
// of checking it. It is for the lane that changes the port: rerun, read the diff of the gate.
const gateEnv = "PARITY_GATE"

// runEnv, set to the name of a run, makes TestParity replay that run alone.
const runEnv = "PARITY_RUN"

// logEnv, set to anything, makes TestParity log every divergence of the resynced replay, decoded.
const logEnv = "PARITY_LOG"

// judgedInPart is what a gate's summary calls the ticks in which a critical strike rolled
// differently, and unjudged what it called them when such a tick was not judged at all.
const (
	judgedInPart = "judged in part"
	unjudged     = "unjudged"
)

// outcome is one replay of a trace.
type outcome struct {
	ticks int
	// clean counts the ticks after which the port matched Rampage exactly.
	clean int
	// rolled counts the ticks judged in part, for a critical strike that rolled differently: what the
	// roll reaches is left out of the comparison (roll_test.go).
	rolled int
	found  []finding
}

func play(t *testing.T, tr *trace, adopt bool) outcome {
	t.Helper()

	o := newOracle(t, tr)
	o.adopt = adopt
	o.replay()

	ticks := len(tr.ticks) - 1

	return outcome{ticks: ticks, clean: ticks - len(o.dirty), rolled: len(o.rolls), found: o.found}
}

func (r outcome) first() string {
	if len(r.found) == 0 {
		return "no divergence"
	}

	return "first divergence at tick " + strconv.FormatUint(r.found[0].tick, 10)
}

func (r outcome) summary() string {
	return fmt.Sprintf("%d ticks, %d match exactly, %s", r.ticks, r.clean, r.first())
}

// TestParity replays every recorded run through the port, twice.
//
// The first replay never corrects the port: it gives Rampage's inputs and lets the port's state
// drift where it will. It says how far the port follows Rampage on its own. The second makes the
// port adopt Rampage's state after every tick, so each tick is judged alone: from Rampage's state,
// with Rampage's inputs, does the port's tick do what Rampage's did? Its findings are what the gate
// file lists, by tick and field. A divergence the gate does not list fails the test, and so does a
// listed one that no longer diverges.
func TestParity(t *testing.T) {
	for _, run := range runs {
		if only := os.Getenv(runEnv); only != "" && only != run {
			continue
		}

		t.Run(run, func(t *testing.T) {
			tr, err := loadTrace(filepath.Join("testdata", run+".jsonl.gz"))
			require.NoError(t, err)

			free := play(t, tr, false)
			sync := play(t, tr, true)

			t.Logf("%s, the port left to itself: %s", run, free.summary())
			t.Logf("%s, the port resynced after every tick: %s (%d of the other ticks judged in part, for "+
				"a critical strike roll)", run, sync.summary(), sync.rolled)

			for name, r := range map[string]outcome{"left to itself": free, "resynced": sync} {
				if len(r.found) > 0 {
					f := r.found[0]
					t.Logf("  %s, first divergence: tick %d, %s: %s", name, f.tick, f.key, f.text)
				}
			}

			if os.Getenv(logEnv) != "" {
				for _, f := range sync.found {
					t.Logf("  resynced, tick %d, %s (+%d): %s", f.tick, f.key, f.more, f.text)
				}
			}

			got := gateText(run, free, sync)
			path := filepath.Join("testdata", run+".gate")

			if os.Getenv(gateEnv) == "write" {
				require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
				t.Logf("wrote %s", path)

				return
			}

			want, err := os.ReadFile(path)
			require.NoError(t, err, "no gate file: run with %s=write to make one", gateEnv)

			checkGate(t, string(want), got, sync)
		})
	}
}

const gateHeader = `# Known divergences of the combat port from Rampage in the run %q.
#
# TestParity reads this file. The two lines below say how the replays went. Every line after them is
# one field and the ticks at which the port, resynced to Rampage after every tick, differed from
# Rampage on it. A divergence not listed here fails the test; so does a listed one that is gone.
# The ticks judged in part are those of the line "forced: critical strike roll": the roll is seeded
# with entity IDs, so its outcome and what the outcome reaches are not compared there, and the rest
# of the tick is. DIVERGENCES.md explains each field. To rewrite the file after a change to the port:
#
#   PARITY_GATE=write go test ./pkg/next/examples/rampage/combat/parity/ -run TestParity
`

// gateText is the gate file for what a run's two replays found.
func gateText(run string, free, sync outcome) string {
	var b strings.Builder

	fmt.Fprintf(&b, gateHeader, run)
	fmt.Fprintf(&b, "\nleft to itself: %s\n", free.summary())
	fmt.Fprintf(&b, "resynced: %s, %d ticks %s\n\n", sync.summary(), sync.rolled, judgedInPart)

	ticks := map[string][]uint64{}

	var keys []string

	for _, f := range sync.found {
		if ticks[f.key] == nil {
			keys = append(keys, f.key)
		}

		ticks[f.key] = append(ticks[f.key], f.tick)
	}

	for _, key := range keys {
		fmt.Fprintf(&b, "%s: %s\n", key, tickRanges(ticks[key]))
	}

	return b.String()
}

// tickRanges writes ascending ticks as numbers and ranges: "3 7-9 12".
func tickRanges(ticks []uint64) string {
	var parts []string

	for i := 0; i < len(ticks); {
		j := i
		for j+1 < len(ticks) && ticks[j+1] == ticks[j]+1 {
			j++
		}

		if j == i {
			parts = append(parts, strconv.FormatUint(ticks[i], 10))
		} else {
			parts = append(parts, strconv.FormatUint(ticks[i], 10)+"-"+strconv.FormatUint(ticks[j], 10))
		}

		i = j + 1
	}

	return strings.Join(parts, " ")
}

// gateLines reads a gate file: the lines about the replays, and the ticks of every listed field.
func gateLines(t *testing.T, text string) ([]string, map[string]map[uint64]bool) {
	t.Helper()

	var replays []string

	listed := map[string]map[uint64]bool{}

	for line := range strings.SplitSeq(text, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// A field's own name may hold a colon; the ticks follow the last one.
		at := strings.LastIndex(line, ": ")
		require.GreaterOrEqual(t, at, 0, "gate line %q", line)

		key, rest := line[:at], line[at+2:]

		if key == "left to itself" || key == "resynced" {
			// A gate written before roll ticks were judged in part calls them unjudged. The count is
			// of the same ticks, so such a gate still holds and need not be rewritten for the word.
			line = strings.Replace(line, " ticks "+unjudged, " ticks "+judgedInPart, 1)
			replays = append(replays, line)

			continue
		}

		listed[key] = map[uint64]bool{}

		for part := range strings.FieldsSeq(rest) {
			from, to, isRange := strings.Cut(part, "-")
			if !isRange {
				to = from
			}

			a, err := strconv.ParseUint(from, 10, 64)
			require.NoError(t, err, "gate line %q", line)

			b, err := strconv.ParseUint(to, 10, 64)
			require.NoError(t, err, "gate line %q", line)

			for tick := a; tick <= b; tick++ {
				listed[key][tick] = true
			}
		}
	}

	return replays, listed
}

// checkGate fails the test for every divergence the gate does not list and every listed one that
// did not happen.
func checkGate(t *testing.T, want, got string, sync outcome) {
	t.Helper()

	wantReplays, listed := gateLines(t, want)
	gotReplays, _ := gateLines(t, got)

	seen := map[string]map[uint64]bool{}
	unlisted := 0

	for _, f := range sync.found {
		if seen[f.key] == nil {
			seen[f.key] = map[uint64]bool{}
		}

		seen[f.key][f.tick] = true

		if listed[f.key][f.tick] {
			continue
		}

		if unlisted++; unlisted <= 10 { //nolint:mnd // enough to see what broke
			t.Errorf("unlisted divergence at tick %d, %s:\n    %s (and %d more under this field in the tick)",
				f.tick, f.key, f.text, f.more)
		}
	}

	if unlisted > 10 { //nolint:mnd // as above
		t.Errorf("%d unlisted divergences in all", unlisted)
	}

	for _, key := range slices.Sorted(func(yield func(string) bool) {
		for key := range listed {
			if !yield(key) {
				return
			}
		}
	}) {
		var stale []uint64

		for tick := range listed[key] {
			if !seen[key][tick] {
				stale = append(stale, tick)
			}
		}

		if len(stale) > 0 {
			slices.Sort(stale)
			t.Errorf("the gate lists %s at ticks %s, where the port no longer diverges", key, tickRanges(stale))
		}
	}

	if !slices.Equal(wantReplays, gotReplays) {
		t.Errorf("the replays went otherwise than the gate says:\n  gate %q\n  now  %q", wantReplays, gotReplays)
	}
}
