#!/bin/sh
# perf-bench.sh runs FRG's reproducible Go benchmark suite and (optionally)
# checks for performance regressions against a recorded baseline JSON.
#
# Usage:
#   scripts/perf-bench.sh
#   BASELINE=docs/perf-baselines/linux-amd64.json scripts/perf-bench.sh
#   WRITE_BASELINE=docs/perf-baselines/linux-amd64.json scripts/perf-bench.sh
#
# Settings (environment variables):
#   COUNT=3             samples per benchmark (median is used)
#   BENCHTIME=500ms     duration per sample
#   BENCH_FILTER=.      regexp passed to -bench
#   PACKAGES            override benchmark packages
#   OUT                 file to save raw go test benchmark output
#   REPORT              file to save markdown comparison report
#   BASELINE            baseline JSON file to compare against
#   WRITE_BASELINE      write a new baseline JSON file
#   FRG_PERF_MODE       advisory | allocs (default) | strict
#   RUN_LEAK_TEST=0     set to 1 to also run TestNoResourceLeaks
set -eu

COUNT=${COUNT:-3}
BENCHTIME=${BENCHTIME:-500ms}
BENCH_FILTER=${BENCH_FILTER:-.}
PACKAGES=${PACKAGES:-"./internal/forge ./internal/store ./internal/web ./internal/webui ./internal/e2e"}
RUN_LEAK_TEST=${RUN_LEAK_TEST:-0}

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

tmp_out=""
if [ -n "${OUT:-}" ]; then
	bench_out="$OUT"
else
	tmp_out=$(mktemp "${TMPDIR:-/tmp}/frg-perf-bench.XXXXXX")
	bench_out="$tmp_out"
	trap 'rm -f "$tmp_out"' EXIT INT TERM
fi

echo "Running FRG benchmarks (count=$COUNT, benchtime=$BENCHTIME, arch=$(go env GOARCH)) ..." >&2
# shellcheck disable=SC2086
go test -run='^$' -bench="$BENCH_FILTER" -benchmem -count="$COUNT" -benchtime="$BENCHTIME" $PACKAGES | tee "$bench_out"

if [ "$RUN_LEAK_TEST" = "1" ]; then
	echo "Running resource leak check ..." >&2
	go test -race -count=1 -run=TestNoResourceLeaks ./internal/e2e
fi

args=""
[ -n "${WRITE_BASELINE:-}" ] && args="$args -write-baseline=$WRITE_BASELINE -benchtime=$BENCHTIME"
[ -n "${BASELINE:-}" ] && args="$args -baseline=$BASELINE"
[ -n "${REPORT:-}" ] && args="$args -report=$REPORT"

# shellcheck disable=SC2086
go run ./scripts/perfcheck -input="$bench_out" $args
