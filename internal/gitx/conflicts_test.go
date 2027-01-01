package gitx

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestMergeTexts(t *testing.T) {
	t.Parallel()

	g, err := Init(context.Background(), t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	conflict := func(line int, ours, theirs string) MergePart {
		return MergePart{Conflict: true, Ours: ours, Theirs: theirs, Line: line}
	}
	common := func(s string) MergePart { return MergePart{Text: s} }
	long := strings.Repeat("=", 40) + "\n"
	for name, c := range map[string]struct {
		base, ours, theirs string
		want               []MergePart
	}{
		"clean":          {"a\nb\nc\nd\ne\n", "A\nb\nc\nd\ne\n", "a\nb\nc\nd\nE\n", []MergePart{common("A\nb\nc\nd\nE\n")}},
		"one":            {"a\nb\nc\n", "a\nx\nc\n", "a\ny\nc\n", []MergePart{common("a\n"), conflict(2, "x\n", "y\n"), common("c\n")}},
		"removed":        {"a\nb\nc\n", "a\nc\n", "a\ny\nc\n", []MergePart{common("a\n"), conflict(2, "", "y\n"), common("c\n")}},
		"both added":     {"", "x\n", "y\n", []MergePart{conflict(1, "x\n", "y\n")}},
		"no last line":   {"a\nb", "a\nx", "a\ny\n", []MergePart{common("a\n"), conflict(2, "x", "y\n")}},
		"windows":        {"a\r\nb\r\n", "a\r\nx\r\n", "a\r\ny", []MergePart{common("a\r\n"), conflict(2, "x\r\n", "y")}},
		"like a marker":  {"a\nb\n", long + "<<<<<<< x\nx\n", long + "<<<<<<< x\ny\n", []MergePart{common(long + "<<<<<<< x\n"), conflict(3, "x\n", "y\n")}},
		"marker, longer": {"b\n", strings.Repeat(">", 90) + "\n", "y\n", []MergePart{conflict(1, strings.Repeat(">", 90)+"\n", "y\n")}},
	} {
		got, err := g.MergeTexts(context.Background(), []byte(c.base), []byte(c.ours), []byte(c.theirs))
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, %v\nwant %+v", name, got, err, c.want)
		}
	}
	if _, err := g.MergeTexts(context.Background(), nil, []byte(strings.Repeat("=", 1<<20)), []byte("x")); err == nil {
		t.Error("a marker of a megabyte")
	}
}
