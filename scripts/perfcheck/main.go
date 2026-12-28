// Command perfcheck parses Go benchmark output, computes medians and spread
// across repeated runs, writes JSON baselines, compares before/after runs, and
// checks for performance regressions against configurable thresholds.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Baseline struct {
	Schema     int                  `json:"schema"`
	CapturedAt string               `json:"captured_at"`
	GOOS       string               `json:"goos"`
	GOARCH     string               `json:"goarch"`
	CPU        string               `json:"cpu"`
	GoVersion  string               `json:"go_version"`
	GitCommit  string               `json:"git_commit,omitempty"`
	Count      int                  `json:"count"`
	Benchtime  string               `json:"benchtime,omitempty"`
	Benchmarks map[string]BenchStat `json:"benchmarks"`
}

type BenchStat struct {
	Samples    int     `json:"samples"`
	NsPerOp    float64 `json:"ns_per_op"`
	BytesPerOp float64 `json:"bytes_per_op,omitempty"`
	AllocsOp   float64 `json:"allocs_per_op,omitempty"`
	SpreadPct  float64 `json:"spread_pct"`
}

type sample struct {
	ns     float64
	bytes  float64
	allocs float64
	hasB   bool
	hasA   bool
}

var benchLineRe = regexp.MustCompile(`^(Benchmark\S+)\s+(\d+)\s+([0-9.]+)\s+ns/op(.*)$`)
var bytesRe = regexp.MustCompile(`([0-9.]+)\s+B/op`)
var allocsRe = regexp.MustCompile(`([0-9.]+)\s+allocs/op`)
var cpuSuffixRe = regexp.MustCompile(`-\d+$`)

func envFloat(key string, def float64) float64 {
	if s := strings.TrimSpace(os.Getenv(key)); s != "" {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			return v
		}
	}
	return def
}

func envString(key, def string) string {
	if s := strings.TrimSpace(os.Getenv(key)); s != "" {
		return s
	}
	return def
}

func parseBench(r io.Reader) (map[string]BenchStat, string, error) {
	raw := map[string][]sample{}
	var cpu string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if rest, ok := strings.CutPrefix(line, "cpu:"); ok && cpu == "" {
			cpu = strings.TrimSpace(rest)
			continue
		}
		m := benchLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name := cpuSuffixRe.ReplaceAllString(m[1], "")
		ns, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			continue
		}
		s := sample{ns: ns}
		tail := m[4]
		if bm := bytesRe.FindStringSubmatch(tail); bm != nil {
			if v, err := strconv.ParseFloat(bm[1], 64); err == nil {
				s.bytes, s.hasB = v, true
			}
		}
		if am := allocsRe.FindStringSubmatch(tail); am != nil {
			if v, err := strconv.ParseFloat(am[1], 64); err == nil {
				s.allocs, s.hasA = v, true
			}
		}
		raw[name] = append(raw[name], s)
	}
	if err := sc.Err(); err != nil {
		return nil, cpu, err
	}
	out := make(map[string]BenchStat, len(raw))
	for name, ss := range raw {
		nsVals := make([]float64, len(ss))
		var bVals, aVals []float64
		for i, s := range ss {
			nsVals[i] = s.ns
			if s.hasB {
				bVals = append(bVals, s.bytes)
			}
			if s.hasA {
				aVals = append(aVals, s.allocs)
			}
		}
		medNs := median(nsVals)
		st := BenchStat{
			Samples:   len(ss),
			NsPerOp:   round2(medNs),
			SpreadPct: round2(spreadPct(nsVals, medNs)),
		}
		if len(bVals) > 0 {
			st.BytesPerOp = round2(median(bVals))
		}
		if len(aVals) > 0 {
			st.AllocsOp = round2(median(aVals))
		}
		out[name] = st
	}
	return out, cpu, nil
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := slices.Clone(xs)
	slices.Sort(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func spreadPct(xs []float64, med float64) float64 {
	if len(xs) < 2 || med <= 0 {
		return 0
	}
	mn, mx := xs[0], xs[0]
	for _, v := range xs[1:] {
		if v < mn {
			mn = v
		}
		if v > mx {
			mx = v
		}
	}
	return ((mx - mn) / med) * 100
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func pctDelta(base, cur float64) float64 {
	if base <= 0 {
		if cur <= 0 {
			return 0
		}
		return 100
	}
	return ((cur - base) / base) * 100
}

func fmtNs(ns float64) string {
	switch {
	case ns >= 1e6:
		return fmt.Sprintf("%.2f ms", ns/1e6)
	case ns >= 1e3:
		return fmt.Sprintf("%.1f us", ns/1e3)
	default:
		return fmt.Sprintf("%.1f ns", ns)
	}
}

func fmtBytes(b float64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.2f MB", b/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", b/(1<<10))
	default:
		return fmt.Sprintf("%.0f B", b)
	}
}

