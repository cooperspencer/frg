package e2e

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/sshd"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
)

// TestPipelineStrictValidation: parts of a pipeline file that have no effect
// (such as unknown keys) are rejected as errors with file and line numbers
// across runs, API, SSH CLI, Web UI, and TUI, while historical runs with
// stored warnings remain readable for backward compatibility.
func TestPipelineStrictValidation(t *testing.T) {
	t.Parallel()

	e := webEnv(t, func(c *config.Config) { c.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}} })
	ctx := context.Background()
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	e.push(t, "admin/app", map[string]string{
		".frg.yml":                 "name: ci\njobs:\n  a:\n    image: alpine:3\n    tiemout: 5m\n    steps: [\"echo hi\"]\n",
		".frg/pipelines/fine.yml":  "name: fine\non: {manual: true}\njobs:\n  a:\n    image: alpine:3\n    steps: [\"echo hi\"]\n",
		".frg/pipelines/empty.yml": "name: empty\non: {manual: true}\njobs:\n  a:\n    image: alpine:3\n    matrix: {v: []}\n    steps: [\"echo hi\"]\n",
	})
	const want = `line 5: unknown key "tiemout" in jobs.a`

	var run *store.Run
	runs, err := e.f.Store.Runs(ctx, r.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range runs {
		if x.File == ".frg.yml" {
			run = x
		}
	}
	if run == nil {
		t.Fatalf("no run of .frg.yml: %+v", runs)
	}
	if run.Status != store.StatusError || run.Error != want {
		t.Fatalf("run = %+v, want status=error error=%q", run, want)
	}

	// API: run details and ci/lint endpoint.
	var dto struct {
		Status string `json:"status"`
		File   string `json:"file"`
		Error  string `json:"error"`
	}
	if c := e.api("GET", "/api/v1/repos/admin/app/runs/"+fmt.Sprint(run.Number), nil, &dto); c != 200 || dto.Status != store.StatusError || dto.File != ".frg.yml" || dto.Error != want {
		t.Errorf("API run: %d %+v", c, dto)
	}
	var lintResp map[string]map[string]any
	if c := e.api("GET", "/api/v1/repos/admin/app/ci/lint", nil, &lintResp); c != 200 {
		t.Fatalf("API lint status %d", c)
	}
	if got, _ := lintResp[".frg.yml"]["error"].(string); got != want {
		t.Errorf("API lint .frg.yml = %+v, want error %q", lintResp[".frg.yml"], want)
	}
	if _, hasErr := lintResp[".frg/pipelines/fine.yml"]["error"]; hasErr {
		t.Errorf("API lint fine.yml unexpected error: %+v", lintResp[".frg/pipelines/fine.yml"])
	}
	if got, _ := lintResp[".frg/pipelines/empty.yml"]["error"].(string); !strings.Contains(got, `matrix "v" has no values`) {
		t.Errorf("API lint empty.yml = %+v", lintResp[".frg/pipelines/empty.yml"])
	}

	// SSH CLI: ci view and ci lint.
	cli := func(line ...string) (string, int) {
		var out bytes.Buffer
		c := &sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
		code := c.Run(line)
		return out.String(), code
	}
	viewOut, viewCode := cli("ci", "view", "admin/app", fmt.Sprint(run.Number))
	if viewCode != 0 {
		t.Errorf("ci view exit code = %d:\n%s", viewCode, viewOut)
	}
	has(t, "ci view", viewOut, "error (.frg.yml):", want)
	lintOut, lintCode := cli("ci", "lint", "admin/app")
	if lintCode == 0 {
		t.Errorf("ci lint returned exit code 0 for invalid pipelines:\n%s", lintOut)
	}
	has(t, "ci lint", lintOut, "error .frg.yml: "+want, "ok    .frg/pipelines/fine.yml", `matrix "v" has no values`)

	// Web UI: run page and lint page.
	const html = `line 5: unknown key &#34;tiemout&#34; in jobs.a`
	_, body, _ := e.page("/admin/app/runs/" + fmt.Sprint(run.Number))
	has(t, "run page", body, "<code>.frg.yml</code>", html)
	_, body, _ = e.page("/admin/app/runs/lint")
	has(t, "lint page", body, ".frg.yml", html, ">valid<", ">error<")

	// TUI: errored run page shows file and line-numbered error.
	c := &tui.Ctx{F: e.f, User: e.admin, St: tui.NewStyles(colorprofile.Ascii, true), Ctx: ctx}
	run, _ = e.f.Store.RunByNumber(ctx, r.ID, run.Number)
	app := tui.New(c, tui.NewRunPage(c, r, run))
	t.Cleanup(app.Close)
	app.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	app.Init()
	has(t, "TUI", app.View().Content, "Pipeline definition error (.frg.yml):", want)

	// Backward compatibility: historical runs with stored pipeline_runs.warnings still render cleanly.
	hist, err := e.f.Store.CreateRun(ctx, &store.Run{
		RepoID:   r.ID,
		Pipeline: "legacy",
		File:     ".frg.yml",
		Trigger:  "push",
		Ref:      "refs/heads/main",
		SHA:      run.SHA,
		Status:   store.StatusSuccess,
		Warnings: []string{want},
	}, e.admin.ID, []store.NewJob{{Key: "a", Name: "a", Spec: `{"key":"a","name":"a"}`}})
	if err != nil {
		t.Fatal(err)
	}
	var histDTO struct{ Warnings []string }
	if code := e.api("GET", "/api/v1/repos/admin/app/runs/"+fmt.Sprint(hist.Number), nil, &histDTO); code != 200 || len(histDTO.Warnings) != 1 || histDTO.Warnings[0] != want {
		t.Errorf("historical API warnings: %d %q", code, histDTO.Warnings)
	}
	histView, _ := cli("ci", "view", "admin/app", fmt.Sprint(hist.Number))
	has(t, "historical ci view", histView, ci.WarningNote, want)
	_, histBody, _ := e.page("/admin/app/runs/" + fmt.Sprint(hist.Number))
	has(t, "historical run page", histBody, ci.WarningNote, html)
}
