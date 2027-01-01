package web

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	rtmetrics "runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// Version is reported as frg_build_info; cmd/frg sets it.
var Version = "dev"

// metrics are the counters the HTTP server keeps while metrics.enabled is
// on. With it off, Server.metrics is nil and nothing is counted. Everything
// else is read on demand when /metrics is scraped.
type metrics struct {
	started  time.Time
	requests [6]atomic.Uint64 // by status class: 1xx … 5xx, [0] for anything else
	claims   struct{ job, empty atomic.Uint64 }

	connMu sync.Mutex
	conns  map[net.Conn]http.ConnState // open connections
}

func newMetrics() *metrics {
	return &metrics{started: time.Now(), conns: map[net.Conn]http.ConnState{}}
}

func (m *metrics) request(code int) {
	if c := code / 100; c >= 1 && c <= 5 {
		m.requests[c].Add(1)
	} else {
		m.requests[0].Add(1)
	}
}

// connState is http.Server.ConnState. The map holds one entry per open
// connection, which the server holds anyway.
func (m *metrics) connState(c net.Conn, st http.ConnState) {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	if st == http.StateClosed || st == http.StateHijacked {
		delete(m.conns, c)
		return
	}
	m.conns[c] = st
}

func (m *metrics) connCounts() (active, idle, other int) {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	for _, st := range m.conns {
		switch st {
		case http.StateActive:
			active++
		case http.StateIdle:
			idle++
		default:
			other++
		}
	}
	return
}

