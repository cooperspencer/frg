package main

import (
	"os"
	"strings"
	"testing"
)

func TestParseBenchMedianAndSpread(t *testing.T) {
	input := `goos: linux
goarch: amd64
cpu: Intel(R) N150
BenchmarkFoo/bar-4    100    1000 ns/op    200 B/op    10 allocs/op
BenchmarkFoo/bar-4    100    1200 ns/op    204 B/op    10 allocs/op
BenchmarkFoo/bar-4    100    1100 ns/op    200 B/op    10 allocs/op
`
	stats, cpu, err := parseBench(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cpu != "Intel(R) N150" {
		t.Fatalf("cpu = %q, want Intel(R) N150", cpu)
	}
	st, ok := stats["BenchmarkFoo/bar"]
	if !ok {
		t.Fatalf("missing BenchmarkFoo/bar in %+v", stats)
	}
	if st.Samples != 3 || st.NsPerOp != 1100 || st.BytesPerOp != 200 || st.AllocsOp != 10 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.SpreadPct < 18 || st.SpreadPct > 19 {
		t.Fatalf("spread = %v, want ~18.18", st.SpreadPct)
	}
}

func TestPerfPipelineParses(t *testing.T) {
	if _, err := os.Stat("../../.frg/pipelines/perf.yml"); err != nil {
		t.Fatalf("missing .frg/pipelines/perf.yml: %v", err)
	}
}
