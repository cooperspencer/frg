package forge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

func TestReportSummariesDeltasAnnotationsPoliciesAndTrends(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	ctx := context.Background()
	admin, err := f.Store.UserByName(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "secapp", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCollaborator(ctx, admin, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}

	g := f.Git(r)
	sig := gitx.Signature{Name: "admin", Email: "admin@test"}
	baseSHA, err := g.WriteFiles(ctx, "main", map[string][]byte{"main.go": []byte("package main\nfunc main(){}\n")}, "init", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, "refs/heads/feat", baseSHA, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	prSHA, err := g.WriteFiles(ctx, "feat", map[string][]byte{"main.go": []byte("package main\nfunc main(){println(1)}\n")}, "feat", sig, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := f.OpenPR(ctx, bob, r, "main", r, "feat", "Add feature", "")
	if err != nil {
		t.Fatal(err)
	}

	// Register a runner so SaveTestReport can publish through PublishJobFile.
	tok, err := f.Store.CreateRunner(ctx, "r1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := f.Store.RunnerByToken(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	jobSpecBytes, _ := json.Marshal(ci.JobSpec{
		Key:     "check",
		Name:    "check",
		Image:   "golang:1.25",
		Reports: &ci.Reports{JUnit: ci.StringList{"junit.xml"}},
	})

	// 1. Base branch successful push run with clean baseline report (80% cov, 0 vulns, 1 SBOM pkg).
	baseRun, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "push",
		Ref: "refs/heads/main", SHA: baseSHA,
	}, admin.ID, []store.NewJob{{Key: "check", Name: "check", Spec: string(jobSpecBytes), Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = f.CI.Advance(ctx, baseRun.ID)
	baseJob, err := f.ClaimJob(ctx, rn.ID, []string{"docker"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SaveTestReport(ctx, baseJob, &ci.TestReport{
		HasTests: true, Tests: 10, Failed: 0, Covered: 80, Lines: 100,
		Security: &ci.SecurityReport{Tools: []string{"trivy"}},
		Secrets:  &ci.SecretReport{Tools: []string{"gitleaks"}, Total: 0},
		SBOM: &ci.SBOMReport{
			Formats: []string{"cyclonedx"}, TotalComponents: 1,
			Packages: []ci.SBOMComponent{{Name: "pkg-a", Version: "1.0.0", PURL: "pkg:golang/pkg-a@1.0.0"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.CI.JobFinished(ctx, baseJob, store.StatusSuccess, 0); err != nil {
		t.Fatal(err)
	}

	// Verify historical trend was recorded for base push run.
	trends, err := f.ReportTrends(ctx, admin, r, "main", "ci", 10)
	if err != nil || len(trends) != 1 {
		t.Fatalf("ReportTrends: len=%d err=%v", len(trends), err)
	}
	if trends[0].Covered != 80 || trends[0].Lines != 100 || trends[0].SBOMComponents != 1 {
		t.Fatalf("unexpected trend row: %+v", trends[0])
	}

	// 2. PR run with 1 failing test, coverage drop (70%), 1 critical Trivy vuln, 1 leaked secret, 2 SBOM pkgs.
	prRun, err := f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "pull_request",
		Ref: "refs/heads/feat", SHA: prSHA, PRNumber: pr.Number,
	}, bob.ID, []store.NewJob{{Key: "check", Name: "check", Spec: string(jobSpecBytes), Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = f.CI.Advance(ctx, prRun.ID)
	prJob, err := f.ClaimJob(ctx, rn.ID, []string{"docker"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SaveTestReport(ctx, prJob, &ci.TestReport{
		HasTests: true, Tests: 11, Failed: 1, Covered: 70, Lines: 100,
		Failures: []ci.TestFailure{{Suite: "pkg", Name: "TestMain", Message: "assert failed", File: "main.go", Line: 2}},
		Security: &ci.SecurityReport{
			Tools: []string{"trivy"}, Critical: 1,
			Findings: []ci.SecurityFinding{{
				Tool: "trivy", Category: "vuln", RuleID: "CVE-2025-9999", Severity: ci.SeverityCritical,
				Message: "Critical vuln", File: "main.go", Line: 2, Package: "pkg-b",
			}},
		},
		Secrets: &ci.SecretReport{
			Tools: []string{"gitleaks"}, Total: 1,
			Findings: []ci.SecretFinding{{Tool: "gitleaks", RuleID: "generic-api-key", File: "main.go", Line: 2, Message: "Secret detected"}},
		},
		SBOM: &ci.SBOMReport{
			Formats: []string{"cyclonedx"}, TotalComponents: 2,
			Packages: []ci.SBOMComponent{
				{Name: "pkg-a", Version: "1.0.0", PURL: "pkg:golang/pkg-a@1.0.0"},
				{Name: "pkg-b", Version: "2.0.0", PURL: "pkg:golang/pkg-b@2.0.0"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.CI.JobFinished(ctx, prJob, store.StatusSuccess, 0); err != nil {
		t.Fatal(err)
	}

	// Verify PR report deltas & pipeline summary.
	reps, err := f.PRReports(ctx, bob, r, pr)
	if err != nil || len(reps) != 1 {
		t.Fatalf("PRReports: len=%d err=%v", len(reps), err)
	}
	rep := reps[0]
	if rep.BaseTests == nil || rep.BaseTests.NewFailures != 1 {
		t.Fatalf("expected BaseTests with 1 new failure, got %+v", rep.BaseTests)
	}
	if rep.BaseSecurity == nil || rep.BaseSecurity.Critical != 1 || rep.BaseSecurity.NewFindings != 1 {
		t.Fatalf("expected BaseSecurity +1 critical, got %+v", rep.BaseSecurity)
	}
	if rep.BaseSecrets == nil || rep.BaseSecrets.NewSecrets != 1 {
		t.Fatalf("expected BaseSecrets +1 new secret, got %+v", rep.BaseSecrets)
	}
	if rep.BaseSBOM == nil || rep.BaseSBOM.Added != 1 || rep.BaseSBOM.Components != 1 {
		t.Fatalf("expected BaseSBOM +1 added, got %+v", rep.BaseSBOM)
	}

	sum := SummarizeReports(reps)
	if sum.Tests != 11 || sum.Failed != 1 || sum.VulnCritical != 1 || sum.Secrets != 1 || sum.SBOMComponents != 2 {
		t.Fatalf("unexpected PipelineReportSummary: %+v", sum)
	}

	// Verify PR annotations include secret, security, and test failure on main.go:2.
	anns, err := f.PRAnnotations(ctx, bob, r, pr)
	if err != nil || len(anns) != 3 {
		t.Fatalf("PRAnnotations: len=%d err=%v (%+v)", len(anns), err, anns)
	}

	// 3. Configure strict report merge policy and verify MergeBlockers blocks merge.
	zero := 0
	maxDrop := 5.0
	minCov := 75.0
	if err := f.SetProtection(ctx, admin, r, protect.Rule{
		Pattern:             "main",
		Push:                protect.PushWrite,
		MaxCriticalVulns:    &zero,
		BlockOnSecrets:      true,
		BlockOnTestFailures: true,
		MaxCoverageDrop:     &maxDrop,
		MinCoverage:         &minCov,
	}); err != nil {
		t.Fatal(err)
	}

	st, err := f.PRStatus(ctx, r, pr)
	if err != nil {
		t.Fatal(err)
	}
	blockers := f.MergeBlockers(ctx, bob, r, pr, st)
	joined := strings.Join(blockers, "\n")
	for _, want := range []string{"failing test", "critical security finding", "potential secret", "below required minimum", "coverage dropped"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected blocker containing %q, got:\n%s", want, joined)
		}
	}
}
