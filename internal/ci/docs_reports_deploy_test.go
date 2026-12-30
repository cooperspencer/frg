package ci_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/ci"
)

func TestReportsAndDeploymentsDocExamplesParse(t *testing.T) {
	t.Parallel()

	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "reports-and-deployments.md"))
	if err != nil {
		t.Fatalf("read docs/reports-and-deployments.md: %v", err)
	}
	content := string(b)
	var parsed int
	for {
		idx := strings.Index(content, "```yaml\n")
		if idx < 0 {
			break
		}
		rest := content[idx+len("```yaml\n"):]
		end := strings.Index(rest, "\n```")
		if end < 0 {
			t.Fatalf("unterminated yaml block in docs/reports-and-deployments.md")
		}
		block := rest[:end]
		content = rest[end+4:]
		parsed++
		if _, err := ci.Parse([]byte(block)); err != nil {
			t.Errorf("pipeline example #%d failed ci.Parse: %v\n---\n%s", parsed, err, block)
		}
	}
	if parsed < 2 {
		t.Fatalf("expected at least 2 pipeline examples in docs/reports-and-deployments.md, got %d", parsed)
	}
}
