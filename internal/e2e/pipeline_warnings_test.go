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

// TestPipelineWarnings: parts of a pipeline file that have no effect show up
// in every interface, and the pipeline still runs.
func TestPipelineWarnings(t *testing.T) {
	e := webEnv(t, func(c *config.Config) { c.CI.RunnerRepos = map[string][]string{"test-shell": {"admin/app"}} })
	ctx := context.Background()
	r, err := e.f.CreateRepo(ctx, e.admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	e.startRunner(t, "shell")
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
		if x.Pipeline == "ci" {
			run = x
		}
	}
	if run == nil {
		t.Fatalf("no run of ci: %+v", runs)
	}
	e.waitRun("admin/app", run.Number, store.StatusSuccess)

	var dto struct{ Warnings []string }
	if c := e.api("GET", "/api/v1/repos/admin/app/runs/"+fmt.Sprint(run.Number), nil, &dto); c != 200 || len(dto.Warnings) != 1 || dto.Warnings[0] != want {
		t.Errorf("API: %d %q", c, dto.Warnings)
	}

	cli := func(line ...string) string {
		var out bytes.Buffer
		c := &sshd.CLI{F: e.f, User: e.admin, In: strings.NewReader(""), Out: &out, Err: &out, Ctx: ctx}
		c.Run(line)
		return out.String()
	}
	has(t, "ci view", cli("ci", "view", "admin/app", fmt.Sprint(run.Number)), ci.WarningNote, want)
	lint := cli("ci", "lint", "admin/app")
	has(t, "ci lint", lint, "ok    .frg.yml", want, "ok    .frg/pipelines/fine.yml", `matrix "v" has no values`)
	if strings.Count(lint, ci.WarningNote) != 1 {
		t.Errorf("only one file has warnings: %s", lint)
	}

	const html = `line 5: unknown key &#34;tiemout&#34; in jobs.a`
	_, body, _ := e.page("/admin/app/runs/" + fmt.Sprint(run.Number))
	has(t, "run page", body, ci.WarningNote, html)
	_, body, _ = e.page("/admin/app/runs/lint")
	has(t, "lint page", body, html, ">warnings<", ">valid<", ">error<")

	c := &tui.Ctx{F: e.f, User: e.admin, St: tui.NewStyles(colorprofile.Ascii, true), Ctx: ctx}
	run, _ = e.f.Store.RunByNumber(ctx, r.ID, run.Number)
	app := tui.New(c, tui.NewRunPage(c, r, run))
	t.Cleanup(app.Close)
	app.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	app.Init()
	has(t, "TUI", app.View().Content, "Parts of this pipeline file have no effect", want)
}
