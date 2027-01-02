#!/usr/bin/env bash
# Records the GIFs and screenshots in docs/images with vhs
# (https://github.com/charmbracelet/vhs):
#
#   docs/demo/record.sh            # all tapes, and the web UI
#   docs/demo/record.sh tour       # just docs/demo/tour.tape
#   docs/demo/record.sh web        # just the web UI, with Chrome instead of vhs
#   KEEP=1 docs/demo/record.sh     # seed, then keep the server running (to
#                                  # write tapes: run the printed command)
#
# It builds frg, starts a throwaway server and a CI runner (shell executor,
# running the demo pipeline's echo/sleep steps on this machine) in a temp
# directory, fills it with a demo organisation through the SSH CLI, records
# the tapes and stops everything again. Nothing outside the temp directory
# and docs/images is touched: the demo users get their own SSH keys.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
TAPES="$ROOT/docs/demo"
OUT="$ROOT/docs/images"
DEMO=$(mktemp -d "${TMPDIR:-/tmp}/frg-demo.XXXXXX")
SSH_PORT=${SSH_PORT:-23251}
HTTP_PORT=${HTTP_PORT:-23252}
PIDS=()

cleanup() {
	for p in ${PIDS[@]+"${PIDS[@]}"}; do kill "$p" 2>/dev/null || true; done
	wait 2>/dev/null || true
	rm -rf "$DEMO"
}
trap cleanup EXIT

