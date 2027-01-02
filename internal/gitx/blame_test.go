package gitx

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlame(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git := func(who string, args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(CleanEnv(), "GIT_AUTHOR_NAME="+who, "GIT_AUTHOR_EMAIL="+who+"@x", "GIT_COMMITTER_NAME=c", "GIT_COMMITTER_EMAIL=c@x")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	put := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("", "init", "-q", "-b", "main")
	long := "a long line that is the same in both versions\nand another one of them\n"
	put("a \"ü\".txt", long+"one\ntwo\n")
	git("ann", "add", "-A")
	git("ann", "commit", "-qm", "first")
	git("bob", "mv", "a \"ü\".txt", "b.txt")
	put("b.txt", long+"one\r\n\tTWO\n\nend")
	put(".mailmap", "Mallory <mallory@x> <ann@x>\n")
	put("empty", "")
	git("bob", "add", "-A")
	git("bob", "commit", "-qm", "second")

	r := Open(filepath.Join(dir, ".git"))
	ctx := context.Background()
	show := func(from, to int) string {
		t.Helper()
		b, err := r.Blame(ctx, "main", "b.txt", from, to)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, h := range b.Hunks {
			out = append(out, fmt.Sprintf("%d %s<%s> %s %s:%d %v %s %q", h.Line, h.Commit.Author, h.Commit.AuthorEmail, h.Commit.Subject, h.Path, h.Orig, h.Before != "", h.BeforePath, h.Text))
		}
		return strings.Join(out, "\n")
	}
	first := `1 ann<ann@x> first a "ü".txt:1 false  ["a long line that is the same in both versions" "and another one of them"]`
	second := `3 bob<bob@x> second b.txt:3 true a "ü".txt ["one" "\tTWO" "" "end"]`
	if got := show(0, 0); got != first+"\n"+second {
		t.Errorf("all:\n%s", got)
	}
	if got, want := show(4, 5), `4 bob<bob@x> second b.txt:4 true a "ü".txt ["\tTWO" ""]`; got != want {
		t.Errorf("a part:\n%s", got)
	}
	if b, err := r.Blame(ctx, "main", "empty", 0, 0); err != nil || len(b.Hunks) != 0 {
		t.Errorf("an empty file: %+v, %v", b, err)
	}
	for _, p := range []string{"nosuch", "--contents=/etc/passwd", ""} {
		if _, err := r.Blame(ctx, "main", p, 0, 0); err == nil {
			t.Errorf("%q was found", p)
		}
	}
}
