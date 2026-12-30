package e2e

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
)

func TestPullRequestReportsAcrossInterfaces(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(cfg *config.Config) {
		cfg.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}}
	})
	defer e.startRunner(t, "shell")()

	repo, work, url := pushRepo(t, e)
	pushFiles(t, work, url, "main", map[string]string{
		".frg.yml": `on:
  push:
    branches: [main]
  pull_request: {}
jobs:
  unit:
    image: alpine
    reports:
      junit: results.xml
      go-coverage: cover.out
    steps:
      - 'test "$FRG_TRIGGER" = push'
  cov:
    image: alpine
    reports:
      cobertura: cobertura.xml
    steps:
      - 'true'
`,
		"results.xml":   `<testsuite name="pkg/api"><testcase name="TestOK"/></testsuite>`,
		"cover.out":     "mode: set\np/a.go:1.1,2.2 4 1\n",
		"cobertura.xml": `<?xml version="1.0"?><coverage lines-valid="10" lines-covered="8"/>`,
	})
	e.waitRun("admin/app", lastRun(t, e, repo, "refs/heads/main").Number, store.StatusSuccess)

	// Open a PR where the unit job FAILS (non-zero exit), writes a failing test
	// with HTML/XSS payloads in both name and failure message, and drops coverage.
	pushFiles(t, work, url, "topic", map[string]string{
		"results.xml": `<testsuite name="pkg/api">
  <testcase name="TestOK"/>
  <testcase name="TestSkip"><skipped/></testcase>
  <testcase classname="pkg/api" name="Test&lt;script&gt;alert(1)&lt;/script&gt;">
    <failure message="expected &lt;b&gt;200&lt;/b&gt; got 500">assertion failed at handler_test.go:42</failure>
  </testcase>
</testsuite>`,
		"cover.out":     "mode: set\np/a.go:1.1,2.2 3 1\np/a.go:3.1,4.2 1 0\n",
		"cobertura.xml": `<?xml version="1.0"?><coverage lines-valid="10" lines-covered="6"/>`,
	})
	pr, err := e.f.OpenPR(t.Context(), e.admin, repo, "main", repo, "topic", "failing test report", "")
	if err != nil {
		t.Fatal(err)
	}
	run := lastRun(t, e, repo, "refs/pull/1/head")
	e.waitRun("admin/app", run.Number, store.StatusFailure)

	// Verify ci lint accepts the pipeline cleanly.
	var lintOut bytes.Buffer
	lintCLI := sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &lintOut, Err: &lintOut, Ctx: t.Context()}
	if code := lintCLI.Run([]string{"ci", "lint", "admin/app", "topic"}); code != 0 {
		t.Fatalf("ci lint failed (%d): %s", code, lintOut.String())
	}

	// 1. REST API: GET /pulls/1, GET /pulls/1/reports, GET /runs/{n}, GET /runs/{n}/reports
	type apiReport struct {
		Run           int64            `json:"run"`
		Pipeline      string           `json:"pipeline"`
		Job           string           `json:"job"`
		Tests         int              `json:"tests"`
		Passed        int              `json:"passed"`
		Failed        int              `json:"failed"`
		Skipped       int              `json:"skipped"`
		Coverage      *float64         `json:"coverage"`
		CoverageDelta *float64         `json:"coverage_delta"`
		Failures      []ci.TestFailure `json:"failures"`
		Summary       string           `json:"summary"`
	}
	var prStatus struct {
		Reports []apiReport `json:"reports"`
	}
	if code := e.api("GET", "/api/v1/repos/admin/app/pulls/1", nil, &prStatus); code != 200 || len(prStatus.Reports) != 2 {
		t.Fatalf("GET pulls/1 = %d: %+v", code, prStatus)
	}
	unitRep, covRep := prStatus.Reports[0], prStatus.Reports[1]
	if unitRep.Job != "unit" || unitRep.Tests != 3 || unitRep.Passed != 1 || unitRep.Failed != 1 || unitRep.Skipped != 1 {
		t.Errorf("unit API report counts: %+v", unitRep)
	}
	if unitRep.Coverage == nil || *unitRep.Coverage != 75 || unitRep.CoverageDelta == nil || *unitRep.CoverageDelta != -25 {
		t.Errorf("unit API coverage: %+v", unitRep)
	}
	if len(unitRep.Failures) != 1 || unitRep.Failures[0].Name != "Test<script>alert(1)</script>" || !strings.Contains(unitRep.Failures[0].Message, "expected <b>200</b> got 500") || !strings.Contains(unitRep.Failures[0].Message, "handler_test.go:42") {
		t.Errorf("unit API failures: %+v", unitRep.Failures)
	}
	if covRep.Job != "cov" || covRep.Coverage == nil || *covRep.Coverage != 60 || covRep.CoverageDelta == nil || *covRep.CoverageDelta != -20 {
		t.Errorf("cobertura API report: %+v", covRep)
	}

	var prReports []apiReport
	if code := e.api("GET", "/api/v1/repos/admin/app/pulls/1/reports", nil, &prReports); code != 200 || len(prReports) != 2 {
		t.Fatalf("GET pulls/1/reports = %d: %+v", code, prReports)
	}

	var runResp struct {
		Reports []apiReport `json:"reports"`
	}
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d", run.Number), nil, &runResp); code != 200 || len(runResp.Reports) != 2 {
		t.Fatalf("GET runs/%d = %d: %+v", run.Number, code, runResp)
	}
	var runReports []apiReport
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/reports", run.Number), nil, &runReports); code != 200 || len(runReports) != 2 {
		t.Fatalf("GET runs/%d/reports = %d: %+v", run.Number, code, runReports)
	}

	// 2. SSH CLI: pr view & ci view
	var cliOut bytes.Buffer
	cli := sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &cliOut, Err: &cliOut, Ctx: t.Context()}
	if code := cli.Run([]string{"pr", "view", "admin/app", "1"}); code != 0 {
		t.Fatalf("pr view failed (%d): %s", code, cliOut.String())
	}
	prCLI := cliOut.String()
	for _, want := range []string{
		"3 tests, 1 failed, 1 skipped · coverage 75.0% (-25.0 pp)",
		"coverage 60.0% (-20.0 pp)",
		"Test<script>alert(1)</script>",
		"expected <b>200</b> got 500",
	} {
		if !strings.Contains(prCLI, want) {
			t.Errorf("SSH CLI pr view missing %q:\n%s", want, prCLI)
		}
	}

	cliOut.Reset()
	if code := cli.Run([]string{"ci", "view", "admin/app", fmt.Sprint(run.Number)}); code != 0 {
		t.Fatalf("ci view failed (%d): %s", code, cliOut.String())
	}
	ciCLI := cliOut.String()
	for _, want := range []string{"3 tests, 1 failed, 1 skipped · coverage 75.0%", "Test<script>alert(1)</script>", "expected <b>200</b> got 500"} {
		if !strings.Contains(ciCLI, want) {
			t.Errorf("SSH CLI ci view missing %q:\n%s", want, ciCLI)
		}
	}

	// 3. TUI: PR view & Run view
	st := tui.NewStyles(colorprofile.Ascii, false)
	defer st.Close()
	tctx := &tui.Ctx{F: e.f, User: e.admin, St: st, Ctx: t.Context()}

	prPage := tui.NewIssuePage(tctx, repo, pr)
	prPage.Init()
	prPage.SetSize(140, 40)
	prTUI := ansi.Strip(prPage.View())
	for _, want := range []string{
		"3 tests, 1 failed, 1 skipped · coverage 75.0% (-25.0 pp)",
		"coverage 60.0% (-20.0 pp)",
		"Test<script>alert(1)</script>",
		"expected <b>200</b> got 500",
	} {
		if !strings.Contains(prTUI, want) {
			t.Errorf("TUI PR view missing %q:\n%s", want, prTUI)
		}
	}

	runPage := tui.NewRunPage(tctx, repo, run)
	defer runPage.Close()
	runPage.SetSize(140, 40)
	runPage.Init()
	runTUI := ansi.Strip(runPage.View())
	for _, want := range []string{"3 tests, 1 failed, 1 skipped · coverage 75.0%", "Test<script>alert(1)</script>", "expected <b>200</b> got 500"} {
		if !strings.Contains(runTUI, want) {
			t.Errorf("TUI Run view missing %q:\n%s", want, runTUI)
		}
	}

	// 4. Web UI: PR view & Run view (strict HTML escaping!)
	code, html, _ := e.page("/admin/app/pulls/1")
	if code != 200 {
		t.Fatalf("Web PR view = %d", code)
	}
	if strings.Contains(html, "<script>alert(1)</script>") || strings.Contains(html, "<b>200</b>") {
		t.Fatalf("Web PR view leaked unescaped HTML:\n%s", html)
	}
	for _, want := range []string{
		"3 tests, 1 failed, 1 skipped · coverage 75.0% (-25.0 pp)",
		"coverage 60.0% (-20.0 pp)",
		"Test&lt;script&gt;alert(1)&lt;/script&gt;",
		"expected &lt;b&gt;200&lt;/b&gt; got 500",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("Web PR view missing %q:\n%s", want, html)
		}
	}

	code, runHTML, _ := e.page(fmt.Sprintf("/admin/app/runs/%d", run.Number))
	if code != 200 {
		t.Fatalf("Web Run view = %d", code)
	}
	if strings.Contains(runHTML, "<script>alert(1)</script>") || strings.Contains(runHTML, "<b>200</b>") {
		t.Fatalf("Web Run view leaked unescaped HTML:\n%s", runHTML)
	}
	for _, want := range []string{
		"3 tests, 1 failed, 1 skipped · coverage 75.0%",
		"Test&lt;script&gt;alert(1)&lt;/script&gt;",
		"expected &lt;b&gt;200&lt;/b&gt; got 500",
	} {
		if !strings.Contains(runHTML, want) {
			t.Errorf("Web Run view missing %q:\n%s", want, runHTML)
		}
	}
}

