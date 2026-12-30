package ci

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestStrictValidation(t *testing.T) {
	t.Parallel()

	job := func(s string) string { return "jobs:\n  a:\n    image: x\n    steps: [x]\n" + s }
	for name, c := range map[string]struct {
		yaml string
		want []string
	}{
		"clean":               {job(""), nil},
		"top level":           {"cache: x\n" + job(""), []string{`line 1: unknown key "cache"`}},
		"anchors":             {"x-env: &e {A: \"1\"}\n" + job("    env:\n      <<: *e\n      B: \"2\"\n"), nil},
		"merged job":          {"x-base: &b\n  image: x\n  tiemout: 5m\n  steps: [x]\njobs:\n  a:\n    <<: *b\n  b:\n    <<: *b\n", []string{`line 3: unknown key "tiemout" in jobs.a`, `line 3: unknown key "tiemout" in jobs.b`}},
		"merged list":         {"x-a: &a {image: x}\nx-b: &b {steps: [x], opt: never}\njobs:\n  a:\n    <<: [*a, *b]\n", []string{`line 2: unknown key "opt" in jobs.a`}},
		"job":                 {job("    caches: [db]\n    tiemout: 5m\n"), []string{`line 5: unknown key "caches" in jobs.a`, `line 6: unknown key "tiemout" in jobs.a`}},
		"env names are free":  {job("    env: {services: x}\n"), nil},
		"step":                {"jobs:\n  a:\n    image: x\n    steps:\n      - run: x\n        shell: bash\n", []string{`line 6: unknown key "shell" in jobs.a.steps`}},
		"package":             {job("    packages:\n      - files: [x]\n        distro: y\n"), []string{`line 7: unknown key "distro" in jobs.a.packages`}},
		"trigger":             {"on: {pussh: {}}\n" + job(""), []string{`line 1: unknown key "pussh" in on`}},
		"trigger filter":      {"on:\n  push:\n    branch: [main]\n" + job(""), []string{`line 3: unknown key "branch" in on.push`}},
		"schedule":            {"on:\n  schedule:\n    - cron: \"@daily\"\n      tz: UTC\n" + job(""), []string{`line 4: unknown key "tz" in on.schedule`}},
		"trigger, no value":   {"on:\n  push:\n" + job(""), []string{`line 2: "push" in "on" has no value, so it starts nothing: write push: {}`}},
		"pr, no value":        {"on:\n  pull_request:\n" + job(""), []string{`line 2: "pull_request" in "on" has no value, so it starts nothing: write pull_request: {}`}},
		"always":              {job("    if: always\n"), nil},
		"if":                  {job("    if: on_failure\n"), nil},
		"unsupported if":      {job("    if: bogus\n"), []string{`line 5: job "a": invalid if expression "bogus"`}},
		"unsupported step if": {"jobs:\n  a:\n    image: x\n    steps:\n      - run: x\n        if: bogus\n", []string{`line 6: job "a": invalid if expression "bogus"`}},
		"matrix in the image": {"jobs:\n  a:\n    image: x:${{ matrix.nope }}\n    steps: [x]\n", []string{`line 3: job "a": there is no matrix value "nope"`}},
		"matrix":              {job("    matrix: {v: [\"1\"]}\n    env: {A: \"${{ matrix.v }}\"}\n"), nil},
		"matrix in env":       {"env: {A: \"${{ matrix.v }}\", B: \"${{ matrix.w }}\"}\n" + job("    matrix: {v: [\"1\"]}\n"), []string{`line 1: env: there is no matrix value "w"`}},
		"matrix in artifacts": {job("    matrix: {v: [\"1\"]}\n    artifacts: [\"${{ matrix.v }}\"]\n"), []string{`line 6: job "a": ${{ … }} is not replaced in artifacts`}},
		"control characters":  {job("    \"a\\e[31m\\nb\": 1\n"), []string{`line 5: unknown key "a\x1b[31m\nb" in jobs.a`}},
		"alias as key":        {"x-k: &k a\njobs:\n  *k :\n    image: x\n    steps: [x]\n    opt: never\n", []string{`line 6: unknown key "opt" in jobs.a`}},
		"x- inside job":       {job("    x-local: 1\n"), []string{`line 5: unknown key "x-local" in jobs.a`}},
	} {
		p, err := Parse([]byte(c.yaml))
		if len(c.want) == 0 {
			if err != nil {
				t.Errorf("%s: unexpected error: %v", name, err)
				continue
			}
			if len(p.Warnings) != 0 {
				t.Errorf("%s: unexpected warnings: %q", name, p.Warnings)
			}
			if n := len(p.Expand("")); n == 0 {
				t.Errorf("%s: no jobs", name)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: expected error %q, got nil", name, c.want)
			continue
		}
		got := strings.Split(err.Error(), "\n")
		if !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}

func TestValidationErrorsAreBounded(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	b.WriteString("jobs:\n  a:\n    image: x\n    steps: [x]\n")
	for i := range 5000 {
		fmt.Fprintf(&b, "    %s%d: x\n", strings.Repeat("k", 100), i)
	}
	_, err := Parse([]byte(b.String()))
	if err == nil {
		t.Fatal("expected error for 5000 unknown keys")
	}
	lines := strings.Split(err.Error(), "\n")
	if n := len(lines); n != maxValidationErrors+1 || lines[n-1] != "and 4980 more" {
		t.Errorf("%d error lines, the last is %q", n, lines[n-1])
	}
	if n := len(err.Error()); n > 4000 {
		t.Errorf("%d bytes of error output", n)
	}
}

// Without values, a matrix would drop its job and run the ones that need it.
func TestEmptyMatrix(t *testing.T) {
	t.Parallel()

	_, err := Parse([]byte("jobs:\n  test:\n    image: x\n    matrix: {v: []}\n    steps: [x]\n  deploy:\n    image: x\n    needs: test\n    steps: [x]\n"))
	if err == nil || !strings.Contains(err.Error(), `matrix "v" has no values`) {
		t.Errorf("empty matrix: %v", err)
	}
}

// The documented examples and frg's own pipeline parse cleanly with zero errors.
func TestExamplesHaveNoWarnings(t *testing.T) {
	t.Parallel()

	own, err := os.ReadFile("../../.frg.yml")
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	examples := []string{string(own)}
	for _, part := range strings.Split(string(readme), "```yaml\n")[1:] {
		y, _, _ := strings.Cut(part, "```")
		if strings.Contains(y, "\njobs:") {
			examples = append(examples, y)
		}
	}
	if len(examples) < 2 {
		t.Fatal("no example in the README")
	}
	for _, y := range examples {
		p, err := Parse([]byte(y))
		if err != nil {
			t.Errorf("%v in\n%s", err, y)
		} else if len(p.Warnings) > 0 {
			t.Errorf("%q in\n%s", p.Warnings, y)
		}
	}
}
