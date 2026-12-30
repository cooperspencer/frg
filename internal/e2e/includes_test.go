package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/gitx"
)

func TestPipelineIncludes(t *testing.T) {
	t.Parallel()

	a := newAPIEnv(t)
	a.f.Cfg.AnonymousRead = true
	ctx := t.Context()
	owner, _ := a.f.Store.UserByName(ctx, "owner")
	shared, err := a.f.CreateRepo(ctx, owner, "", "shared", "", false)
	if err != nil {
		t.Fatal(err)
	}
	sig := gitx.Signature{Name: "test", Email: "t@example.org"}
	sha, err := a.f.Git(shared).WriteFiles(ctx, "main", map[string][]byte{
		"test.yml":   []byte("inputs: {version: int}\njobs: {test: {image: x, steps: ['echo $INPUT_VERSION']}}"),
		"secret.yml": []byte("jobs: {test: {image: x, secrets: [KEY], steps: [x]}}"),
	}, "shared", sig, "")
	if err != nil {
		t.Fatal(err)
	}
	g := a.f.Git(a.r)
	ref, err := g.ResolveRef(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	include := fmt.Sprintf("{repo: owner/shared, ref: '%s', file: test.yml, with: {version: 3}}", sha)
	for _, tc := range []struct{ inc, want string }{
		{"local.yml, " + include, ""},
		{"cycle.yml", "cycle"},
		{"local.yml, local.yml", "duplicate"},
		{"../other.yml", "invalid pipeline path"},
		{"bad.yml", `include bad.yml: line 4: unknown key "tiemout" in jobs.bad`},
		{strings.Replace(include, "version: 3", "version: true", 1), "must be"},
		{strings.Replace(include, sha, "main", 1), "full commit"},
		{strings.Replace(include, "owner/shared", "owner/app", 1), "not found"},
		{strings.Replace(strings.Replace(include, "test.yml", "secret.yml", 1), ", with: {version: 3}", "", 1), "secrets"},
	} {
		ref, err = g.WriteFiles(ctx, "main", map[string][]byte{
			".frg.yml":  []byte("include: [" + tc.inc + "]"),
			"local.yml": []byte("jobs: {next: {image: x, needs: test, steps: [x]}}"),
			"cycle.yml": []byte("include: [cycle.yml]"),
			"bad.yml":   []byte("jobs:\n  bad:\n    image: x\n    tiemout: 5m\n    steps: [x]\n"),
		}, "pipeline", sig, ref)
		if err != nil {
			t.Fatal(err)
		}
		pipes, errs := a.f.CI.LoadPipelines(ctx, g, ref)
		if tc.want != "" {
			if !strings.Contains(fmt.Sprint(errs[".frg.yml"]), tc.want) {
				t.Errorf("%s: %v", tc.inc, errs)
			}
			continue
		}
		if len(errs) > 0 || len(pipes) != 1 {
			t.Fatalf("load: %v", errs)
		}
		jobs := pipes[".frg.yml"].Expand("ci")
		if len(jobs) != 2 || jobs[1].Env["INPUT_VERSION"] != "3" {
			t.Fatalf("jobs: %+v", jobs)
		}
	}
}