func TestSecurityReportsAcrossInterfaces(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(cfg *config.Config) {
		cfg.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}}
	})
	defer e.startRunner(t, "shell")()

	repo, work, url := pushRepo(t, e)
	baseSARIF := `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "gosec", "rules": [
      {"id": "G401", "defaultConfiguration": {"level": "error"}},
      {"id": "G304", "defaultConfiguration": {"level": "warning"}}
    ]}},
    "results": [
      {"ruleId": "G401", "message": {"text": "Weak MD5 hash"}, "locations": [{"physicalLocation": {"artifactLocation": {"uri": "pkg/hash.go"}, "region": {"startLine": 10}}}]},
      {"ruleId": "G304", "message": {"text": "File path taint"}, "locations": [{"physicalLocation": {"artifactLocation": {"uri": "pkg/io.go"}, "region": {"startLine": 22}}}]}
    ]
  }]
}`
	pushFiles(t, work, url, "main", map[string]string{
		".frg.yml": `on:
  push:
    branches: [main]
  pull_request: {}
jobs:
  scan:
    image: alpine
    reports:
      sarif: scan.sarif
    steps:
      - 'true'
`,
		"scan.sarif": baseSARIF,
	})
	e.waitRun("admin/app", lastRun(t, e, repo, "refs/heads/main").Number, store.StatusSuccess)

	// PR fixes G304 (medium), keeps G401 (high, shifted line), and introduces a
	// critical finding containing HTML/XSS payloads.
	prSARIF := `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "gosec", "rules": [
      {"id": "G201", "properties": {"security-severity": "9.8"}},
      {"id": "G401", "defaultConfiguration": {"level": "error"}}
    ]}},
    "results": [
      {"ruleId": "G201", "message": {"text": "SQL injection <script>alert(1)</script>"}, "locations": [{"physicalLocation": {"artifactLocation": {"uri": "internal/db/<b>query</b>.go"}, "region": {"startLine": 42}}}]},
      {"ruleId": "G401", "message": {"text": "Weak MD5 hash"}, "locations": [{"physicalLocation": {"artifactLocation": {"uri": "pkg/hash.go"}, "region": {"startLine": 18}}}]}
    ]
  }]
}`
	pushFiles(t, work, url, "sec-pr", map[string]string{
		"scan.sarif": prSARIF,
	})
	pr, err := e.f.OpenPR(t.Context(), e.admin, repo, "main", repo, "sec-pr", "security scan PR", "")
	if err != nil {
		t.Fatal(err)
	}
	run := lastRun(t, e, repo, "refs/pull/1/head")
	e.waitRun("admin/app", run.Number, store.StatusSuccess)

	// Verify ci lint accepts reports.sarif without warnings.
	var lintOut bytes.Buffer
	lintCLI := sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &lintOut, Err: &lintOut, Ctx: t.Context()}
	if code := lintCLI.Run([]string{"ci", "lint", "admin/app", "sec-pr"}); code != 0 {
		t.Fatalf("ci lint failed (%d): %s", code, lintOut.String())
	}

	// 1. REST API: pulls/1, pulls/1/reports, runs/{n}, runs/{n}/reports
	type apiReport struct {
		Job           string               `json:"job"`
		Security      *ci.SecurityReport   `json:"security"`
		SecurityDelta *forge.SecurityDelta `json:"security_delta"`
		Summary       string               `json:"summary"`
	}
	var prStatus struct {
		Reports []apiReport `json:"reports"`
	}
	if code := e.api("GET", "/api/v1/repos/admin/app/pulls/1", nil, &prStatus); code != 200 || len(prStatus.Reports) != 1 {
		t.Fatalf("GET pulls/1 = %d: %+v", code, prStatus)
	}
	rep := prStatus.Reports[0]
	if rep.Job != "scan" || rep.Security == nil || rep.Security.Critical != 1 || rep.Security.High != 1 || rep.Security.Total() != 2 {
		t.Fatalf("PR API security report: %+v", rep)
	}
	if rep.SecurityDelta == nil || rep.SecurityDelta.Critical != 1 || rep.SecurityDelta.Medium != -1 || rep.SecurityDelta.NewFindings != 1 || rep.SecurityDelta.FixedFindings != 1 {
		t.Errorf("PR API security delta: %+v", rep.SecurityDelta)
	}
	if len(rep.Security.Findings) != 2 || !rep.Security.Findings[0].New || rep.Security.Findings[0].RuleID != "G201" || rep.Security.Findings[1].New {
		t.Errorf("PR API findings: %+v", rep.Security.Findings)
	}
	if rep.Summary != "security: 1 critical, 1 high (+1 critical, -1 medium)" {
		t.Errorf("PR API summary = %q", rep.Summary)
	}

	var prReports []apiReport
	if code := e.api("GET", "/api/v1/repos/admin/app/pulls/1/reports", nil, &prReports); code != 200 || len(prReports) != 1 || prReports[0].Security == nil {
		t.Fatalf("GET pulls/1/reports = %d: %+v", code, prReports)
	}

	var runResp struct {
		Reports []apiReport `json:"reports"`
	}
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d", run.Number), nil, &runResp); code != 200 || len(runResp.Reports) != 1 || runResp.Reports[0].Security == nil {
		t.Fatalf("GET runs/%d = %d: %+v", run.Number, code, runResp)
	}
	var runReports []apiReport
	if code := e.api("GET", fmt.Sprintf("/api/v1/repos/admin/app/runs/%d/reports", run.Number), nil, &runReports); code != 200 || len(runReports) != 1 || runReports[0].Security == nil {
		t.Fatalf("GET runs/%d/reports = %d: %+v", run.Number, code, runReports)
	}

	// 2. SSH CLI: pr view & ci view
	var cliOut bytes.Buffer
	cli := sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &cliOut, Err: &cliOut, Ctx: t.Context()}
	if code := cli.Run([]string{"pr", "view", "admin/app", "1"}); code != 0 {
		t.Fatalf("pr view failed (%d): %s", code, cliOut.String())
	}
	prCLI := cliOut.String()
	for _, want := range []string{
		"security: 1 critical, 1 high (+1 critical, -1 medium)",
		"[CRITICAL] [new] G201 (internal/db/<b>query</b>.go:42): SQL injection <script>alert(1)</script> [gosec]",
		"[HIGH] G401 (pkg/hash.go:18): Weak MD5 hash [gosec]",
	} {
		if !strings.Contains(prCLI, want) {
			t.Errorf("SSH CLI pr view missing %q:\n%s", want, prCLI)
		}
	}

	cliOut.Reset()
	if code := cli.Run([]string{"ci", "view", "admin/app", fmt.Sprint(run.Number)}); code != 0 {
		t.Fatalf("ci view failed (%d): %s", code, cliOut.String())
	}
	ciCLI := cliOut.String()
	for _, want := range []string{
		"security: 1 critical, 1 high",
		"[CRITICAL] G201 (internal/db/<b>query</b>.go:42): SQL injection <script>alert(1)</script> [gosec]",
	} {
		if !strings.Contains(ciCLI, want) {
			t.Errorf("SSH CLI ci view missing %q:\n%s", want, ciCLI)
		}
	}

	// 3. TUI: PR view & Run view
	st := tui.NewStyles(colorprofile.Ascii, false)
	defer st.Close()
	tctx := &tui.Ctx{F: e.f, User: e.admin, St: st, Ctx: t.Context()}

	prPage := tui.NewIssuePage(tctx, repo, pr)
	prPage.Init()
	prPage.SetSize(160, 40)
	prTUI := ansi.Strip(prPage.View())
	for _, want := range []string{
		"security: 1 critical, 1 high (+1 critical, -1 medium)",
		"[CRITICAL] [new] G201",
		"Weak MD5 hash",
	} {
		if !strings.Contains(prTUI, want) {
			t.Errorf("TUI PR view missing %q:\n%s", want, prTUI)
		}
	}

	runPage := tui.NewRunPage(tctx, repo, run)
	defer runPage.Close()
	runPage.SetSize(160, 40)
	runPage.Init()
	runTUI := ansi.Strip(runPage.View())
	for _, want := range []string{
		"security: 1 critical, 1 high",
		"[CRITICAL] G201",
		"Weak MD5 hash",
	} {
		if !strings.Contains(runTUI, want) {
			t.Errorf("TUI Run view missing %q:\n%s", want, runTUI)
		}
	}

	// 4. Web UI: PR view & Run view (strict HTML escaping!)
	code, html, _ := e.page("/admin/app/pulls/1")
	if code != 200 {
		t.Fatalf("Web PR view = %d", code)
	}
	if strings.Contains(html, "<script>alert(1)</script>") || strings.Contains(html, "<b>query</b>") {
		t.Fatalf("Web PR view leaked unescaped HTML:\n%s", html)
	}
	for _, want := range []string{
		"security: 1 critical, 1 high (&#43;1 critical, -1 medium)",
		"sev-critical",
		"G201",
		"SQL injection &lt;script&gt;alert(1)&lt;/script&gt;",
		"internal/db/&lt;b&gt;query&lt;/b&gt;.go:42",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("Web PR view missing %q:\n%s", want, html)
		}
	}

	code, runHTML, _ := e.page(fmt.Sprintf("/admin/app/runs/%d", run.Number))
	if code != 200 {
		t.Fatalf("Web Run view = %d", code)
	}
	if strings.Contains(runHTML, "<script>alert(1)</script>") || strings.Contains(runHTML, "<b>query</b>") {
		t.Fatalf("Web Run view leaked unescaped HTML:\n%s", runHTML)
	}
	for _, want := range []string{
		"security: 1 critical, 1 high",
		"sev-critical",
		"G201",
		"SQL injection &lt;script&gt;alert(1)&lt;/script&gt;",
	} {
		if !strings.Contains(runHTML, want) {
			t.Errorf("Web Run view missing %q:\n%s", want, runHTML)
		}
	}
}