func gitSHA() string {
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readFileOrStdin(path string) (io.ReadCloser, error) {
	if path == "" || path == "-" {
		return io.NopCloser(os.Stdin), nil
	}
	return os.Open(path)
}

func main() {
	input := flag.String("input", "", "benchmark output file (default stdin)")
	baselinePath := flag.String("baseline", "", "baseline JSON file to compare against")
	writeBaseline := flag.String("write-baseline", "", "write parsed medians to baseline JSON file")
	compareBefore := flag.String("before", "", "before benchmark output file for before/after report")
	compareAfter := flag.String("after", "", "after benchmark output file for before/after report")
	reportOut := flag.String("report", "", "optional path to write markdown report")
	benchtime := flag.String("benchtime", "", "benchtime metadata recorded when writing a baseline")

	maxTimePct := flag.Float64("max-time-pct", envFloat("FRG_PERF_MAX_TIME_PCT", 25), "max allowed ns/op regression percentage")
	maxBytesPct := flag.Float64("max-bytes-pct", envFloat("FRG_PERF_MAX_BYTES_PCT", 10), "max allowed B/op regression percentage")
	maxAllocsPct := flag.Float64("max-allocs-pct", envFloat("FRG_PERF_MAX_ALLOCS_PCT", 10), "max allowed allocs/op regression percentage")
	minNs := flag.Float64("min-ns", envFloat("FRG_PERF_MIN_NS", 1000), "ignore time regressions for benchmarks faster than min-ns")
	minBytes := flag.Float64("min-bytes", envFloat("FRG_PERF_MIN_BYTES", 512), "ignore byte regressions below min-bytes")
	minAllocs := flag.Float64("min-allocs", envFloat("FRG_PERF_MIN_ALLOCS", 5), "ignore alloc regressions below min-allocs")
	mode := flag.String("mode", envString("FRG_PERF_MODE", "allocs"), "gating mode: advisory | allocs | strict")
	flag.Parse()

	if *compareBefore != "" && *compareAfter != "" {
		runBeforeAfter(*compareBefore, *compareAfter, *reportOut)
		return
	}

	rc, err := readFileOrStdin(*input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: %v\n", err)
		os.Exit(2)
	}
	defer rc.Close()

	stats, cpu, err := parseBench(rc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: parse: %v\n", err)
		os.Exit(2)
	}
	if len(stats) == 0 {
		fmt.Fprintln(os.Stderr, "perfcheck: no benchmark lines found")
		os.Exit(2)
	}

	if *writeBaseline != "" {
		maxSamples := 0
		for _, s := range stats {
			if s.Samples > maxSamples {
				maxSamples = s.Samples
			}
		}
		b := Baseline{
			Schema:     1,
			CapturedAt: time.Now().UTC().Format(time.RFC3339),
			GOOS:       runtime.GOOS,
			GOARCH:     runtime.GOARCH,
			CPU:        cpu,
			GoVersion:  runtime.Version(),
			GitCommit:  gitSHA(),
			Count:      maxSamples,
			Benchtime:  *benchtime,
			Benchmarks: stats,
		}
		data, err := json.MarshalIndent(b, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "perfcheck: marshal: %v\n", err)
			os.Exit(2)
		}
		if err := os.WriteFile(*writeBaseline, append(data, '\n'), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "perfcheck: write baseline: %v\n", err)
			os.Exit(2)
		}
		fmt.Printf("wrote %d benchmarks to %s\n", len(stats), *writeBaseline)
		if *baselinePath == "" {
			return
		}
	}

	if *baselinePath == "" {
		var sb strings.Builder
		writeSummaryTable(&sb, stats)
		emitReport(sb.String(), *reportOut)
		return
	}

	rawBase, err := os.ReadFile(*baselinePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: read baseline: %v\n", err)
		os.Exit(2)
	}
	var base Baseline
	if err := json.Unmarshal(rawBase, &base); err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: decode baseline: %v\n", err)
		os.Exit(2)
	}

	names := make([]string, 0, len(stats))
	for k := range stats {
		names = append(names, k)
	}
	sort.Strings(names)

	var sb strings.Builder
	fmt.Fprintf(&sb, "# FRG Performance Regression Check\n\n")
	fmt.Fprintf(&sb, "- Baseline: `%s` (%s/%s, %s, %s)\n", *baselinePath, base.GOOS, base.GOARCH, base.CPU, base.GoVersion)
	fmt.Fprintf(&sb, "- Current: %s/%s, %s, %s\n", runtime.GOOS, runtime.GOARCH, cpu, runtime.Version())
	fmt.Fprintf(&sb, "- Mode: `%s` (thresholds: time +%.0f%%, bytes +%.0f%%, allocs +%.0f%%)\n\n", *mode, *maxTimePct, *maxBytesPct, *maxAllocsPct)
	sb.WriteString("| Benchmark | Base Time | Cur Time | Time Δ | Base B/op | Cur B/op | B/op Δ | Base Allocs | Cur Allocs | Allocs Δ | Spread | Status |\n")
	sb.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|\n")

	var timeFails, allocFails []string
	for _, name := range names {
		cur := stats[name]
		prev, ok := base.Benchmarks[name]
		if !ok {
			fmt.Fprintf(&sb, "| `%s` | — | %s | new | — | %s | new | — | %.0f | new | %.1f%% | NEW |\n",
				name, fmtNs(cur.NsPerOp), fmtBytes(cur.BytesPerOp), cur.AllocsOp, cur.SpreadPct)
			continue
		}
		td := pctDelta(prev.NsPerOp, cur.NsPerOp)
		bd := pctDelta(prev.BytesPerOp, cur.BytesPerOp)
		ad := pctDelta(prev.AllocsOp, cur.AllocsOp)

		timeReg := prev.NsPerOp >= *minNs && td > *maxTimePct
		bytesReg := prev.BytesPerOp >= *minBytes && bd > *maxBytesPct
		allocReg := prev.AllocsOp >= *minAllocs && ad > *maxAllocsPct

		status := "OK"
		if bytesReg || allocReg {
			status = "REGRESSION(alloc)"
			allocFails = append(allocFails, fmt.Sprintf("%s (bytes %+.1f%%, allocs %+.1f%%)", name, bd, ad))
		}
		if timeReg {
			if status == "OK" {
				status = "WARN(time)"
			} else {
				status = "REGRESSION(time+alloc)"
			}
			timeFails = append(timeFails, fmt.Sprintf("%s (time %+.1f%%)", name, td))
		}
		fmt.Fprintf(&sb, "| `%s` | %s | %s | %+.1f%% | %s | %s | %+.1f%% | %.0f | %.0f | %+.1f%% | %.1f%% | %s |\n",
			name, fmtNs(prev.NsPerOp), fmtNs(cur.NsPerOp), td,
			fmtBytes(prev.BytesPerOp), fmtBytes(cur.BytesPerOp), bd,
			prev.AllocsOp, cur.AllocsOp, ad, cur.SpreadPct, status)
	}
	sb.WriteString("\n")
	if len(allocFails) > 0 {
		fmt.Fprintf(&sb, "Allocation regressions (%d): %s\n", len(allocFails), strings.Join(allocFails, "; "))
	}
	if len(timeFails) > 0 {
		fmt.Fprintf(&sb, "Timing regressions (%d): %s\n", len(timeFails), strings.Join(timeFails, "; "))
	}
	if len(allocFails) == 0 && len(timeFails) == 0 {
		sb.WriteString("Result: PASS (no regressions above threshold).\n")
	}
	emitReport(sb.String(), *reportOut)

	switch *mode {
	case "strict":
		if len(allocFails) > 0 || len(timeFails) > 0 {
			os.Exit(1)
		}
	case "allocs":
		if len(allocFails) > 0 {
			os.Exit(1)
		}
	case "advisory":
		// always exit 0
	default:
		fmt.Fprintf(os.Stderr, "perfcheck: unknown mode %q (want advisory|allocs|strict)\n", *mode)
		os.Exit(2)
	}
}

