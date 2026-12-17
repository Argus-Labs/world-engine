package replay

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// counts is how the replay mode's summary says how each tick was checked.
const counts = `ticks=(\d+) verified=(\d+) reconstructed=(\d+) unverified=(\d+)`

// The lines the replay mode of a shard binary prints, which the server package documents and keeps
// stable. The journal directory can hold anything a path can, spaces included, so each line is
// matched whole and the directory is whatever stands between the fixed parts.
var (
	tickLine = regexp.MustCompile(`^tick=(\d+) digest=([0-9a-f]{16})$`)
	// The reasons are Go-quoted strings.
	openTailLine   = regexp.MustCompile(`^open tail tick=(\d+) reason=(".*")$`)
	divergenceLine = regexp.MustCompile(`^divergence tick=(\d+) want=([0-9a-f]{16}) got=([0-9a-f]{16}) reason=(".*")$`)
	checkedLine    = regexp.MustCompile(
		`^replay (ok|unverified) journal=(.*) from=(\d+) to=(\d+) ` + counts + ` digest=([0-9a-f]{16})$`,
	)
	// A range in which no tick reproduced: a journal with nothing to replay (ok), or a range
	// whose only tick is an open tail that aborted (unverified).
	emptyLine    = regexp.MustCompile(`^replay (ok|unverified) journal=(.*) ticks=0$`)
	divergedLine = regexp.MustCompile(
		`^replay diverged journal=(.*) from=(\d+) to=(\d+) ` + counts + ` first_divergence=(\d+)$`,
	)
)

// parse reads what the replay mode printed. It calls observe for every tick line, with the
// number of ticks seen so far, and returns the result the last line states. The result is nil
// when the output ends without one: the mode did not get as far as replaying.
//
// A line that is none of the mode's is skipped: a game is free to print from its systems. A
// summary the CLI does not read, which a binary built on another version of the host prints, is
// an error: read as no result, it would pass for a replay that never ran, and read loosely, an
// older "replay ok" would pass for one that verified every tick.
type parseState struct {
	result     *Result
	openTail   *OpenTail
	divergence *Divergence
	unread     string
	count      uint64
}

func (s *parseState) consumeLine(line string, observe func(tick uint64, digest string, count uint64)) {
	switch {
	case strings.HasPrefix(line, "tick="):
		if m := tickLine.FindStringSubmatch(line); m != nil {
			s.count++
			observe(number(m[1]), m[2], s.count)
		}
	case strings.HasPrefix(line, "open tail "):
		if m := openTailLine.FindStringSubmatch(line); m != nil {
			s.openTail = &OpenTail{Tick: number(m[1]), Reason: unquote(m[2])}
		}
	case strings.HasPrefix(line, "divergence "):
		if m := divergenceLine.FindStringSubmatch(line); m != nil {
			s.divergence = &Divergence{Tick: number(m[1]), Want: m[2], Got: m[3], Reason: unquote(m[4])}
		}
	case strings.HasPrefix(line, "replay "):
		if parsed, ok := parseSummaryLine(line); ok {
			s.result = parsed
		} else if isSummary(line) {
			s.unread = line
		}
	}
}

func parse(r io.Reader, observe func(tick uint64, digest string, count uint64)) (*Result, error) {
	var state parseState

	scanner := newScanner(r)
	for scanner.Scan() {
		state.consumeLine(scanner.Text(), observe)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read the replay's output: %w", err)
	}

	if state.result == nil {
		if state.unread != "" {
			return nil, fmt.Errorf("the shard's replay mode printed a result this CLI does not read (%q): "+
				"build the shard and the CLI from the same version of World Engine", state.unread)
		}

		return nil, nil //nolint:nilnil // no result and no error: the mode did not replay
	}

	// The lines before the verdict describe the range's open tail and the tick the verdict names.
	state.result.OpenTail = state.openTail

	if state.result.Outcome == OutcomeDiverged && state.divergence != nil &&
		state.divergence.Tick == state.result.Divergence.Tick {
		state.result.Divergence = state.divergence
	}

	return state.result, nil
}

func parseSummaryLine(line string) (*Result, bool) {
	if m := checkedLine.FindStringSubmatch(line); m != nil {
		return &Result{
			Outcome: m[1], Journal: m[2], From: number(m[3]), To: number(m[4]),
			Ticks: number(m[5]), Verified: number(m[6]), Reconstructed: number(m[7]), Unverified: number(m[8]),
			Digest: m[9],
		}, true
	}

	if m := emptyLine.FindStringSubmatch(line); m != nil {
		return &Result{Outcome: m[1], Journal: m[2]}, true
	}

	if m := divergedLine.FindStringSubmatch(line); m != nil {
		return &Result{
			Outcome: OutcomeDiverged, Journal: m[1], From: number(m[2]), To: number(m[3]),
			Ticks: number(m[4]), Verified: number(m[5]), Reconstructed: number(m[6]), Unverified: number(m[7]),
			Divergence: &Divergence{Tick: number(m[8])},
		}, true
	}

	return nil, false
}

// isSummary reports whether a line has the form of the replay mode's summary, whether or not this
// CLI reads it.
func isSummary(line string) bool {
	for _, verdict := range []string{OutcomeOK, OutcomeUnverified, OutcomeDiverged} {
		if strings.HasPrefix(line, "replay "+verdict+" journal=") {
			return true
		}
	}

	return false
}

// unquote reads a Go-quoted reason, and takes one that is not as it stands.
func unquote(quoted string) string {
	reason, err := strconv.Unquote(quoted)
	if err != nil {
		return quoted
	}

	return reason
}

// number parses digits a pattern matched. A number too large for a tick is not one the host
// prints, and reads as zero.
func number(digits string) uint64 {
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0
	}

	return n
}
