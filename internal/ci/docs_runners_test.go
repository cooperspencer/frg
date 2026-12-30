package ci_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/runner"
)

func TestRunnersDocExamplesParse(t *testing.T) {
	t.Parallel()

	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "runners.md"))
	if err != nil {
		t.Fatalf("read docs/runners.md: %v", err)
	}
	content := string(b)
	var pipelines, configs int
	for {
		idx := strings.Index(content, "```yaml\n")
		if idx < 0 {
			break
		}
		rest := content[idx+len("```yaml\n"):]
		end := strings.Index(rest, "\n```")
		if end < 0 {
			t.Fatalf("unterminated yaml code block in docs/runners.md")
		}
		block := rest[:end]
		content = rest[end+4:]

		switch {
		case strings.Contains(block, "\njobs:\n") || strings.HasPrefix(block, "jobs:\n"):
			pipelines++
			if _, err := ci.Parse([]byte(block)); err != nil {
				t.Errorf("pipeline example #%d failed ci.Parse: %v\n---\n%s", pipelines, err, block)
			}
		case strings.Contains(block, "server:") && strings.Contains(block, "executor:"):
			configs++
			tmp := filepath.Join(t.TempDir(), "runner.yaml")
			if err := os.WriteFile(tmp, []byte(block), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := runner.LoadConfigFile(tmp); err != nil {
				t.Errorf("runner config example #%d failed LoadConfigFile: %v\n---\n%s", configs, err, block)
			}
		}
	}
	if pipelines < 2 {
		t.Fatalf("expected at least 2 pipeline YAML examples in docs/runners.md, parsed %d", pipelines)
	}
	if configs < 1 {
		t.Fatalf("expected at least 1 runner config YAML example in docs/runners.md, parsed %d", configs)
	}
}
