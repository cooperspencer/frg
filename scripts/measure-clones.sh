#!/bin/sh
# measure-clones.sh builds frg, pushes a repository into a fresh server and
# clones it over HTTP many times at once. For each number of simultaneous
# clones it reports how long they took, the most git processes the server ran
# at the same time and the most resident memory of the server and its git
# processes together. Linux only: it reads /proc.
#
#   scripts/measure-clones.sh
#
# Settings (environment variables):
#   CLONES="1 10 50"   numbers of simultaneous clones
#   SOURCE=.           the git repository to push and clone (default: this one)
#   KEEP=              keep the temporary directory if set
set -eu

CLONES=${CLONES:-1 10 50}
root=$(cd "$(dirname "$0")/.." && pwd)
SOURCE=${SOURCE:-$root}

[ -r /proc/self/stat ] || { echo "measure-clones.sh needs Linux (/proc)" >&2; exit 1; }
for c in curl git ps; do
	command -v $c >/dev/null || { echo "measure-clones.sh needs $c" >&2; exit 1; }
done

tmp=$(mktemp -d "${TMPDIR:-/tmp}/frg-clones.XXXXXX")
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
"$tmp/frg" admin repo create src >/dev/null 2>&1
token=$("$tmp/frg" admin token create measure 2>/dev/null | grep -o 'fgp_[A-Za-z0-9_-]*' | head -1)
[ -n "$token" ] || { echo "could not create a token" >&2; exit 1; }

"$tmp/frg" serve >>"$tmp/server.log" 2>&1 &
pid=$!
until curl -fs -o /dev/null "$url/healthz"; do
	kill -0 "$pid" 2>/dev/null || { cat "$tmp/server.log" >&2; exit 1; }
	sleep 0.01
done

echo "pushing $SOURCE ..."
git -C "$SOURCE" -c http.postBuffer=524288000 push -q "http://admin:$token@127.0.0.1:$((port + 1))/admin/src.git" HEAD:refs/heads/main
size=$(du -sk "$tmp/data/repos" | cut -f1)

# tree: resident memory (KB) of the server and everything below it, and the
# number of git processes among them
tree() {
	ps -e -o pid=,ppid=,rss=,comm= | awk -v root="$pid" '
		{ parent[$1] = $2; rss[$1] = $3; comm[$1] = $4 }
		END {
			for (p in parent) {
				for (q = p; q != "" && q != 0 && q != 1; q = parent[q]) {
					if (q == root) { kb += rss[p]; if (comm[p] ~ /^git/) git++; break }
				}
			}
			printf "%d %d\n", kb, git
		}'
}

printf '\n%-8s %10s %18s %14s\n' clones "seconds" "peak RSS MB" "git processes"
for n in $CLONES; do
	rm -rf "$tmp/clones"
	mkdir "$tmp/clones"
	start=$(date +%s%N)
	i=0 pids=
	while [ "$i" -lt "$n" ]; do
		git clone -q --bare "$url/admin/src.git" "$tmp/clones/$i" &
		pids="$pids $!"
		i=$((i + 1))
	done
	peak=0 procs=0
	while :; do
		running=0
		for j in $pids; do kill -0 "$j" 2>/dev/null && running=1 && break; done
		[ "$running" = 1 ] || break
		set -- $(tree)
		[ "$1" -gt "$peak" ] && peak=$1
		[ "$2" -gt "$procs" ] && procs=$2
		sleep 0.05
	done
	failed=0
	for j in $pids; do wait "$j" || failed=$((failed + 1)); done
	end=$(date +%s%N)
	[ "$failed" = 0 ] || echo "$failed of $n clones failed" >&2
	printf '%-8s %10s %18s %14s\n' "$n" "$(awk -v d="$((end - start))" 'BEGIN { printf "%.2f", d / 1e9 }')" \
		"$(awk -v k="$peak" 'BEGIN { printf "%.0f", k / 1024 }')" "$procs"
done

echo
echo "repository: $(awk -v k="$size" 'BEGIN { printf "%.1f MB", k / 1024 }') on disk ($(git -C "$SOURCE" rev-list --count HEAD) commits)"
echo "cpu: $(awk -F': ' '/^model name/ { print $2; exit }' /proc/cpuinfo), $(nproc) threads, $(awk '/MemTotal/ { printf "%.0f MB", $2 / 1024 }' /proc/meminfo)"
echo "load average: $(cut -d' ' -f1-3 /proc/loadavg); $(git --version), $(go version | cut -d' ' -f3)"
