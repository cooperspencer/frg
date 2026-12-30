package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

func TestParseJUnit(t *testing.T) {
	t.Parallel()

	xmlData := `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="pkg/auth">
    <testcase name="TestLogin"/>
    <testcase name="TestLogout"><skipped message="flaky"/></testcase>
    <testcase classname="pkg/auth.Session" name="TestToken">
      <failure message="expired token">assertion failed at auth_test.go:42
expected valid=true, got false</failure>
    </testcase>
    <testcase name="TestCrash">
      <error type="PanicError">nil pointer dereference</error>
      <failure message="duplicate should not double count"/>
    </testcase>
  </testsuite>
</testsuites>`
	var rep ci.TestReport
	if err := parseJUnit(&rep, strings.NewReader(xmlData)); err != nil {
		t.Fatalf("parseJUnit: %v", err)
	}
	if !rep.HasTests || rep.Tests != 4 || rep.Failed != 2 || rep.Skipped != 1 || rep.Passed() != 1 {
		t.Fatalf("counts = %+v, want tests=4 failed=2 skipped=1 passed=1", rep)
	}
	if len(rep.Failures) != 2 {
		t.Fatalf("failures = %+v", rep.Failures)
	}
	f0 := rep.Failures[0]
	if f0.Suite != "pkg/auth.Session" || f0.Name != "TestToken" {
		t.Errorf("f0 identity = %+v", f0)
	}
	if !strings.Contains(f0.Message, "expired token") || !strings.Contains(f0.Message, "auth_test.go:42") {
		t.Errorf("f0 message = %q", f0.Message)
	}
	f1 := rep.Failures[1]
	if f1.Suite != "pkg/auth" || f1.Name != "TestCrash" || f1.Message != "nil pointer dereference" {
		t.Errorf("f1 = %+v", f1)
	}
}

func TestParseJUnitBoundsAndSanitization(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	b.WriteString("<testsuite name=\"s\">")
	for range ci.MaxReportFailures + 25 {
		b.WriteString(`<testcase name="Test&#10;&lt;script&gt;" classname="pkg"><failure message="&#x202e;bad">` + strings.Repeat("A", 4000) + `</failure></testcase>`)
	}
	b.WriteString("</testsuite>")

	var rep ci.TestReport
	if err := parseJUnit(&rep, strings.NewReader(b.String())); err != nil {
		t.Fatalf("parseJUnit: %v", err)
	}
	if rep.Tests != ci.MaxReportFailures+25 || rep.Failed != ci.MaxReportFailures+25 {
		t.Errorf("counts = %d/%d", rep.Tests, rep.Failed)
	}
	if len(rep.Failures) != ci.MaxReportFailures {
		t.Errorf("retained failures = %d, want %d", len(rep.Failures), ci.MaxReportFailures)
	}
	f := rep.Failures[0]
	if f.Name != "Test <script>" {
		t.Errorf("sanitized name = %q, want %q", f.Name, "Test <script>")
	}
	if strings.ContainsRune(f.Message, '\u202e') || len(f.Message) > ci.MaxReportMessage {
		t.Errorf("message not bounded/sanitized: len=%d msg=%q", len(f.Message), f.Message)
	}
}

func TestParseCobertura(t *testing.T) {
	t.Parallel()

	// Standard Cobertura with external SYSTEM DOCTYPE and root attributes
	withAttrs := `<?xml version="1.0" ?>
<!DOCTYPE coverage SYSTEM "http://cobertura.sourceforge.net/xml/coverage-04.dtd">
<coverage lines-valid="20" lines-covered="15" line-rate="0.75">
  <packages/>
</coverage>`
	var rep ci.TestReport
	if err := parseCobertura(&rep, strings.NewReader(withAttrs)); err != nil {
		t.Fatalf("parseCobertura(attrs): %v", err)
	}
	if rep.Lines != 20 || rep.Covered != 15 {
		t.Errorf("attrs coverage = %d/%d, want 15/20", rep.Covered, rep.Lines)
	}

	// Fallback counting <line hits="..."/> when root attributes are omitted
	withLines := `<?xml version="1.0" ?>
<coverage line-rate="0.5">
  <packages><package name="p"><classes><class name="c"><lines>
    <line number="1" hits="3"/>
    <line number="2" hits="0"/>
    <line number="3" hits="1"/>
    <line number="4" hits="0"/>
  </lines></class></classes></package></packages>
</coverage>`
	var rep2 ci.TestReport
	if err := parseCobertura(&rep2, strings.NewReader(withLines)); err != nil {
		t.Fatalf("parseCobertura(lines): %v", err)
	}
	if rep2.Lines != 4 || rep2.Covered != 2 {
		t.Errorf("lines coverage = %d/%d, want 2/4", rep2.Covered, rep2.Lines)
	}
}

