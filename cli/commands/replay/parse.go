package replay

import (
	"io"
	"regexp"
	"strconv"

	"github.com/rotisserie/eris"
)

// The lines the replay mode of a shard binary prints, which the host package documents and keeps
// stable. The journal directory can hold anything a path can, spaces included, so each line is
// matched whole and the directory is whatever stands between the fixed parts.
var (
	tickLine = regexp.MustCompile(`^tick=(\d+) digest=([0-9a-f]{16})$`)
	// The reason is a Go-quoted string.
	divergenceLine = regexp.MustCompile(`^divergence tick=(\d+) want=([0-9a-f]{16}) got=([0-9a-f]{16}) reason=(".*")$`)
	okLine         = regexp.MustCompile(
		`^replay ok journal=(.*) from=(\d+) to=(\d+) ticks=(\d+) digest=([0-9a-f]{16})$`,
	)
	emptyLine    = regexp.MustCompile(`^replay ok journal=(.*) ticks=0$`)
	divergedLine = regexp.MustCompile(
		`^replay diverged journal=(.*) from=(\d+) to=(\d+) ticks=(\d+) first_divergence=(\d+)$`,
	)
)

// parse reads what the replay mode printed. It calls observe for every tick line, with the
// number of ticks seen so far, and returns the result the last line states. The result is nil
// when the output ends without one: the mode did not get as far as replaying.
//
// A line that is none of the mode's is skipped: a game is free to print from its systems.
func parse(r io.Reader, observe func(tick uint64, digest string, count uint64)) (*Result, error) {
	var (
		result     *Result
		divergence *Divergence
		count      uint64
	)

	scanner := newScanner(r)
	for scanner.Scan() {
		line := scanner.Text()

		switch {
		case tickLine.MatchString(line):
			m := tickLine.FindStringSubmatch(line)
			count++

			observe(number(m[1]), m[2], count)
		case divergenceLine.MatchString(line):
			m := divergenceLine.FindStringSubmatch(line)

			reason, err := strconv.Unquote(m[4])
			if err != nil {
				reason = m[4]
			}

			divergence = &Divergence{Tick: number(m[1]), Want: m[2], Got: m[3], Reason: reason}
		case okLine.MatchString(line):
			m := okLine.FindStringSubmatch(line)
			result = &Result{Journal: m[1], From: number(m[2]), To: number(m[3]), Ticks: number(m[4]), Digest: m[5]}
		case emptyLine.MatchString(line):
			m := emptyLine.FindStringSubmatch(line)
			result = &Result{Journal: m[1]}
		case divergedLine.MatchString(line):
			m := divergedLine.FindStringSubmatch(line)

			result = &Result{
				Journal: m[1], From: number(m[2]), To: number(m[3]), Ticks: number(m[4]),
				Diverged: true, Divergence: &Divergence{Tick: number(m[5])},
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, eris.Wrap(err, "read the replay's output")
	}

	if result == nil || !result.Diverged {
		return result, nil
	}

	// The line before the verdict describes the tick the verdict names.
	if divergence != nil && divergence.Tick == result.Divergence.Tick {
		result.Divergence = divergence
	}

	return result, nil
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
