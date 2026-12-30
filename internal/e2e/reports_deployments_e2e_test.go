package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

func TestReportsAnnotationsTrendsAndDeploymentsE2E(t *testing.T) {
	t.Parallel()

	e := webEnv(t, nil)
	ctx := context.Background()
	b := e.signIn(t, e.admin)

	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "releaseapp", "", false)
	if err != nil {
		t.Fatal(err)
	}
	g := e.f.Git(r)
	sig := gitx.Signature{Name: "admin", Email: "admin@test"}
	baseSHA, err := g.WriteFiles(ctx, "main", map[string][]byte{"app.go": []byte("package main\nfunc main(){}\n")}, "init", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, "refs/heads/feat", baseSHA, gitx.ZeroSHA); err != nil {
		t.Fatal(err)
	}
	prSHA, err := g.WriteFiles(ctx, "feat", map[string][]byte{"app.go": []byte("package main\nfunc main(){println(\"hi\")}\n")}, "feat", sig, baseSHA)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := e.f.OpenPR(ctx, e.admin, r, "main", r, "feat", "Add greeting", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Configure environment with variables, lock/unlock, and check audit via API & Web UI.
	code, body := apiJSON(t, "PUT", e.srv.URL+"/api/v1/repos/admin/releaseapp/environments/prod", e.token, map[string]any{
		"url":                "https://prod.example.com",
		"refs":               []string{"refs/heads/main"},
		"required_approvals": 1,
		"protected_only":     false,
	})
	if code != 200 {
		t.Fatalf("PUT env: %d %s", code, body)
	}
	code, body = apiJSON(t, "PUT", e.srv.URL+"/api/v1/repos/admin/releaseapp/environments/prod/variables/KUBE_NS", e.token, map[string]any{
		"value": "prod-eu-1",
	})
	if code != 204 {
		t.Fatalf("PUT env var: %d %s", code, body)
	}
	code, body = apiJSON(t, "GET", e.srv.URL+"/api/v1/repos/admin/releaseapp/environments/prod/variables", e.token, nil)
	if code != 200 || !strings.Contains(string(body), "prod-eu-1") {
		t.Fatalf("GET env vars: %d %s", code, body)
	}
	code, body = apiJSON(t, "POST", e.srv.URL+"/api/v1/repos/admin/releaseapp/environments/prod/lock", e.token, map[string]any{"locked": true})
	if code != 200 || !strings.Contains(string(body), `"locked": true`) {
		t.Fatalf("POST env lock: %d %s", code, body)
	}
	code, body = apiJSON(t, "GET", e.srv.URL+"/api/v1/repos/admin/releaseapp/deployments/audit?env=prod", e.token, nil)
	if code != 200 || !strings.Contains(string(body), "variable_set") || !strings.Contains(string(body), "locked") {
		t.Fatalf("GET deployment audit: %d %s", code, body)
	}

	// 2. Upload rich report (JUnit + Coverage + Trivy + CycloneDX + Gitleaks) for push run and PR run.
	rnTok, err := e.f.Store.CreateRunner(ctx, "ci-runner", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, _ := e.f.Store.RunnerByToken(ctx, rnTok)
	jobSpec, _ := json.Marshal(ci.JobSpec{
		Key:   "scan",
		Name:  "scan",
		Image: "alpine:3.20",
		Reports: &ci.Reports{
			JUnit:     ci.StringList{"junit.xml"},
			LCOV:      ci.StringList{"lcov.info"},
			Trivy:     ci.StringList{"trivy.json"},
			CycloneDX: ci.StringList{"sbom.json"},
			Secrets:   ci.StringList{"gitleaks.json"},
		},
	})
	baseRun, err := e.f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "push",
		Ref: "refs/heads/main", SHA: baseSHA,
	}, e.admin.ID, []store.NewJob{{Key: "scan", Name: "scan", Spec: string(jobSpec), Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.f.CI.Advance(ctx, baseRun.ID)
	baseJob, err := e.f.ClaimJob(ctx, rn.ID, []string{"docker"})
	if err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, "POST", fmt.Sprintf("%s/api/v1/runner/jobs/%d/report?attempt=%d", e.srv.URL, baseJob.ID, baseJob.Attempt), rnTok, &ci.TestReport{
		HasTests: true, Tests: 5, Failed: 0, Covered: 90, Lines: 100,
		SBOM: &ci.SBOMReport{Formats: []string{"cyclonedx"}, TotalComponents: 4},
	})
	if code != 204 {
		t.Fatalf("upload base report: %d %s", code, body)
	}
	_ = e.f.CI.JobFinished(ctx, baseJob, store.StatusSuccess, 0)

	// Verify run summary + trends API + Web UI trends page.
	code, body = apiJSON(t, "GET", fmt.Sprintf("%s/api/v1/repos/admin/releaseapp/runs/%d", e.srv.URL, baseRun.Number), e.token, nil)
	if code != 200 || !strings.Contains(string(body), `"report_summary"`) || !strings.Contains(string(body), `"sbom_components": 4`) {
		t.Fatalf("GET run with report_summary: %d %s", code, body)
	}
	code, body = apiJSON(t, "GET", e.srv.URL+"/api/v1/repos/admin/releaseapp/reports/trends?ref=main", e.token, nil)
	if code != 200 || !strings.Contains(string(body), `"sbom_components": 4`) {
		t.Fatalf("GET report trends: %d %s", code, body)
	}
	trendsHTML := b.ok("trends page", 200, "/admin/releaseapp/runs/trends")(b.get("/admin/releaseapp/runs/trends"))
	has(t, "trends HTML", trendsHTML, "90.0%", "Report trends")

	// PR run with inline annotation on app.go:2.
	prRun, err := e.f.Store.CreateRun(ctx, &store.Run{
		RepoID: r.ID, Pipeline: "ci", File: ".frg.yml", Trigger: "pull_request",
		Ref: "refs/heads/feat", SHA: prSHA, PRNumber: pr.Number,
	}, e.admin.ID, []store.NewJob{{Key: "scan", Name: "scan", Spec: string(jobSpec), Labels: []string{"docker"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.f.CI.Advance(ctx, prRun.ID)
	prJob, err := e.f.ClaimJob(ctx, rn.ID, []string{"docker"})
	if err != nil {
		t.Fatal(err)
	}
	code, body = apiJSON(t, "POST", fmt.Sprintf("%s/api/v1/runner/jobs/%d/report?attempt=%d", e.srv.URL, prJob.ID, prJob.Attempt), rnTok, &ci.TestReport{
		HasTests: true, Tests: 5, Failed: 0, Covered: 85, Lines: 100,
		Security: &ci.SecurityReport{
			Tools: []string{"trivy"}, Critical: 1,
			Findings: []ci.SecurityFinding{{
				Tool: "trivy", Category: "misconfig", RuleID: "AVD-001", Severity: ci.SeverityCritical,
				Message: "Avoid debug print", File: "app.go", Line: 2,
			}},
		},
		Secrets: &ci.SecretReport{
			Tools: []string{"gitleaks"}, Total: 1,
			Findings: []ci.SecretFinding{{Tool: "gitleaks", RuleID: "demo-key", File: "app.go", Line: 2, Message: "Demo secret detected"}},
		},
	})
	if code != 204 {
		t.Fatalf("upload PR report: %d %s", code, body)
	}
	_ = e.f.CI.JobFinished(ctx, prJob, store.StatusSuccess, 0)

	// Verify PR annotations API AND inline annotation rendering in PR Files Changed diff HTML!
	code, body = apiJSON(t, "GET", fmt.Sprintf("%s/api/v1/repos/admin/releaseapp/pulls/%d/annotations", e.srv.URL, pr.Number), e.token, nil)
	if code != 200 || !strings.Contains(string(body), "AVD-001") || !strings.Contains(string(body), "demo-key") {
		t.Fatalf("GET PR annotations: %d %s", code, body)
	}
	diffHTML := b.ok("PR diff annotations", 200, fmt.Sprintf("/admin/releaseapp/pulls/%d/files", pr.Number))(b.get(fmt.Sprintf("/admin/releaseapp/pulls/%d/files", pr.Number)))
	has(t, "inline diff annotations", diffHTML, "AVD-001", "Avoid debug print", "Demo secret detected")

	// Verify report merge policy via API PUT /protections/main.
	code, body = apiJSON(t, "PUT", e.srv.URL+"/api/v1/repos/admin/releaseapp/protections/main", e.token, map[string]any{
		"push":               "write",
		"max_critical_vulns": 0,
		"block_on_secrets":   true,
	})
	if code != 200 {
		t.Fatalf("PUT protection policy: %d %s", code, body)
	}
	code, body = apiJSON(t, "GET", fmt.Sprintf("%s/api/v1/repos/admin/releaseapp/pulls/%d", e.srv.URL, pr.Number), e.token, nil)
	if code != 200 || !strings.Contains(string(body), "critical security finding") || !strings.Contains(string(body), "potential secret") {
		t.Fatalf("GET PR merge blockers: %d %s", code, body)
	}

	// Verify Web UI Deployments page renders audit log cleanly.
	depHTML := b.ok("deployments page", 200, "/admin/releaseapp/deployments?env=prod")(b.get("/admin/releaseapp/deployments?env=prod"))
	has(t, "deployments audit HTML", depHTML, "Audit log", "variable_set", "locked")
}
