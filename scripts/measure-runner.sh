#!/bin/sh
# measure-runner.sh builds frg, starts a local server and one or more frg runner
# processes, and measures SERVER resource consumption separately from RUNNER
# resource consumption (idle RSS, peak RSS, and idle CPU time over IDLE seconds).
# Linux only: it reads /proc.
#
#   scripts/measure-runner.sh
#
# Settings (environment variables):
#   RUNNERS=1      number of concurrent runner processes
#   IDLE=30        seconds to measure idle server and runner resource use
#   EXECUTOR=shell runner executor (shell or docker)
#   KEEP=          keep the temporary directory if set
set -eu

RUNNERS=${RUNNERS:-1}
IDLE=${IDLE:-30}
EXECUTOR=${EXECUTOR:-shell}

[ -r /proc/self/stat ] || { echo "measure-runner.sh needs Linux (/proc)" >&2; exit 1; }
command -v curl >/dev/null || { echo "measure-runner.sh needs curl" >&2; exit 1; }

root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/frg-runner-measure.XXXXXX")
srv_pid=
runner_pids=
cleanup() {
	for p in $runner_pids; do
		kill "$p" 2>/dev/null || true
	done
	for p in $runner_pids; do
		wait "$p" 2>/dev/null || true
	done
	if [ -n "$srv_pid" ]; then
		kill "$srv_pid" 2>/dev/null || true
		wait "$srv_pid" 2>/dev/null || true
	fi
	[ -n "${KEEP:-}" ] && echo "kept $tmp" || rm -rf "$tmp"
}
trap cleanup EXIT INT TERM

echo "building frg ..."
(cd "$root" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$tmp/frg" ./cmd/frg)

port=$((20000 + $(od -An -N2 -tu2 /dev/urandom | tr -d ' ') % 20000))
url="http://127.0.0.1:$((port + 1))"
cat >"$tmp/frg.yaml" <<EOF
data_dir: $tmp/data
ssh:
  listen: "127.0.0.1:$port"
http:
  listen: "127.0.0.1:$((port + 1))"
  public_url: "$url"
log:
  level: warn
EOF
export FRG_CONFIG="$tmp/frg.yaml"

"$tmp/frg" admin user create --admin admin \
	"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAArqCMS5x4cWwz+qGWw8zKYkQbhq2toT2yoNdpCEpiV measure" >/dev/null 2>&1

"$tmp/frg" serve >>"$tmp/server.log" 2>&1 &
srv_pid=$!
until curl -fs -o /dev/null "$url/healthz"; do
	kill -0 "$srv_pid" 2>/dev/null || { cat "$tmp/server.log" >&2; exit 1; }
	sleep 0.01
done

i=1
while [ "$i" -le "$RUNNERS" ]; do
	out=$("$tmp/frg" admin runner create "bench-r$i" 2>&1) || { echo "failed to register runner $i: $out" >&2; exit 1; }
	tok=$(printf '%s\n' "$out" | grep -o 'fgr_[A-Za-z0-9_-]*' | head -1)
	[ -n "$tok" ] || { echo "failed to parse token for runner $i: $out" >&2; exit 1; }
	mkdir -p "$tmp/work-$i"
	"$tmp/frg" runner --server "$url" --token "$tok" --executor "$EXECUTOR" --workdir "$tmp/work-$i" --log-level warn >>"$tmp/runner-$i.log" 2>&1 &
	runner_pids="$runner_pids $!"
	i=$((i + 1))
done

# Give runners a moment to complete initial registration/claim handshake.
sleep 2

tick=$(getconf CLK_TCK)
cpu_ticks() { awk '{ print $14 + $15 + $16 + $17 }' "/proc/$1/stat"; }
rss_mb() { awk '/^VmRSS/ { printf "%.1f", $2 / 1024 }' "/proc/$1/status"; }
hwm_mb() { awk '/^VmHWM/ { printf "%.1f", $2 / 1024 }' "/proc/$1/status"; }

srv_before=$(cpu_ticks "$srv_pid")
r_before=""
for p in $runner_pids; do
	r_before="$r_before $(cpu_ticks "$p")"
done

sleep "$IDLE"

srv_after=$(cpu_ticks "$srv_pid")
srv_cpu=$(awk -v t="$tick" -v d="$((srv_after - srv_before))" 'BEGIN { printf "%.2f", d / t }')

printf '\n%-14s %10s %12s %12s\n' component "RSS MB" "peak RSS MB" "idle CPU s"
printf '%-14s %10s %12s %12s\n' "server" "$(rss_mb "$srv_pid")" "$(hwm_mb "$srv_pid")" "$srv_cpu"

idx=1
set -- $r_before
for p in $runner_pids; do
	b=$1
	shift
	a=$(cpu_ticks "$p")
	rcpu=$(awk -v t="$tick" -v d="$((a - b))" 'BEGIN { printf "%.2f", d / t }')
	printf '%-14s %10s %12s %12s\n' "runner-$idx" "$(rss_mb "$p")" "$(hwm_mb "$p")" "$rcpu"
	idx=$((idx + 1))
done

echo
echo "idle: ${IDLE}s, runners: $RUNNERS, executor: $EXECUTOR"
echo "cpu: $(awk -F': ' '/^model name/ { print $2; exit }' /proc/cpuinfo), $(nproc) threads, $(awk '/MemTotal/ { printf "%.0f MB", $2 / 1024 }' /proc/meminfo)"
echo "arch: $(uname -m), kernel: $(uname -sr), $(go version | cut -d' ' -f3-)"
