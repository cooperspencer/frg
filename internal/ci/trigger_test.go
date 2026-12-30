package ci

import (
	"fmt"
	"strings"
	"testing"
)

func TestTriggerSpecValid(t *testing.T) {
	t.Parallel()

	yaml := `
jobs:
  build:
    image: alpine
    steps: [echo build]
  child_depend:
    needs: [build]
    trigger:
      include: ci/child.yml
      strategy: depend
      inputs:
        TARGET: linux
        arch: amd64
  child_fire:
    trigger:
      include: ci/fire.yml
      strategy: fire
  child_default:
    trigger:
      include: ci/default.yml
  downstream:
    needs: [child_depend]
    trigger:
      project: owner/other-repo
      branch: main
      pipeline: deploy.yml
      strategy: depend
      inputs:
        VERSION: "1.2.3"
  matrix_child:
    matrix:
      target: [linux, darwin]
    trigger:
      include: ci/${{ matrix.target }}.yml
      strategy: depend
      inputs:
        TARGET: ${{ matrix.target }}
`
	p, err := Parse([]byte(yaml))
	if err != nil {
		t.Fatalf("Parse valid trigger pipeline: %v", err)
	}
	specs := p.Expand("ci")
	if len(specs) != 7 {
		t.Fatalf("expected 7 expanded jobs, got %d", len(specs))
	}
	byKey := map[string][]JobSpec{}
	for _, s := range specs {
		byKey[s.Key] = append(byKey[s.Key], s)
	}
	if tr := byKey["child_depend"][0].Trigger; tr == nil || tr.Include != "ci/child.yml" || !tr.Depend() || tr.Inputs["TARGET"] != "linux" {
		t.Fatalf("child_depend trigger = %+v", tr)
	}
	if tr := byKey["child_fire"][0].Trigger; tr == nil || tr.Depend() {
		t.Fatalf("child_fire should not depend: %+v", tr)
	}
	if tr := byKey["downstream"][0].Trigger; tr == nil || tr.Project != "owner/other-repo" || tr.Branch != "main" || tr.Pipeline != "deploy.yml" || !tr.Depend() || tr.Inputs["VERSION"] != "1.2.3" {
		t.Fatalf("downstream trigger = %+v", tr)
	}
	if len(byKey["matrix_child"]) != 2 {
		t.Fatalf("expected 2 matrix_child cells, got %d", len(byKey["matrix_child"]))
	}
	gotIncludes := []string{byKey["matrix_child"][0].Trigger.Include, byKey["matrix_child"][1].Trigger.Include}
	if gotIncludes[0] != "ci/darwin.yml" && gotIncludes[0] != "ci/linux.yml" {
		t.Fatalf("unexpected matrix includes: %v", gotIncludes)
	}
}