func runBeforeAfter(beforePath, afterPath, reportOut string) {
	bf, err := os.Open(beforePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: %v\n", err)
		os.Exit(2)
	}
	defer bf.Close()
	af, err := os.Open(afterPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: %v\n", err)
		os.Exit(2)
	}
	defer af.Close()

	before, _, err := parseBench(bf)
	if err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: before: %v\n", err)
		os.Exit(2)
	}
	after, _, err := parseBench(af)
	if err != nil {
		fmt.Fprintf(os.Stderr, "perfcheck: after: %v\n", err)
		os.Exit(2)
	}

	names := make([]string, 0, len(after))
	for k := range after {
		names = append(names, k)
	}
	sort.Strings(names)

	var sb strings.Builder
	sb.WriteString("| Benchmark | Before Time | After Time | Time Δ | Before B/op | After B/op | B/op Δ | Before Allocs | After Allocs | Allocs Δ |\n")
	sb.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, name := range names {
		a := after[name]
		b, ok := before[name]
		if !ok {
			fmt.Fprintf(&sb, "| `%s` | — | %s | new | — | %s | new | — | %.0f | new |\n",
				name, fmtNs(a.NsPerOp), fmtBytes(a.BytesPerOp), a.AllocsOp)
			continue
		}
		fmt.Fprintf(&sb, "| `%s` | %s | %s | %+.1f%% | %s | %s | %+.1f%% | %.0f | %.0f | %+.1f%% |\n",
			name,
			fmtNs(b.NsPerOp), fmtNs(a.NsPerOp), pctDelta(b.NsPerOp, a.NsPerOp),
			fmtBytes(b.BytesPerOp), fmtBytes(a.BytesPerOp), pctDelta(b.BytesPerOp, a.BytesPerOp),
			b.AllocsOp, a.AllocsOp, pctDelta(b.AllocsOp, a.AllocsOp))
	}
	emitReport(sb.String(), reportOut)
}

func writeSummaryTable(sb *strings.Builder, stats map[string]BenchStat) {
	names := make([]string, 0, len(stats))
	for k := range stats {
		names = append(names, k)
	}
	sort.Strings(names)
	sb.WriteString("| Benchmark | Median Time | Median B/op | Median Allocs | Spread |\n")
	sb.WriteString("|---|---:|---:|---:|---:|\n")
	for _, n := range names {
		s := stats[n]
		fmt.Fprintf(sb, "| `%s` | %s | %s | %.0f | %.1f%% |\n",
			n, fmtNs(s.NsPerOp), fmtBytes(s.BytesPerOp), s.AllocsOp, s.SpreadPct)
	}
}

func emitReport(s, outPath string) {
	fmt.Print(s)
	if outPath != "" {
		if err := os.WriteFile(outPath, []byte(s), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "perfcheck: write report: %v\n", err)
			os.Exit(2)
		}
	}
}
