#!/usr/bin/env bash
# Measures the tick boundary of a shard at Tier S, at 20 Hz, with four clients over the real
# transport and a file journal that syncs every batch. Run it on a quiet machine, from anywhere in
# the repository:
#
#   pkg/examples/rampage/fullstack/tier_s.sh [rounds]
#
# Two worlds are measured, each for TICKS ticks a round:
#
#   gate    BenchmarkTierSHost of pkg/cardinal/host: combat's own benchmark world behind a
#           host (200 mobs that stand still, ten ability hits a tick from a link). This is the
#           world the 150 µs budget was set on. Its numbers are means over the measured ticks.
#   arena   BenchmarkTierS of this package: the example's shard as its binary runs it (200 mobs
#           that walk, four heroes that fight them). Its numbers are medians, with the mean and
#           the 99th percentile of the whole boundary.
#
# The boundary (host-ns, boundary-*) is the tick loop's work on a tick, from taking what the
# sessions received to its frames being queued. Two things are beside it: release-*, the loop's
# work when the journal has made ticks durable, and held-*, how long the replies to durable
# commands (the arena's Cast) waited for the journal, which is up to about a tick interval and a
# sync: a tick's commit record goes to storage with the next tick's record. The gate world has no
# sessions and so no held-*. A revision from before anything was held has neither; one from before
# only durable replies were held measured, as held-*, how long a tick's frames waited.
#
# Every line has the load average of the moment before it beside it: a number taken under load is
# not a number.
#
# Environment:
#   CORES    processors to pin to (default 0-5; on this machine 14-15 are low-power cores)
#   TICKS    measured ticks per run (default 600, which is 30 s at 20 Hz, after the warm-up)
#   BEFORE   a directory with host-before.test and fullstack-before.test, test binaries of another
#            revision built with `go test -c`: each round then runs them too, interleaved, so
#            that the two revisions are compared under the same load
#   RAMPAGE_FULLSTACK_JOURNAL  a directory for the arena world's journal (default: the temporary
#            directory). A sync is free on a file system that is memory: the type is printed.
set -euo pipefail

rounds="${1:-5}"
cores="${CORES:-0-5}"
ticks="${TICKS:-600}"

root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
cd "$root"

work="$(mktemp -d "${TMPDIR:-/var/tmp}/tier-s-XXXXXX")"
trap 'rm -rf "$work"' EXIT

echo "# $(date -u +%Y-%m-%dT%H:%M:%SZ) $(git rev-parse --short HEAD) $(uname -sr), $(nproc) processors, pinned to $cores"
echo "# go: $(go version)"

journal="${RAMPAGE_FULLSTACK_JOURNAL:-${TMPDIR:-/tmp}}"
echo "# journal directory: $journal ($(stat -f -c %T "$journal"))"
echo "# load average at the start: $(cut -d' ' -f1-3 /proc/loadavg)"

go test -c -o "$work/host-after.test" ./pkg/cardinal/host
go test -c -o "$work/fullstack-after.test" ./pkg/examples/rampage/fullstack

# The same memory cap the lanes run their tests under, where the machine has it.
cap=()
if command -v systemd-run >/dev/null 2>&1; then
	cap=(systemd-run --user --scope -q -p MemoryMax=6G -p MemorySwapMax=0 --)
fi

# run <label> <binary> <benchmark> <metric>...
# prints one line: the label, the load average, and the named metrics of the benchmark's result.
run() {
	local label="$1" binary="$2" bench="$3"
	shift 3

	local load out line
	load="$(cut -d' ' -f1 /proc/loadavg)"
	out="$("${cap[@]}" taskset -c "$cores" "$binary" -test.run '^$' -test.bench "$bench" \
		-test.benchtime "${ticks}x" -test.timeout 30m 2>&1 || true)"
	line="$(grep '^Benchmark.*ns/op' <<<"$out" || true)"

	# A run that failed has no result line: what it said instead is shown, so that a failure is
	# never a number that is quietly missing.
	if [ -z "$line" ]; then
		printf '%-14s load=%-6s FAILED\n' "$label" "$load"
		tail -n 40 <<<"$out" | sed 's/^/#   /'
		return
	fi

	printf '%-14s load=%-6s' "$label" "$load"

	local metric
	for metric in "$@"; do
		printf ' %s=%s' "$metric" "$(awk -v m="$metric" '{ for (i = 2; i < NF; i++) if ($(i + 1) == m) printf "%.0f", $i }' <<<"$line")"
	done

	printf '\n'
}

gate=(host-ns/op tick-ns/op admit-ns/op journal-ns/op build-ns/op write-ns/op release-ns/op held-ns/op
	cpu-ns/op allocs/op)
arena=(boundary-p50-ns boundary-ns/op boundary-p99-ns tick-p50-ns admit-p50-ns journal-p50-ns
	build-p50-ns write-p50-ns release-ns/op release-p50-ns held-p50-ns held-p99-ns held-max-ns
	cpu-ns/op allocs/op frame-B/op cmds/op mobs)

for round in $(seq 1 "$rounds"); do
	echo "# round $round"

	if [ -n "${BEFORE:-}" ]; then
		run "gate before" "$BEFORE/host-before.test" 'TierSHost/20Hz' "${gate[@]}"
	fi

	run "gate" "$work/host-after.test" 'TierSHost/20Hz' "${gate[@]}"

	if [ -n "${BEFORE:-}" ]; then
		run "arena before" "$BEFORE/fullstack-before.test" 'TierS/20Hz' "${arena[@]}"
	fi

	run "arena" "$work/fullstack-after.test" 'TierS/20Hz' "${arena[@]}"
done

echo "# load average at the end: $(cut -d' ' -f1-3 /proc/loadavg)"
