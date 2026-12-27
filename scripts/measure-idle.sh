#!/bin/sh
# measure-idle.sh builds frg, starts minimal servers one after another and
# reports how long each took until /healthz answered, its resident memory after
# an idle period and the CPU time it used while idle, including the git
# processes it started. Linux only: it reads /proc.
#
#   scripts/measure-idle.sh
#
# Settings (environment variables):
#   RUNS=3         servers to start, one after another
#   IDLE=60        seconds each one stays idle before memory and CPU are read
#   REPOS=0        empty repositories to create before the first start
#   WEB=false      also serve the web UI
#   METRICS=false  also serve /metrics
#   KEEP=          keep the temporary directory (data, logs, binary) if set
#
# Results depend on the machine and on what else runs on it: the script prints
# the CPU, the load average and the Go version beside them.
set -eu

RUNS=${RUNS:-3}
IDLE=${IDLE:-60}
REPOS=${REPOS:-0}
WEB=${WEB:-false}
METRICS=${METRICS:-false}

[ -r /proc/self/stat ] || { echo "measure-idle.sh needs Linux (/proc)" >&2; exit 1; }
command -v curl >/dev/null || { echo "measure-idle.sh needs curl" >&2; exit 1; }

root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/frg-measure.XXXXXX")
pid=
cleanup() {
	if [ -n "$pid" ]; then
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	fi
	[ -n "${KEEP:-}" ] && echo "kept $tmp" || rm -rf "$tmp"
}
trap cleanup EXIT INT TERM

echo "building frg ..."
(cd "$root" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$tmp/frg" ./cmd/frg)

port=$((20000 + $(od -An -N2 -tu2 /dev/urandom | tr -d ' ') % 20000))
cat >"$tmp/frg.yaml" <<EOF
data_dir: $tmp/data
ssh:
  listen: "127.0.0.1:$port"
http:
  listen: "127.0.0.1:$((port + 1))"
  public_url: "http://127.0.0.1:$((port + 1))"
web:
  enabled: $WEB
metrics:
  enabled: $METRICS
log:
  level: warn
EOF
url="http://127.0.0.1:$((port + 1))"
export FRG_CONFIG="$tmp/frg.yaml" FRG_METRICS_TOKEN=measure-idle-0123456789

if [ "$REPOS" -gt 0 ]; then
	echo "creating $REPOS repositories ..."
	# any valid key does: nobody logs in with it
	"$tmp/frg" admin user create --admin admin \
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAArqCMS5x4cWwz+qGWw8zKYkQbhq2toT2yoNdpCEpiV measure" >/dev/null 2>&1
	i=0
	while [ "$i" -lt "$REPOS" ]; do
		"$tmp/frg" admin repo create "r$i" >/dev/null 2>&1
		i=$((i + 1))
	done
fi

tick=$(getconf CLK_TCK)
now_ms() { echo $(($(date +%s%N) / 1000000)); }
# cpu_ticks PID: user and system time of the process and of the children it
# has waited for (git), in clock ticks
cpu_ticks() { awk '{ print $14 + $15 + $16 + $17 }' "/proc/$1/stat"; }

printf '\n%-4s %12s %12s %12s %16s\n' run "startup ms" "RSS MB" "peak RSS MB" "idle CPU s"
run=1
while [ "$run" -le "$RUNS" ]; do
	start=$(now_ms)
	"$tmp/frg" serve >>"$tmp/server.log" 2>&1 &
	pid=$!
	until curl -fs -o /dev/null "$url/healthz"; do
		kill -0 "$pid" 2>/dev/null || { echo "the server stopped; see below" >&2; cat "$tmp/server.log" >&2; exit 1; }
		sleep 0.005
	done
	up=$(($(now_ms) - start))
	before=$(cpu_ticks "$pid")
	sleep "$IDLE"
	after=$(cpu_ticks "$pid")
	rss=$(awk '/^VmRSS/ { printf "%.1f", $2 / 1024 }' "/proc/$pid/status")
	hwm=$(awk '/^VmHWM/ { printf "%.1f", $2 / 1024 }' "/proc/$pid/status")
	cpu=$(awk -v t="$tick" -v d="$((after - before))" 'BEGIN { printf "%.2f", d / t }')
	printf '%-4s %12s %12s %12s %16s\n' "$run" "$up" "$rss" "$hwm" "$cpu"
	kill "$pid"
	wait "$pid" 2>/dev/null || true
	pid=
	run=$((run + 1))
done

echo
echo "idle: ${IDLE}s per run, repositories: $REPOS, web UI: $WEB, metrics: $METRICS"
echo "cpu: $(awk -F': ' '/^model name/ { print $2; exit }' /proc/cpuinfo), $(nproc) threads, $(awk '/MemTotal/ { printf "%.0f MB", $2 / 1024 }' /proc/meminfo)"
echo "load average before the last run ended: $(cut -d' ' -f1-3 /proc/loadavg)"
echo "kernel: $(uname -sr), $(go version | cut -d' ' -f3-)"
