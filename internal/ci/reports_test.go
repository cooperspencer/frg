package ci

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseReportsValid(t *testing.T) {
	p, err := Parse([]byte(`
jobs:
  test:
    image: golang:1.23
    matrix:
      pkg: [api, web]
    steps: ["go test ./..."]
    reports:
      junit:
        - reports/${{ matrix.pkg }}/junit.xml
        - reports/*.xml
      cobertura: coverage/cobertura.xml
      go-coverage: coverage/${{ matrix.pkg }}.out
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(p.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", p.Warnings)
	}
	specs := p.Expand("ci")
	if len(specs) != 2 {
		t.Fatalf("expected 2 expanded jobs, got %d", len(specs))
	}
	if got := specs[0].Reports.JUnit[0]; got != "reports/api/junit.xml" {
		t.Errorf("junit[0] = %q, want reports/api/junit.xml", got)
	}
	if got := specs[0].Reports.Cobertura[0]; got != "coverage/cobertura.xml" {
		t.Errorf("cobertura[0] = %q, want coverage/cobertura.xml", got)
	}
	if got := specs[1].Reports.GoCoverage[0]; got != "coverage/web.out" {
		t.Errorf("go-coverage[0] = %q, want coverage/web.out", got)
	}
}

func TestParseReportsValidation(t *testing.T) {
	bad := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "unknown report type",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      lcov: cov.info\n",
			want: "unknown report type",
		},
		{
			name: "empty reports block",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports: {}\n",
			want: "at least one pattern",
		},
		{
			name: "non-mapping reports",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports: [results.xml]\n",
			want: "mapping",
		},
		{
			name: "absolute path",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      junit: /etc/passwd\n",
			want: "relative workspace path",
		},
		{
			name: "parent traversal",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      junit: ../secret.xml\n",
			want: "inside the workspace",
		},
		{
			name: "dot segment",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      cobertura: ./cov.xml\n",
			want: "inside the workspace",
		},
		{
			name: "backslash",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      go-coverage: a\\b.out\n",
			want: "relative workspace path",
		},
		{
			name: "invalid glob",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      junit: '[unclosed'\n",
			want: "invalid report glob",
		},
		{
			name: "empty pattern",
			yaml: "jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      junit: ['']\n",
			want: "must not be empty",
		},
		{
			name: "matrix injects traversal",
			yaml: "jobs:\n  t:\n    image: alpine\n    matrix:\n      dir: ['..']\n    steps: [true]\n    reports:\n      junit: '${{ matrix.dir }}/out.xml'\n",
			want: "inside the workspace",
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.yaml)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse(%s): err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}

	// Exceeding MaxReportPatterns
	var pats strings.Builder
	for i := range MaxReportPatterns + 1 {
		fmt.Fprintf(&pats, "        - r%d.xml\n", i)
	}
	if _, err := Parse([]byte("jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      junit:\n" + pats.String())); err == nil || !strings.Contains(err.Error(), "too many patterns") {
		t.Errorf("too many patterns: err = %v", err)
	}

	// Unknown matrix reference inside reports warns during lint
	p, err := Parse([]byte("jobs:\n  t:\n    image: alpine\n    steps: [true]\n    reports:\n      junit: '${{ matrix.nope }}.xml'\n"))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(p.Warnings) == 0 || !strings.Contains(p.Warnings[0], "no matrix value") {
		t.Errorf("expected matrix warning, got %v", p.Warnings)
	}
}

func TestCleanTextAndSanitize(t *testing.T) {
	// Strips ANSI CSI, OSC, bidi overrides, NULs, and collapses newlines/tabs.
	hostile := "\x1b[31mFAIL\x1b[0m \x1b]0;pwned\x07\u202ereversed\x00line1\r\n\tline2"
	got := CleanText(hostile, 256)
	want := "FAIL reversed line1 line2"
	if got != want {
		t.Errorf("CleanText = %q, want %q", got, want)
	}

	// Truncation respects UTF-8 rune boundaries and maxBytes.
	multi := strings.Repeat("é", 40) // 80 bytes
	cut := CleanText(multi, 20)
	if len(cut) > 20 || !utf8.ValidString(cut) || !strings.HasSuffix(cut, "…") {
		t.Errorf("CleanText multibyte cut = %q (len=%d, valid=%v)", cut, len(cut), utf8.ValidString(cut))
	}

	// Invalid UTF-8 replaced cleanly.
	inv := CleanText("ok\xff\xfebad", 64)
	if !utf8.ValidString(inv) {
		t.Errorf("CleanText left invalid UTF-8: %q", inv)
	}

	// Sanitize clamps negative/inconsistent counts and bounds lists.
	rep := TestReport{
		Tests:   -5,
		Failed:  -1,
		Skipped: 3,
		Covered: 200,
		Lines:   100,
	}
	for i := range MaxReportFailures + 10 {
		rep.Failures = append(rep.Failures, TestFailure{
			Suite:   fmt.Sprintf("suite\x1b[31m%d", i),
			Name:    "",
			Message: strings.Repeat("x", MaxReportMessage+100),
		})
	}
	for i := range MaxReportProblems + 5 {
		rep.Problems = append(rep.Problems, fmt.Sprintf("prob %d\nline2", i))
	}
	rep.Sanitize()

	if len(rep.Failures) != MaxReportFailures {
		t.Errorf("failures = %d, want %d", len(rep.Failures), MaxReportFailures)
	}
	if len(rep.Problems) != MaxReportProblems {
		t.Errorf("problems = %d, want %d", len(rep.Problems), MaxReportProblems)
	}
	if rep.Failed != MaxReportFailures {
		t.Errorf("failed = %d, want %d", rep.Failed, MaxReportFailures)
	}
	if rep.Tests != MaxReportFailures+3 {
		t.Errorf("tests = %d, want %d", rep.Tests, MaxReportFailures+3)
	}
	if rep.Covered != 100 || rep.Lines != 100 {
		t.Errorf("coverage = %d/%d, want 100/100", rep.Covered, rep.Lines)
	}
	if rep.Failures[0].Name != "(unnamed)" {
		t.Errorf("empty failure name = %q, want (unnamed)", rep.Failures[0].Name)
	}
	if len(rep.Failures[0].Message) > MaxReportMessage {
		t.Errorf("message len = %d > %d", len(rep.Failures[0].Message), MaxReportMessage)
	}
	if strings.Contains(rep.Failures[0].Suite, "\x1b") {
		t.Errorf("ANSI leaked in suite: %q", rep.Failures[0].Suite)
	}
}
