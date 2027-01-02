package gitx

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Blame says which commit last changed each line of a file.
type Blame struct {
	Commits []Commit // those below; without Parents, Body, ChangeID and Sig
	Hunks   []BlameHunk
}

// BlameHunk is a run of lines that one commit wrote.
type BlameHunk struct {
	Commit *Commit // in Blame.Commits
	Line   int     // where it starts, from 1
	Text   []string
	Path   string // the name of the file in that commit, and where it was there
	Orig   int
	// Before is the commit before that change, and the file in it: "" if the
	// change created the file.
	Before, BeforePath string
}

// Blame looks at the lines from to to of a file, or at all of them (0, 0).
func (r *Repo) Blame(ctx context.Context, rev, path string, from, to int) (*Blame, error) {
	if err := safe(rev, path); err != nil {
		return nil, err
	}
	// A .mailmap would rename authors here, but nowhere else.
	args := []string{"-c", "mailmap.blob=", "-c", "mailmap.file=", "-c", "core.quotepath=false", "blame", "--porcelain"}
	if from > 0 {
		args = append(args, fmt.Sprintf("-L%d,%d", from, to))
	}
	out, err := r.run(ctx, nil, append(args, rev, "--", path)...)
	if err != nil {
		return nil, err
	}
	return parseBlame(string(out))
}

func parseBlame(out string) (*Blame, error) {
	type origin struct{ path, before, beforePath string }
	b := &Blame{}
	index := map[string]int{}      // of commits
	origins := map[string]origin{} // the last one named for a commit: git repeats it if there are several
	var of []int                   // the commit of each hunk
	var sha string
	var line, orig int
	for out != "" {
		var l string
		l, out, _ = strings.Cut(out, "\n")
		if text, ok := strings.CutPrefix(l, "\t"); ok { // ends what is said about a line
			if sha == "" {
				return nil, fmt.Errorf("git blame: a line without a commit")
			}
			text = strings.TrimSuffix(text, "\r")
			o := origins[sha]
			if n := len(b.Hunks) - 1; n >= 0 {
				h := &b.Hunks[n]
				if of[n] == index[sha] && h.Path == o.path && h.Line+len(h.Text) == line {
					h.Text = append(h.Text, text)
					continue
				}
			}
			b.Hunks = append(b.Hunks, BlameHunk{Line: line, Orig: orig, Text: []string{text}, Path: o.path, Before: o.before, BeforePath: o.beforePath})
			of = append(of, index[sha])
			continue
		}
		key, val, _ := strings.Cut(l, " ")
		if len(key) >= 40 && strings.Trim(key, "0123456789abcdef") == "" {
			f := strings.Fields(val)
			if len(f) < 2 {
				return nil, fmt.Errorf("git blame: unexpected %q", l)
			}
			sha = key
			orig, _ = strconv.Atoi(f[0])
			line, _ = strconv.Atoi(f[1])
			if _, ok := index[sha]; !ok {
				index[sha] = len(b.Commits)
				b.Commits = append(b.Commits, Commit{SHA: sha})
			}
			continue
		}
		if sha == "" {
			return nil, fmt.Errorf("git blame: unexpected %q", l)
		}
		c, o := &b.Commits[index[sha]], origins[sha]
		switch key {
		case "author":
			c.Author = val
		case "author-mail":
			c.AuthorEmail = strings.TrimSuffix(strings.TrimPrefix(val, "<"), ">")
		case "author-time":
			ts, _ := strconv.ParseInt(val, 10, 64)
			c.When = time.Unix(ts, 0)
		case "summary":
			c.Subject = val
		case "previous":
			before, p, _ := strings.Cut(val, " ")
			o.before, o.beforePath = before, unquote(p)
		case "filename":
			o.path = unquote(val)
		}
		origins[sha] = o
	}
	for i := range b.Hunks {
		b.Hunks[i].Commit = &b.Commits[of[i]]
	}
	return b, nil
}

// unquote reads a file name that git put in quotes because of what is in it.
func unquote(s string) string {
	if strings.HasPrefix(s, `"`) {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}