func TestParseGoCoverage(t *testing.T) {
	t.Parallel()

	// Includes duplicate block (as emitted by go test -coverpkg=./...)
	profile := strings.Join([]string{
		"mode: atomic",
		"github.com/org/repo/a.go:10.2,15.3 4 0",
		"github.com/org/repo/a.go:10.2,15.3 4 2",
		"github.com/org/repo/b.go:1.1,5.2 6 0",
		"github.com/org/repo/c.go:2.1,4.2 2 1",
		"",
	}, "\n")
	var rep ci.TestReport
	if err := parseGoCoverage(&rep, strings.NewReader(profile)); err != nil {
		t.Fatalf("parseGoCoverage: %v", err)
	}
	// Unique blocks: a.go (4 covered), b.go (6 uncovered), c.go (2 covered) => 6/12 = 50%
	if rep.Lines != 12 || rep.Covered != 6 {
		t.Errorf("go coverage = %d/%d, want 6/12", rep.Covered, rep.Lines)
	}
}

func TestHostileReportsRejected(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		parse func(*ci.TestReport, string) error
		input string
	}{
		{"junit empty", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, ""},
		{"junit truncated", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, "<testsuite><testcase name='a'>"},
		{"junit wrong root", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, "<html/>"},
		{"junit multiple roots", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, "<testsuite/><testsuite/>"},
		{"junit trailing text", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, "<testsuite/>junk"},
		{"junit nested testcase", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, "<testsuite><testcase name='a'><testcase name='b'/></testcase></testsuite>"},
		{"junit billion laughs DTD", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, `<!DOCTYPE x [<!ENTITY a "lol"><!ENTITY b "&a;&a;">]><testsuite>&b;</testsuite>`},
		{"junit unknown entity", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, `<testsuite><testcase name="&secret;"/></testsuite>`},
		{"junit excessive depth", func(r *ci.TestReport, s string) error { return parseJUnit(r, strings.NewReader(s)) }, strings.Repeat("<testsuite>", ci.MaxReportXMLDepth+5) + strings.Repeat("</testsuite>", ci.MaxReportXMLDepth+5)},
		{"cobertura empty", func(r *ci.TestReport, s string) error { return parseCobertura(r, strings.NewReader(s)) }, ""},
		{"cobertura missing data", func(r *ci.TestReport, s string) error { return parseCobertura(r, strings.NewReader(s)) }, `<coverage/>`},
		{"cobertura wrong root", func(r *ci.TestReport, s string) error { return parseCobertura(r, strings.NewReader(s)) }, `<testsuite/>`},
		{"cobertura covered > valid", func(r *ci.TestReport, s string) error { return parseCobertura(r, strings.NewReader(s)) }, `<coverage lines-valid="5" lines-covered="6"/>`},
		{"cobertura negative valid", func(r *ci.TestReport, s string) error { return parseCobertura(r, strings.NewReader(s)) }, `<coverage lines-valid="-1" lines-covered="0"/>`},
		{"cobertura internal DTD", func(r *ci.TestReport, s string) error { return parseCobertura(r, strings.NewReader(s)) }, `<!DOCTYPE coverage [<!ENTITY x "1">]><coverage lines-valid="1" lines-covered="1"/>`},
		{"cobertura excessive depth", func(r *ci.TestReport, s string) error { return parseCobertura(r, strings.NewReader(s)) }, "<coverage lines-valid='1' lines-covered='1'>" + strings.Repeat("<a>", ci.MaxReportXMLDepth+5) + strings.Repeat("</a>", ci.MaxReportXMLDepth+5) + "</coverage>"},
		{"go empty", func(r *ci.TestReport, s string) error { return parseGoCoverage(r, strings.NewReader(s)) }, ""},
		{"go bad mode", func(r *ci.TestReport, s string) error { return parseGoCoverage(r, strings.NewReader(s)) }, "mode: bogus\n"},
		{"go malformed line", func(r *ci.TestReport, s string) error { return parseGoCoverage(r, strings.NewReader(s)) }, "mode: set\nnot-a-valid-line\n"},
		{"go negative stmts", func(r *ci.TestReport, s string) error { return parseGoCoverage(r, strings.NewReader(s)) }, "mode: set\na.go:1.1,2.2 -1 1\n"},
		{"go bad span", func(r *ci.TestReport, s string) error { return parseGoCoverage(r, strings.NewReader(s)) }, "mode: set\na.go:bad 1 1\n"},
		{"go huge single line", func(r *ci.TestReport, s string) error { return parseGoCoverage(r, strings.NewReader(s)) }, "mode: set\n" + strings.Repeat("a", 70<<10) + ":1.1,2.2 1 1\n"},
		{"sarif empty", func(r *ci.TestReport, s string) error { return parseSARIF(r, strings.NewReader(s)) }, ""},
		{"sarif invalid json", func(r *ci.TestReport, s string) error { return parseSARIF(r, strings.NewReader(s)) }, "{not-json"},
		{"sarif trailing data", func(r *ci.TestReport, s string) error { return parseSARIF(r, strings.NewReader(s)) }, `{"version":"2.1.0","runs":[]}junk`},
		{"sarif wrong version", func(r *ci.TestReport, s string) error { return parseSARIF(r, strings.NewReader(s)) }, `{"version":"1.0.0","runs":[]}`},
		{"sarif missing runs", func(r *ci.TestReport, s string) error { return parseSARIF(r, strings.NewReader(s)) }, `{"version":"2.1.0"}`},
		{"sarif excessive depth", func(r *ci.TestReport, s string) error { return parseSARIF(r, strings.NewReader(s)) }, strings.Repeat(`{"a":`, ci.MaxReportJSONDepth+5) + "1" + strings.Repeat("}", ci.MaxReportJSONDepth+5)},
		{"sarif too many runs", func(r *ci.TestReport, s string) error { return parseSARIF(r, strings.NewReader(s)) }, `{"version":"2.1.0","runs":[` + strings.Repeat(`{},`, ci.MaxSARIFRuns) + `{}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rep ci.TestReport
			if err := tc.parse(&rep, tc.input); err == nil {
				t.Errorf("%s: expected error, got report %+v", tc.name, rep)
			}
		})
	}

	// Oversized file rejected by workspace size limit without reading entire file.
	t.Run("oversized file", func(t *testing.T) {
		ws := t.TempDir()
		p := filepath.Join(ws, "big.xml")
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(ci.MaxReportFileSize + 1); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		root, err := os.OpenRoot(ws)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		var rep ci.TestReport
		if _, err := parseWorkspaceReport(root, "big.xml", ci.MaxReportTotalRaw, &rep, parseJUnit); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Errorf("oversized file: err = %v", err)
		}
	})

	t.Run("oversized sarif file", func(t *testing.T) {
		ws := t.TempDir()
		p := filepath.Join(ws, "big.sarif")
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(ci.MaxSARIFFileSize + 1); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		root, err := os.OpenRoot(ws)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		var rep ci.TestReport
		if _, err := parseWorkspaceReportLimit(root, "big.sarif", ci.MaxSARIFFileSize, ci.MaxReportTotalRaw, &rep, parseSARIF); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Errorf("oversized sarif file: err = %v", err)
		}
	})
}

func TestParseSARIF(t *testing.T) {
	t.Parallel()

	// Includes UTF-8 BOM, string & numeric CVSS security-severity on rule & result,
	// level fallback, ruleIndex lookup, extensions rule, suppressed result, pass result,
	// and file:// URI normalization.
	sarif := "\xef\xbb\xbf" + `{
  "version": "2.1.0",
  "runs": [
    {
      "tool": {
        "driver": {
          "name": "gosec",
          "rules": [
            {
              "id": "G201",
              "shortDescription": {"text": "SQL query construction using format string"},
              "defaultConfiguration": {"level": "error"},
              "properties": {"security-severity": "9.8"}
            },
            {
              "id": "G401",
              "defaultConfiguration": {"level": "error"}
            }
          ]
        },
        "extensions": [
          {
            "name": "extra",
            "rules": [
              {
                "id": "EXT1",
                "properties": {"security-severity": 5.5}
              }
            ]
          }
        ]
      },
      "results": [
        {
          "ruleIndex": 0,
          "message": {"text": "Unsanitized SQL query"},
          "locations": [{"physicalLocation": {"artifactLocation": {"uri": "file://./internal/db/query.go"}, "region": {"startLine": 42}}}]
        },
        {
          "ruleId": "G401",
          "message": {"text": "Use of weak crypto MD5"},
          "locations": [{"physicalLocation": {"artifactLocation": {"uri": "pkg/hash.go"}, "region": {"startLine": 12}}}]
        },
        {
          "ruleId": "EXT1",
          "level": "note",
          "message": {"text": "Medium via numeric CVSS on extension rule"},
          "locations": [{"physicalLocation": {"artifactLocation": {"uri": "pkg/ext.go"}, "region": {"startLine": 7}}}]
        },
        {
          "ruleId": "L1",
          "level": "note",
          "message": {"text": "Low via level note"}
        },
        {
          "ruleId": "I1",
          "level": "none",
          "message": {"text": "Info via level none"}
        },
        {
          "ruleId": "SUP1",
          "level": "error",
          "message": {"text": "Suppressed finding"},
          "suppressions": [{"kind": "inSource", "status": "accepted"}]
        },
        {
          "ruleId": "REJ1",
          "level": "warning",
          "properties": {"security-severity": "7.5"},
          "message": {"text": "Rejected suppression still counts"},
          "suppressions": [{"kind": "inSource", "status": "rejected"}]
        },
        {
          "ruleId": "PASS1",
          "kind": "pass",
          "message": {"text": "Passed check should be ignored"}
        }
      ]
    }
  ]
}`
	var rep ci.TestReport
	if err := parseSARIF(&rep, strings.NewReader(sarif)); err != nil {
		t.Fatalf("parseSARIF: %v", err)
	}
	if rep.Security == nil {
		t.Fatal("expected non-nil Security report")
	}
	s := rep.Security
	if len(s.Tools) != 1 || s.Tools[0] != "gosec" {
		t.Errorf("tools = %+v", s.Tools)
	}
	if s.Critical != 1 || s.High != 2 || s.Medium != 1 || s.Low != 1 || s.Info != 1 || s.Total() != 6 {
		t.Errorf("counts = crit=%d high=%d med=%d low=%d info=%d total=%d", s.Critical, s.High, s.Medium, s.Low, s.Info, s.Total())
	}
	if len(s.Findings) != 6 {
		t.Fatalf("findings len = %d", len(s.Findings))
	}
	if f := s.Findings[0]; f.Severity != ci.SeverityCritical || f.RuleID != "G201" || f.File != "internal/db/query.go" || f.Line != 42 || f.Tool != "gosec" {
		t.Errorf("finding[0] = %+v", f)
	}
	if f := s.Findings[1]; f.Severity != ci.SeverityHigh || f.RuleID != "G401" {
		t.Errorf("finding[1] = %+v", f)
	}
	if f := s.Findings[2]; f.Severity != ci.SeverityHigh || f.RuleID != "REJ1" {
		t.Errorf("finding[2] = %+v", f)
	}
	if f := s.Findings[3]; f.Severity != ci.SeverityMedium || f.RuleID != "EXT1" {
		t.Errorf("finding[3] = %+v", f)
	}
	if f := s.Findings[4]; f.Severity != ci.SeverityLow || f.RuleID != "L1" {
		t.Errorf("finding[4] = %+v", f)
	}
	if f := s.Findings[5]; f.Severity != ci.SeverityInfo || f.RuleID != "I1" {
		t.Errorf("finding[5] = %+v", f)
	}
}

func TestParseSARIFPriorityAndBounds(t *testing.T) {
	t.Parallel()

	// 120 low findings followed by 4 critical findings: critical findings must NOT be dropped.
	var results []string
	for range 120 {
		results = append(results, `{"ruleId":"LOW","level":"note","message":{"text":"low finding"}}`)
	}
	for range 4 {
		results = append(results, `{"ruleId":"CRIT","level":"error","properties":{"security-severity":"9.9"},"message":{"text":"crit \u001b[31m<script>"}}`)
	}
	sarif := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"trivy"}},"results":[` + strings.Join(results, ",") + `]}]}`

	var rep ci.TestReport
	if err := parseSARIF(&rep, strings.NewReader(sarif)); err != nil {
		t.Fatalf("parseSARIF: %v", err)
	}
	s := rep.Security
	if s.Critical != 4 || s.Low != 120 || s.Total() != 124 {
		t.Errorf("counts = crit=%d low=%d total=%d", s.Critical, s.Low, s.Total())
	}
	if len(s.Findings) != ci.MaxSecurityFindings {
		t.Fatalf("retained = %d, want %d", len(s.Findings), ci.MaxSecurityFindings)
	}
	for i := range 4 {
		if s.Findings[i].Severity != ci.SeverityCritical {
			t.Errorf("finding[%d] severity = %s, want critical", i, s.Findings[i].Severity)
		}
		if strings.Contains(s.Findings[i].Message, "\x1b") {
			t.Errorf("ANSI leaked: %q", s.Findings[i].Message)
		}
	}
}

func TestCollectReportsWorkspaceConfinementAndUpload(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.xml")
	if err := os.WriteFile(outside, []byte(`<testsuite><testcase name="leaked"/></testsuite>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "out", "a.xml"), []byte(`<testsuite><testcase name="TestOK"/><testcase name="TestBad"><failure message="boom"/></testcase></testsuite>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "out", "escape.xml")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "cover.out"), []byte("mode: set\np/a.go:1.1,2.2 4 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "scan.sarif"), []byte(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"gosec"}},"results":[{"ruleId":"G101","level":"error","message":{"text":"Hardcoded creds"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"auth.go"},"region":{"startLine":9}}}]}]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var uploaded ci.TestReport
	var reqPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqPath = r.URL.RequestURI()
		if err := json.NewDecoder(r.Body).Decode(&uploaded); err != nil {
			t.Errorf("decode uploaded report: %v", err)
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	rn := &Runner{cfg: Config{Server: srv.URL, Token: "tok"}, http: srv.Client()}
	p := &ci.JobPayload{
		JobID:   42,
		Attempt: 3,
		Spec: ci.JobSpec{
			Reports: &ci.Reports{
				JUnit:      ci.StringList{"out/*.xml"},
				GoCoverage: ci.StringList{"cover.out"},
				SARIF:      ci.StringList{"scan.sarif"},
			},
		},
	}
	var log bytes.Buffer
	if err := rn.collectReports(context.Background(), p, ws, &log); err != nil {
		t.Fatalf("collectReports: %v", err)
	}
	if reqPath != "/api/v1/runner/jobs/42/report?attempt=3" {
		t.Errorf("request path = %q", reqPath)
	}
	if uploaded.Tests != 2 || uploaded.Failed != 1 || uploaded.Covered != 4 || uploaded.Lines != 4 {
		t.Errorf("uploaded = %+v", uploaded)
	}
	if len(uploaded.Failures) != 1 || uploaded.Failures[0].Name != "TestBad" || uploaded.Failures[0].Message != "boom" {
		t.Errorf("failures = %+v", uploaded.Failures)
	}
	if uploaded.Security == nil || uploaded.Security.High != 1 || len(uploaded.Security.Findings) != 1 || uploaded.Security.Findings[0].RuleID != "G101" {
		t.Errorf("security = %+v", uploaded.Security)
	}
	// The symlink escaping workspace must have been recorded as a problem and NEVER read.
	if len(uploaded.Problems) != 1 || !strings.Contains(uploaded.Problems[0], "escape.xml") {
		t.Errorf("expected symlink escape problem, got %+v", uploaded.Problems)
	}
}