func TestTriggerSpecValidationErrors(t *testing.T) {
	t.Parallel()

	tooManyInputs := strings.Builder{}
	tooManyInputs.WriteString("jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      inputs:\n")
	for i := 0; i <= MaxTriggerInputs; i++ {
		fmt.Fprintf(&tooManyInputs, "        K%d: v\n", i)
	}

	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "unknown key in trigger",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      bogus: true\n",
			want: `unknown key "bogus" in jobs.t.trigger`,
		},
		{
			name: "null trigger",
			yaml: "jobs:\n  t:\n    trigger:\n",
			want: "trigger requires include or project",
		},
		{
			name: "empty trigger",
			yaml: "jobs:\n  t:\n    trigger: {}\n",
			want: "trigger requires either include or project",
		},
		{
			name: "both include and project",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      project: owner/other\n",
			want: "cannot set both include and project",
		},
		{
			name: "branch with include",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      branch: main\n",
			want: "only valid with trigger project",
		},
		{
			name: "pipeline with include",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      pipeline: deploy.yml\n",
			want: "only valid with trigger project",
		},
		{
			name: "invalid strategy",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      strategy: wait\n",
			want: "trigger strategy",
		},
		{
			name: "include path traversal",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ../secret.yml\n",
			want: "must be a relative path",
		},
		{
			name: "include leading slash",
			yaml: "jobs:\n  t:\n    trigger:\n      include: /etc/passwd\n",
			want: "must be a relative path",
		},
		{
			name: "invalid project format",
			yaml: "jobs:\n  t:\n    trigger:\n      project: just-a-repo\n",
			want: "must be owner/repo",
		},
		{
			name: "invalid project extra slash",
			yaml: "jobs:\n  t:\n    trigger:\n      project: a/b/c\n",
			want: "must be owner/repo",
		},
		{
			name: "invalid branch",
			yaml: "jobs:\n  t:\n    trigger:\n      project: owner/repo\n      branch: ../bad\n",
			want: "trigger branch",
		},
		{
			name: "invalid pipeline traversal",
			yaml: "jobs:\n  t:\n    trigger:\n      project: owner/repo\n      pipeline: ../bad.yml\n",
			want: "must be a relative path",
		},
		{
			name: "invalid input name",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      inputs:\n        1BAD: val\n",
			want: "trigger input",
		},
		{
			name: "duplicate case-insensitive input name",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      inputs:\n        foo: a\n        FOO: b\n",
			want: "duplicate trigger input",
		},
		{
			name: "too many inputs",
			yaml: tooManyInputs.String(),
			want: "too many inputs",
		},
		{
			name: "input value too large",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/child.yml\n      inputs:\n        BIG: " + strings.Repeat("x", MaxTriggerInputBytes+1) + "\n",
			want: "value too large",
		},
		{
			name: "trigger with image",
			yaml: "jobs:\n  t:\n    image: alpine\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with image",
		},
		{
			name: "trigger with steps",
			yaml: "jobs:\n  t:\n    steps: [echo hi]\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with steps",
		},
		{
			name: "trigger with services",
			yaml: "jobs:\n  t:\n    services:\n      db: {image: postgres:16}\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with services",
		},
		{
			name: "trigger with cache",
			yaml: "jobs:\n  t:\n    cache:\n      key: k\n      paths: [bin]\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with cache",
		},
		{
			name: "trigger with artifacts",
			yaml: "jobs:\n  t:\n    artifacts: [dist/]\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with artifacts",
		},
		{
			name: "trigger with reports",
			yaml: "jobs:\n  t:\n    reports:\n      junit: [out.xml]\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with reports",
		},
		{
			name: "trigger with download",
			yaml: "jobs:\n  a:\n    image: alpine\n    steps: [echo a]\n  t:\n    needs: [a]\n    download: [a]\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with download",
		},
		{
			name: "trigger with secrets",
			yaml: "jobs:\n  t:\n    secrets: [TOKEN]\n    trigger:\n      include: ci/child.yml\n",
			want: "cannot be combined with secrets",
		},
		{
			name: "trigger with unknown matrix ref",
			yaml: "jobs:\n  t:\n    trigger:\n      include: ci/${{ matrix.nope }}.yml\n",
			want: `there is no matrix value "nope"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestTriggerEventsAndConditions(t *testing.T) {
	t.Parallel()

	p, err := Parse([]byte(`
on:
  push:
    branches: [main]
jobs:
  a:
    if: event == 'child'
    image: alpine
    steps: [echo child]
  b:
    if: event == 'pipeline'
    image: alpine
    steps: [echo pipeline]
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !p.Matches(Event{Kind: "child", Ref: "refs/heads/dev"}) {
		t.Error("child event should always match")
	}
	if !p.Matches(Event{Kind: "pipeline", Ref: "refs/heads/main"}) {
		t.Error("pipeline event on main should match push branches:[main]")
	}
	if p.Matches(Event{Kind: "pipeline", Ref: "refs/heads/dev"}) {
		t.Error("pipeline event on dev should not match push branches:[main]")
	}
}