// serveMetrics answers GET /metrics in the Prometheus text format, version
// 0.0.4. Readers send the dedicated metrics token or a site admin's access
// token with the site-admin scope.
func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request) {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var u *store.User
	if !s.F.IsMetricsToken(tok) {
		pr, err := s.authenticate(r)
		if err != nil || pr.user == nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="frg metrics"`)
			writeErr(w, errUnauthorized)
			return
		}
		u = pr.user
	}
	c, err := s.F.Metrics(r.Context(), tok, u)
	if errors.Is(err, forge.ErrMetricsOff) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	bw := bufio.NewWriter(w)
	s.metrics.write(bw, c, s.F.SecurityMetrics())
	bw.Flush()
}

func (m *metrics) write(w *bufio.Writer, c *store.Counts, sec forge.SecurityMetricsSnapshot) {
	p := promWriter{w}
	p.family("frg_build_info", "gauge", "The version of frg that is running.")
	p.sampleInt("frg_build_info", 1, "version", Version, "goversion", runtime.Version())
	p.oneInt("frg_start_time_seconds", "gauge", "When the HTTP server started, in seconds since the Unix epoch.", m.started.Unix())

	p.family("frg_http_requests_total", "counter", "HTTP requests answered, by status class.")
	for i, name := range []string{"other", "1xx", "2xx", "3xx", "4xx", "5xx"} {
		p.sampleUint("frg_http_requests_total", m.requests[i].Load(), "code", name)
	}
	active, idle, other := m.connCounts()
	p.family("frg_http_connections", "gauge", "Open HTTP connections by state.")
	p.sampleInt("frg_http_connections", int64(active), "state", "active")
	p.sampleInt("frg_http_connections", int64(idle), "state", "idle")
	p.sampleInt("frg_http_connections", int64(other), "state", "new")
	p.family("frg_runner_claims_total", "counter", "Answered runner claim requests, by whether they got a job.")
	p.sampleUint("frg_runner_claims_total", m.claims.job.Load(), "result", "job")
	p.sampleUint("frg_runner_claims_total", m.claims.empty.Load(), "result", "empty")

	p.oneInt("frg_users", "gauge", "User accounts, without organizations.", int64(c.Users))
	p.oneInt("frg_organizations", "gauge", "Organizations.", int64(c.Orgs))
	p.oneInt("frg_repositories", "gauge", "Repositories.", int64(c.Repos))
	p.family("frg_runners", "gauge", "Registered runners: all, enabled, and those that asked for work in the last two minutes.")
	p.sampleInt("frg_runners", int64(c.Runners), "state", "registered")
	p.sampleInt("frg_runners", int64(c.RunnersEnabled), "state", "enabled")
	p.sampleInt("frg_runners", int64(c.RunnersSeen), "state", "seen")
	p.family("frg_ci_jobs", "gauge", "Jobs that haven't finished, by status.")
	for _, st := range []string{store.StatusBlocked, store.StatusQueued, store.StatusRunning, store.StatusDelayed, store.StatusManual, store.StatusReview, store.StatusApproval} {
		p.sampleInt("frg_ci_jobs", int64(c.Jobs[st]), "status", st)
	}
	p.family("frg_ci_runs", "gauge", "Pipeline runs that haven't finished, by status.")
	for _, st := range []string{store.StatusPending, store.StatusRunning, store.StatusApproval} {
		p.sampleInt("frg_ci_runs", int64(c.Runs[st]), "status", st)
	}
	p.oneInt("frg_ssh_connections_active", "gauge", "Currently open SSH connections.", sec.SSHActive)
	var draining int64
	if sec.Draining {
		draining = 1
	}
	p.oneInt("frg_draining", "gauge", "Whether the server is shutting down.", draining)
	p.family("frg_audit_write_failures_total", "counter", "Audit events that could not be persisted in SQLite.")
	p.sampleUint("frg_audit_write_failures_total", sec.AuditFailures)
	if len(sec.AuthEvents) > 0 {
		p.family("frg_auth_events_total", "counter", "Security authentication audit events by kind and outcome.")
		keys := make([]string, 0, len(sec.AuthEvents))
		for k := range sec.AuthEvents {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			kind, outcome, _ := strings.Cut(k, "|")
			p.sampleUint("frg_auth_events_total", sec.AuthEvents[k], "kind", kind, "outcome", outcome)
		}
	}
	if len(sec.RateLimitHits) > 0 {
		p.family("frg_rate_limit_hits_total", "counter", "Requests rejected by built-in rate limiters, by scope.")
		keys := make([]string, 0, len(sec.RateLimitHits))
		for k := range sec.RateLimitHits {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p.sampleUint("frg_rate_limit_hits_total", sec.RateLimitHits[k], "scope", k)
		}
	}
	p.family("frg_db_connections", "gauge", "Open database connections by pool (one writer, several readers) and use.")
	p.sampleInt("frg_db_connections", int64(c.Writer.InUse), "pool", "write", "use", "in_use")
	p.sampleInt("frg_db_connections", int64(c.Writer.Idle), "pool", "write", "use", "idle")
	p.sampleInt("frg_db_connections", int64(c.Reader.InUse), "pool", "read", "use", "in_use")
	p.sampleInt("frg_db_connections", int64(c.Reader.Idle), "pool", "read", "use", "idle")
	p.family("frg_db_wait_total", "counter", "Times a caller waited for a free database connection.")
	p.sampleInt("frg_db_wait_total", c.Writer.WaitCount, "pool", "write")
	p.sampleInt("frg_db_wait_total", c.Reader.WaitCount, "pool", "read")
	p.family("frg_db_wait_seconds_total", "counter", "Time callers waited for a free database connection.")
	p.sampleFloat("frg_db_wait_seconds_total", c.Writer.WaitDuration.Seconds(), "pool", "write")
	p.sampleFloat("frg_db_wait_seconds_total", c.Reader.WaitDuration.Seconds(), "pool", "read")

	// Read Go runtime stats via runtime/metrics to avoid stop-the-world pauses.
	samples := []rtmetrics.Sample{
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	rtmetrics.Read(samples)
	goroutines := uint64(runtime.NumGoroutine())
	if samples[0].Value.Kind() == rtmetrics.KindUint64 {
		goroutines = samples[0].Value.Uint64()
	}
	p.oneUint("go_goroutines", "gauge", "Goroutines that exist.", goroutines)
	if samples[1].Value.Kind() == rtmetrics.KindUint64 {
		p.oneUint("go_memstats_heap_alloc_bytes", "gauge", "Bytes of allocated heap objects.", samples[1].Value.Uint64())
	}
	if samples[2].Value.Kind() == rtmetrics.KindUint64 {
		p.oneUint("go_memstats_sys_bytes", "gauge", "Bytes of memory obtained from the operating system.", samples[2].Value.Uint64())
	}
	if samples[3].Value.Kind() == rtmetrics.KindUint64 {
		p.oneUint("go_gc_cycles_total", "counter", "Completed garbage collection cycles.", samples[3].Value.Uint64())
	}
	if rss, ok := residentBytes(); ok {
		p.oneInt("process_resident_memory_bytes", "gauge", "Resident memory of the server process (Linux only).", rss)
	}
}

// residentBytes reads the resident set size from /proc (Linux).
func residentBytes() (int64, bool) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}

// promWriter writes the Prometheus text exposition format. Label values are
// fixed strings and the version, escaped all the same.
type promWriter struct{ w *bufio.Writer }

func (p promWriter) family(name, typ, help string) {
	fmt.Fprintf(p.w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func (p promWriter) oneInt(name, typ, help string, v int64) {
	p.family(name, typ, help)
	p.sampleInt(name, v)
}

func (p promWriter) oneUint(name, typ, help string, v uint64) {
	p.family(name, typ, help)
	p.sampleUint(name, v)
}

func (p promWriter) writeHead(name string, labels []string) {
	p.w.WriteString(name)
	if len(labels) > 0 {
		p.w.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				p.w.WriteByte(',')
			}
			p.w.WriteString(labels[i])
			p.w.WriteString(`="`)
			p.w.WriteString(labelEscaper.Replace(labels[i+1]))
			p.w.WriteByte('"')
		}
		p.w.WriteByte('}')
	}
	p.w.WriteByte(' ')
}

func (p promWriter) sampleInt(name string, v int64, labels ...string) {
	p.writeHead(name, labels)
	p.w.WriteString(strconv.FormatInt(v, 10))
	p.w.WriteByte('\n')
}

func (p promWriter) sampleUint(name string, v uint64, labels ...string) {
	p.writeHead(name, labels)
	p.w.WriteString(strconv.FormatUint(v, 10))
	p.w.WriteByte('\n')
}

func (p promWriter) sampleFloat(name string, v float64, labels ...string) {
	p.writeHead(name, labels)
	p.w.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
	p.w.WriteByte('\n')
}

// labelEscaper escapes a label value as the text format wants it.
var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