tapes=("$@")
[ ${#tapes[@]} -eq 0 ] && tapes=($(cd "$TAPES" && ls *.tape | grep -vx 'settings.tape' | sed 's/\.tape$//') web) # settings.tape is included by the others
CHROME=${CHROME:-}
for t in "${tapes[@]}"; do
	if [ "$t" != web ]; then
		command -v vhs >/dev/null || { echo "vhs is not installed: https://github.com/charmbracelet/vhs" >&2; exit 1; }
		continue
	fi
	for c in google-chrome chromium chromium-browser "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"; do
		[ -n "$CHROME" ] || CHROME=$(command -v "$c" || true)
	done
	[ -n "$CHROME" ] || { echo "the web UI needs Chrome or Chromium: set CHROME to its path" >&2; exit 1; }
	node -e 'process.exit(typeof WebSocket === "function" ? 0 : 1)' 2>/dev/null || { echo "the web UI needs Node 22 or newer" >&2; exit 1; }
done
mkdir -p "$OUT" "$DEMO/bin"

echo "» building frg"
(cd "$ROOT" && go build -o "$DEMO/bin/frg" ./cmd/frg)
FRG="$DEMO/bin/frg"

for u in alice bob; do ssh-keygen -q -t ed25519 -N "" -C "$u@demo" -f "$DEMO/$u"; done

echo "» starting the server in $DEMO"
export FRG_DATA_DIR="$DEMO/data" FRG_NAME="frg"
export FRG_SSH_LISTEN=":$SSH_PORT" FRG_SSH_PUBLIC_ADDR="git.acme.dev:$SSH_PORT"
export FRG_HTTP_LISTEN=":$HTTP_PORT" FRG_HTTP_PUBLIC_URL="http://localhost:$HTTP_PORT"
export FRG_INITIAL_ADMIN_NAME=alice FRG_INITIAL_ADMIN_KEYS="$(cat "$DEMO/alice.pub")"
export FRG_CI_RUNNER_REPOS='{"demo-runner":["acme/api","acme/web","acme/infra","alice/dotfiles","bob/notes"]}'
export FRG_WEB_ENABLED=true FRG_ALLOW_REGISTRATION=false FRG_LOG_FORMAT=json
"$FRG" serve >"$DEMO/server.log" 2>&1 &
PIDS+=($!)
up=""
for _ in $(seq 50); do
	if nc -z localhost "$SSH_PORT" 2>/dev/null; then up=1; break; fi
	kill -0 "${PIDS[0]}" 2>/dev/null || break
	sleep 0.2
done
if [ -z "$up" ]; then
	echo "the server didn't start:" >&2
	cat "$DEMO/server.log" >&2
	exit 1
fi

SSH_OPTS=(-p "$SSH_PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o IdentitiesOnly=yes)
# as USER CMD...: run an SSH CLI command as a demo user. ssh joins its
# arguments with spaces, so each one is single-quoted for the server's
# shell-style parser.
as() {
	local who=$1 cmd="" a sq="'\\''"
	shift
	for a in "$@"; do cmd+="'${a//\'/$sq}' "; done
	ssh "${SSH_OPTS[@]}" -i "$DEMO/$who" localhost "$cmd"
}

# The tapes type "demo" to open the TUI as alice, in true colour.
cat >"$DEMO/bin/demo" <<EOF
#!/bin/sh
exec ssh -t ${SSH_OPTS[*]} -o SetEnv=COLORTERM=truecolor -i "$DEMO/alice" localhost "\$@"
EOF
chmod +x "$DEMO/bin/demo"

# ---------------------------------------------------------------- data

echo "» seeding demo data"
as alice user create bob "$(cat "$DEMO/bob.pub")" >/dev/null
as alice org create acme >/dev/null
as alice org add acme bob >/dev/null
as alice repo create acme/api -d "Billing API: invoices, customers and webhooks" >/dev/null
as alice repo create acme/web -d "Customer dashboard (TypeScript, Vite)" >/dev/null
as alice repo create acme/infra -d "Terraform and deploy scripts" --private >/dev/null
as alice repo create dotfiles -d "my shell, editor and terminal setup" >/dev/null
as bob repo create notes -d "Scratchpad and meeting notes" >/dev/null

# a date n days ago, for commits (BSD and GNU date)
ago() { date -u -v-"$1"d +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d "$1 days ago" +%Y-%m-%dT%H:%M:%SZ; }
commit() { # who days message
	local who=$1 days=$2 msg=$3 name email
	case $who in alice) name="Alice Martin" email="alice@acme.dev" ;; bob) name="Bob Chen" email="bob@acme.dev" ;; esac
	git add -A
	GIT_AUTHOR_NAME=$name GIT_AUTHOR_EMAIL=$email GIT_COMMITTER_NAME=$name GIT_COMMITTER_EMAIL=$email \
		GIT_AUTHOR_DATE=$(ago "$days") GIT_COMMITTER_DATE=$(ago "$days") git commit -qm "$msg"
}
export GIT_SSH_COMMAND="ssh ${SSH_OPTS[*]} -i $DEMO/alice"
REMOTE="ssh://localhost:$SSH_PORT"

API="$DEMO/src/api"
mkdir -p "$API" && cd "$API"
git init -q -b main
git config commit.gpgsign false

cat >README.md <<'EOF'
# acme/api

The billing API behind the Acme dashboard: **invoices**, **customers** and
outgoing **webhooks**, in a single Go binary.

## Running it

```sh
go run ./cmd/api -addr :8080 -db postgres://localhost/acme
```

| Endpoint            | What it does                   |
|---------------------|--------------------------------|
| `GET /v1/invoices`  | list invoices, newest first    |
| `POST /v1/invoices` | create a draft invoice         |
| `GET /healthz`      | liveness probe                 |

## Development

- `go test ./...` runs the unit tests
- every push runs the pipeline in `.frg.yml`
- see the [wiki](wiki:Home) for the deploy runbook
EOF
cat >go.mod <<'EOF'
module acme.dev/api

go 1.26
EOF
mkdir -p cmd/api internal/invoice internal/httpapi
cat >cmd/api/main.go <<'EOF'
// Command api serves the Acme billing API.
package main

import (
	"flag"
	"log"
	"net/http"

	"acme.dev/api/internal/httpapi"
	"acme.dev/api/internal/invoice"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()

	store := invoice.NewMemoryStore()
	srv := httpapi.New(store)

	log.Printf("listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, srv))
}
EOF
cat >internal/invoice/invoice.go <<'EOF'
// Package invoice holds invoices and their line items.
package invoice

import (
	"errors"
	"sync"
	"time"
)

// Status is where an invoice is in its life.
type Status string

const (
	Draft Status = "draft"
	Open  Status = "open"
	Paid  Status = "paid"
)

var ErrNotFound = errors.New("invoice not found")

type Line struct {
	Description string `json:"description"`
	Quantity    int    `json:"quantity"`
	UnitCents   int64  `json:"unit_cents"`
}

type Invoice struct {
	ID       string    `json:"id"`
	Customer string    `json:"customer"`
	Status   Status    `json:"status"`
	Lines    []Line    `json:"lines"`
	Created  time.Time `json:"created"`
}

// Total is the sum of all lines, in cents.
func (inv *Invoice) Total() int64 {
	var sum int64
	for _, l := range inv.Lines {
		sum += int64(l.Quantity) * l.UnitCents
	}
	return sum
}

// MemoryStore keeps invoices in memory (tests and local development).
type MemoryStore struct {
	mu       sync.RWMutex
	invoices map[string]*Invoice
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{invoices: map[string]*Invoice{}}
}

func (s *MemoryStore) Get(id string) (*Invoice, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	inv, ok := s.invoices[id]
	if !ok {
		return nil, ErrNotFound
	}
	return inv, nil
}

func (s *MemoryStore) Put(inv *Invoice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invoices[inv.ID] = inv
}
EOF
cat >internal/httpapi/server.go <<'EOF'
// Package httpapi exposes invoices over HTTP.
package httpapi

import (
	"encoding/json"
	"net/http"

	"acme.dev/api/internal/invoice"
)

type Server struct {
	mux   *http.ServeMux
	store *invoice.MemoryStore
}

func New(store *invoice.MemoryStore) *Server {
	s := &Server{mux: http.NewServeMux(), store: store}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	s.mux.HandleFunc("GET /v1/invoices/{id}", s.getInvoice)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) getInvoice(w http.ResponseWriter, r *http.Request) {
	inv, err := s.store.Get(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(inv)
}
EOF
cat >.frg.yml <<'EOF'
name: ci
on:
  push: {branches: [main]}
  pull_request: {}
  manual: true
jobs:
  lint:
    image: golang:1.26
    steps:
      - echo "go vet ./..." && sleep 1 && echo "ok"
  test:
    image: golang:1.26
    needs: lint
    steps:
      - name: unit tests
        run: |
          for p in invoice httpapi webhook; do
            echo "=== RUN   Test${p}"; sleep 1; echo "--- PASS: Test${p} (0.$((RANDOM % 90 + 10))s)"
          done
          echo "ok   acme.dev/api/... 3.1s"
  build:
    image: golang:1.26
    needs: test
    matrix:
      goarch: [amd64, arm64]
    steps:
      - echo "building api-linux-${{ matrix.goarch }}" && sleep 2 && echo "done"
EOF
commit alice 41 "Initial commit: invoice store and HTTP server"
git remote add origin "$REMOTE/acme/api.git"

echo "- \`DELETE /v1/invoices/{id}\` voids a draft" >>README.md
commit bob 33 "docs: document voiding drafts"
sed -i.bak 's/Paid  Status = "paid"/Paid  Status = "paid"\n\tVoid  Status = "void"/' internal/invoice/invoice.go && rm -f internal/invoice/invoice.go.bak
commit alice 27 "invoice: add the void status"
cat >>internal/invoice/invoice.go <<'EOF'

// Due is when an open invoice must be paid: 30 days after it was created.
func (inv *Invoice) Due() time.Time { return inv.Created.AddDate(0, 0, 30) }
EOF
commit bob 12 "invoice: compute due dates"
sed -i.bak 's|s.mux.HandleFunc("GET /v1/invoices/{id}", s.getInvoice)|s.mux.HandleFunc("GET /v1/invoices/{id}", s.getInvoice)\n\ts.mux.HandleFunc("GET /v1/invoices", s.listInvoices)|' internal/httpapi/server.go && rm -f internal/httpapi/server.go.bak
cat >>internal/httpapi/server.go <<'EOF'

func (s *Server) listInvoices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte("[]")) // TODO(bob): paginate
}
EOF
commit alice 5 "httpapi: list invoices"
git push -q origin main 2>/dev/null
git tag -a v0.1.0 -m "v0.1.0" HEAD~1 && git push -q origin v0.1.0 2>/dev/null

# bob's pull request: rate limiting
git checkout -q -b rate-limit
mkdir -p internal/ratelimit
cat >internal/ratelimit/ratelimit.go <<'EOF'
// Package ratelimit limits requests per API key with a token bucket.
package ratelimit

import (
	"net/http"
	"sync"
	"time"
)

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter allows Rate requests per second per key, bursting to Burst.
type Limiter struct {
	Rate, Burst float64
	mu          sync.Mutex
	buckets     map[string]*bucket
}

func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
	}
	now := time.Now()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.Burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = min(l.Burst, b.tokens+now.Sub(b.last).Seconds()*l.Rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Middleware answers 429 when the caller's key is over its limit.
func (l *Limiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.Allow(r.Header.Get("Authorization")) {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
EOF
commit bob 2 "ratelimit: token bucket per API key"
GIT_SSH_COMMAND="ssh ${SSH_OPTS[*]} -i $DEMO/bob" git push -q origin rate-limit 2>/dev/null
git checkout -q main

# a branch whose pipeline fails, for a red run
git checkout -q -b webhook-retries
sed -i.bak 's/for p in invoice httpapi webhook; do/for p in invoice httpapi webhook; do [ $p = webhook ] \&\& { echo "--- FAIL: Testwebhook (0.42s)"; echo "    retry_test.go:31: expected 3 attempts, got 1"; exit 1; }/' .frg.yml && rm -f .frg.yml.bak
commit alice 1 "webhook: retry failed deliveries with backoff"
git push -q origin webhook-retries 2>/dev/null
git checkout -q main

echo "» issues, pull requests, wiki, release"
as bob pr create acme/api rate-limit -t "Rate-limit requests per API key" -b "Adds a token bucket per API key and answers 429 when it's empty." >/dev/null
as alice pr create acme/api webhook-retries -t "Retry failed webhook deliveries" -b "Exponential backoff, at most 3 attempts." >/dev/null
issue() { as "$1" issue create acme/api -t "$2" -b "$3" | grep -o '#[0-9]*' | head -1 | tr -d '#'; }
i1=$(issue alice "Invoices list ignores the customer filter" "\`GET /v1/invoices?customer=c_42\` returns everyone's invoices.")
i2=$(issue bob "Rate-limit the public API" "Free-tier keys can send unlimited requests.")
i3=$(issue alice "Document webhook signatures" "Explain how to verify the \`Acme-Signature\` header.")
i4=$(issue bob "Paginate GET /v1/invoices" "Use cursor pagination, 50 per page.")
i5=$(issue alice "Due date is off by one in UTC-8" "Invoices created after 4pm PST show the next day.")
i6=$(issue bob "Add PDF export" "Customers keep asking for PDFs.")
as alice issue label acme/api "$i1" bug >/dev/null
as alice issue label acme/api "$i2" enhancement,api >/dev/null
as alice issue label acme/api "$i3" docs >/dev/null
as alice issue label acme/api "$i4" enhancement,api >/dev/null
as alice issue label acme/api "$i5" bug >/dev/null
as alice issue label acme/api "$i6" enhancement >/dev/null
as alice board add acme/api Review >/dev/null # To do, In progress, Review, Done
as alice issue move acme/api "$i2" "In progress" >/dev/null
as alice issue move acme/api "$i4" "In progress" >/dev/null
as alice issue move acme/api "$i1" Review >/dev/null
as bob issue comment acme/api "$i1" -b "Reproduced: the handler never reads the query string. On it." >/dev/null
as alice issue comment acme/api "$i5" -b "We store \`created\` in local time, should be UTC." >/dev/null
as alice issue close acme/api "$i3" >/dev/null
# a suggestion on a line of bob's pull request; only the web UI and the API can comment on lines
line=$(git -C "$API" show rate-limit:internal/ratelimit/ratelimit.go | grep -n 'slow down' | cut -d: -f1)
curl -sf -o /dev/null "http://localhost:$HTTP_PORT/api/v1/repos/acme/api/pulls/1/comments" \
	-H "Authorization: Bearer $(as alice token create --scopes issues:write --expires 1d demo | grep -o 'fgp_[A-Za-z0-9_]*' | head -1)" \
	-d '{"path": "internal/ratelimit/ratelimit.go", "line": '"$line"', "body": "Let clients know when to try again:\n```suggestion\n\t\t\tw.Header().Set(\"Retry-After\", \"1\")\n\t\t\thttp.Error(w, \"slow down\", http.StatusTooManyRequests)\n```"}'
as alice pr approve acme/api 1 -b "Looks good, nice and small." >/dev/null
as alice repo watch acme/api >/dev/null
printf '# acme/api wiki\n\n- [Deploying](wiki:Deploying)\n- [On-call](wiki:On-call)\n\nAsk in **#billing** if something is missing.\n' | as alice wiki edit acme/api Home -m "start the wiki" >/dev/null
printf '# Deploying\n\n1. Merge to `main`; the pipeline builds `api-linux-amd64`.\n2. `ssh deploy@prod ./deploy api` pulls the artifact.\n3. Watch `/healthz` for a minute.\n\n> Roll back with `./deploy api --previous`.\n' | as alice wiki edit acme/api Deploying -m "deploy runbook" >/dev/null
printf '## Highlights\n\n- invoices, customers and due dates\n- `GET /v1/invoices/{id}`\n' | as alice release create acme/api v0.1.0 -t "v0.1.0" -n - >/dev/null

for r in acme/web acme/infra; do
	d="$DEMO/src/$(basename $r)"; mkdir -p "$d" && cd "$d" && git init -q -b main && git config commit.gpgsign false
	printf '# %s\n\nPart of the Acme platform.\n' "$r" >README.md
	commit bob 20 "Initial commit"
	git push -q "$REMOTE/$r.git" main 2>/dev/null
done

echo "» CI runner and pipelines"
TOKEN=$(as alice runner create demo-runner | grep -o 'fgr_[A-Za-z0-9_]*' | head -1)
"$FRG" runner --server "http://localhost:$HTTP_PORT" --token "$TOKEN" --executor shell --concurrency 4 \
	--workdir "$DEMO/work" >"$DEMO/runner.log" 2>&1 &
PIDS+=($!)
# the pushes above queued runs; wait for them
for _ in $(seq 120); do
	as alice ci runs acme/api 2>/dev/null | grep -qE 'running|queued|pending' || break
	sleep 1
done

# a year of activity for the contribution graph (the demo data is all from today)
sqlite3 "$FRG_DATA_DIR/frg.db" <<'EOF' 2>/dev/null || echo "  (sqlite3 missing: activity graph stays sparse)"
-- a steady trickle on weekdays, plus bursts around a few dozen busy days
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2600),
d(i, day) AS (SELECT i, CASE WHEN i % 2 = 0 THEN abs(random()) % 364 + 1
                             ELSE (abs(random()) % 45) * 8 + abs(random()) % 3 + 1 END FROM n)
-- below the ids of the real events, which are newer
INSERT INTO events (id, repo_id, actor_id, kind, summary, created_at)
SELECT day * -10000 - i, (SELECT id FROM repos WHERE name='api'), (SELECT id FROM users WHERE name='alice'), 'push', 'pushed to main',
       strftime('%s','now') - day * 86400 - abs(random()) % 28800
FROM d WHERE strftime('%w', strftime('%s','now') - day * 86400, 'unixepoch') NOT IN ('0','6') OR abs(random()) % 5 = 0;
EOF
ls "$FRG_DATA_DIR"/*.db >/dev/null 2>&1 || echo "  (no database found in $FRG_DATA_DIR)"

# ---------------------------------------------------------------- record

if [ -n "${KEEP:-}" ]; then
	echo "» demo server running; open the TUI with:"
	echo "    PATH=$DEMO/bin:\$PATH demo"
	echo "  ctrl+c here stops it"
	wait
fi

# the web UI: file, light or dark mode, and page
WEB=(
	web-repo.png:dark:/acme/api
	web-pr.png:dark:/acme/api/pulls/1
	web-run.png:dark:/acme/api/runs/3
	web-home.png:light:/
)

cd "$TAPES"
export PATH="$DEMO/bin:$PATH"
for t in "${tapes[@]}"; do
	echo "» recording $t"
	# themes are per account: start every tape from the default
	as alice theme default >/dev/null
	if [ "$t" = web ]; then
		node web.mjs "$CHROME" "$DEMO/chrome" "$(as alice web-login | grep -o 'http[^ ]*code=[^ ]*')" "$OUT" "${WEB[@]}"
		continue
	fi
	vhs "$t.tape" -o "$OUT/$t.gif" >/dev/null
done
echo "» done: $OUT"
