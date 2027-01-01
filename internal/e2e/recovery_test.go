package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

type stopped struct{ step string }

// stopAt makes the server stop at the n-th step from now.
func stopAt(f *forge.Forge, n int) {
	f.CI.Step = func(name string) {
		if n--; n == 0 {
			panic(stopped{name})
		}
	}
}

// until runs do and returns the step it was stopped at, "" if it got to its end.
func until(do func()) (step string) {
	defer func() {
		switch p := recover().(type) {
		case nil:
		case stopped:
			step = p.step
		default:
			panic(p)
		}
	}()
	do()
	return ""
}

type crashEnv struct {
	*testing.T
	dir string
	f   *forge.Forge
}

func (c *crashEnv) start() {
	c.Helper()
	if c.f != nil {
		c.f.Close()
	}
	cfg := config.Default()
	cfg.DataDir = c.dir
	f, err := forge.New(cfg, zerolog.New(zerolog.NewTestWriter(c)).Level(zerolog.ErrorLevel))
	if err != nil {
		c.Fatal(err)
	}
	c.f = f
}

func (c *crashEnv) user(name string) *store.User {
	c.Helper()
	u, err := c.f.Store.UserByName(context.Background(), name)
	if err != nil {
		c.Fatal(err)
	}
	return u
}

// copyOf gives a test its own server on a copy of a data directory.
func copyOf(t *testing.T, dir string) *crashEnv {
	t.Helper()
	c := &crashEnv{T: t, dir: filepath.Join(t.TempDir(), "data")}
	if err := os.CopyFS(c.dir, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	c.start()
	t.Cleanup(func() { c.f.Close() })
	return c
}

var (
	shaRE    = regexp.MustCompile(`\b[0-9a-f]{8}\b`)
	numberRE = regexp.MustCompile(`^(pipeline \S+) #\d+`)
)

// state describes everything a push or a merge causes, without what differs
// between two runs of the same test.
func (c *crashEnv) state() string {
	c.Helper()
	ctx := context.Background()
	check := func(err error) {
		c.Helper()
		if err != nil {
			c.Fatal(err)
		}
	}
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	text := func(s string) string { return numberRE.ReplaceAllString(shaRE.ReplaceAllString(s, "SHA"), "$1") }
	for _, name := range []string{"admin/app", "dev/app"} {
		r := mustRepo(c.T, c.f, name)
		evs, err := c.f.Store.RepoEvents(ctx, r.ID, 1000)
		check(err)
		for _, e := range evs {
			add("%s event %s by %s: %s", name, e.Kind, e.Actor, text(e.Summary))
		}
		runs, err := c.f.Store.Runs(ctx, r.ID, 1000)
		check(err)
		tips, err := c.f.Git(r).RefMap(ctx)
		check(err)
		for _, run := range runs {
			jobs, err := c.f.Store.Jobs(ctx, run.ID)
			check(err)
			add("%s run %s %s %s pr=%d %s protected=%v actor=%s jobs=%d tip=%v", name, run.Pipeline, run.Trigger, run.Ref, run.PRNumber, run.Status,
				run.Protected, run.Actor, len(jobs), run.SHA == tips[run.Ref])
		}
		for ref := range tips {
			add("%s ref %s", name, ref)
		}
		issues, err := c.f.Store.ListIssues(ctx, r.ID, store.IssueFilter{})
		check(err)
		for _, i := range issues {
			links, err := c.f.ClosingLinks(ctx, r, i)
			check(err)
			add("%s issue %d %s %+v", name, i.Number, i.State, links)
		}
		prs, err := c.f.Store.ListIssues(ctx, r.ID, store.IssueFilter{PRs: true})
		check(err)
		for _, pr := range prs {
			g := c.f.Git(r)
			head := tips["refs/heads/"+pr.PR.HeadBranch]
			if pr.PR.HeadRepoID != r.ID {
				head, _ = c.f.Git(mustRepo(c.T, c.f, "dev/app")).ResolveRef(ctx, "refs/heads/"+pr.PR.HeadBranch)
			}
			pull, _ := g.ResolveRef(ctx, fmt.Sprintf("refs/pull/%d/head", pr.Number))
			revs, err := c.f.Store.PRRevisions(ctx, pr.ID)
			check(err)
			add("%s pr %d %s into %s head=%v pull=%v merged=%v by %q revisions=%d", name, pr.Number, pr.State, pr.PR.BaseBranch, pr.PR.HeadSHA == head,
				pull == head, pr.PR.MergeSHA != "" && pr.PR.MergeSHA == tips["refs/heads/main"], pr.PR.MergedBy, len(revs))
		}
	}
	ns, err := c.f.Store.Notifications(ctx, c.user("watcher").ID, 1000)
	check(err)
	for _, n := range ns {
		add("notification %s", text(n.Summary))
	}
	left, err := c.f.Store.RefChanges(ctx)
	check(err)
	files, _ := os.ReadDir(filepath.Join(c.dir, "pushes"))
	add("unfinished: %d changes, %d files", len(left), len(files))
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func diffLines(want, got string) string {
	n := map[string]int{}
	for _, l := range strings.Split(want, "\n") {
		n[l]++
	}
	for _, l := range strings.Split(got, "\n") {
		n[l]--
	}
	var out []string
	for l, k := range n {
		if k > 0 {
			out = append(out, fmt.Sprintf("missing %d× %s", k, l))
		} else if k < 0 {
			out = append(out, fmt.Sprintf("too often %d× %s", -k, l))
		}
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// push runs a real git push through the hooks, up to where the server takes over.
func (c *crashEnv) push(who, repo, work string, refs ...string) *forge.Push {
	c.Helper()
	r := mustRepo(c.T, c.f, repo)
	p, err := c.f.BeginPush(context.Background(), c.user(who), r, false)
	if err != nil {
		c.Fatal(err)
	}
	cmd := exec.Command("git", append([]string{"push", "--quiet", "--force", "--receive-pack=git -c '" + strings.Join(p.Config, "' -c '") + "' receive-pack", c.f.RepoPath(r)}, refs...)...)
	cmd.Dir = work
	cmd.Env = append(gitx.CleanEnv(), p.Env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		c.Logf("git push: %v\n%s", err, out)
	}
	return p
}

// crashData has a repository with two pipelines, a pull request from a branch
// with another one stacked on it, and one from a fork.
func crashData(t *testing.T) (dir, work string) {
	t.Helper()
	ctx := context.Background()
	c := &crashEnv{T: t, dir: filepath.Join(t.TempDir(), "data")}
	c.start()
	defer c.f.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := c.f.Store.CreateUser(ctx, "admin", true, false)
	must(err)
	dev, err := c.f.Store.CreateUser(ctx, "dev", false, false)
	must(err)
	watcher, err := c.f.Store.CreateUser(ctx, "watcher", false, false)
	must(err)
	r, err := c.f.CreateRepo(ctx, admin, "admin", "app", "", false)
	must(err)
	must(c.f.Store.Watch(ctx, watcher.ID, r.ID, true))

	work = t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(work, name)
		must(os.MkdirAll(filepath.Dir(p), 0o755))
		must(os.WriteFile(p, []byte(content), 0o644))
		git(t, work, "add", "-A")
		git(t, work, "commit", "-qm", "write "+name)
	}
	pipeline := "on:\n  push: {branches: ['**'], tags: ['**']}\n  pull_request: {}\njobs:\n  a:\n    image: alpine\n    steps: [run: 'true']\n  b:\n    image: alpine\n    needs: [a]\n    steps: [run: 'true']\n"
	write(".frg/pipelines/one.yml", pipeline)
	write(".frg/pipelines/two.yml", pipeline)
	git(t, work, "branch", "old")
	git(t, work, "checkout", "-qb", "feat")
	write("feat.txt", "1")
	git(t, work, "checkout", "-qb", "stacked")
	write("stacked.txt", "1")
	c.push("admin", "admin/app", work, "main", "old", "feat", "stacked").Finish()
	fork, err := c.f.Fork(ctx, dev, r, "dev")
	must(err)
	_, err = c.f.OpenPR(ctx, admin, r, "main", r, "feat", "feature", "Closes #4 and #5")
	must(err)
	_, err = c.f.OpenPR(ctx, admin, r, "feat", r, "stacked", "stacked on it", "")
	must(err)
	_, err = c.f.OpenPR(ctx, dev, r, "main", fork, "stacked", "from a fork", "")
	must(err)
	for _, title := range []string{"broken", "also broken"} {
		_, err = c.f.CreateIssue(ctx, admin, r, title, "")
		must(err)
	}
	// what the tests push
	write("stacked.txt", "2")
	git(t, work, "checkout", "-q", "feat")
	write("feat.txt", "2")
	write("feat.txt", "3")
	git(t, work, "tag", "-am", "one", "v1")
	return c.dir, work
}

// TestStopAndRecover stops the server at every step of a push and of a merge,
// then at a step of its recovery, too. In the end, everything must be as if it
// had never stopped.
func TestStopAndRecover(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	data, work := crashData(t)
	for name, do := range map[string]func(c *crashEnv){
		"push": func(c *crashEnv) {
			c.push("admin", "admin/app", work, "feat", "feat:new", ":old", "v1").Finish()
		},
		"push to a fork": func(c *crashEnv) {
			c.push("dev", "dev/app", work, "stacked").Finish()
		},
		"merge": func(c *crashEnv) {
			r := mustRepo(c.T, c.f, "admin/app")
			pr, err := c.f.Store.IssueByNumber(ctx, r.ID, 1)
			if err != nil {
				c.Fatal(err)
			}
			if _, err := c.f.MergePR(ctx, c.user("admin"), r, pr, "squash"); err != nil {
				c.Error(err)
			}
		},
		"release": func(c *crashEnv) {
			r := mustRepo(c.T, c.f, "admin/app")
			if _, err := c.f.CreateRelease(ctx, c.user("admin"), r, "v2", "main", "two", ""); err != nil {
				c.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := copyOf(t, data)
			before := c.state()
			steps := 0
			c.f.CI.Step = func(string) { steps++ }
			do(c)
			want := c.state()
			if steps < 5 || !strings.Contains(want, "unfinished: 0 changes, 0 files") {
				t.Fatalf("%d steps\n%s", steps, want)
			}
			t.Logf("%d steps; without a stop:\n%s", steps, diffLines(want, before))
			for n := 1; n <= steps; n++ {
				c := copyOf(t, data)
				stopAt(c.f, n)
				step := until(func() { do(c) })
				if step == "" {
					t.Fatalf("not stopped at step %d", n)
				}
				c.start()
				if n%2 == 0 {
					stopAt(c.f, 1+n%7)
					if again := until(func() { c.f.Recover(ctx)() }); again != "" {
						step += ", then " + again
						c.start()
					}
				}
				c.f.Recover(ctx)()
				got := c.state()
				if step == "change recorded" || strings.HasPrefix(step, "change recorded,") {
					if got != before { // the branch didn't move
						t.Errorf("stopped at %d (%s):\n%s", n, step, diffLines(before, got))
					}
					continue
				}
				wanted := want
				if name == "release" { // its author got an error and publishes it again
					wanted = without(want, "published release")
					got = without(got, "published release")
				}
				if got != wanted {
					t.Errorf("stopped at %d (%s):\n%s", n, step, diffLines(wanted, got))
				}
				c.f.Recover(ctx)()
				if again := c.state(); name != "release" && again != got {
					t.Errorf("stopped at %d (%s): a second recovery changed something:\n%s", n, step, diffLines(got, again))
				}
			}
		})
	}
}

func without(s, part string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.Contains(l, part) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// TestStopDuringPush: the server is gone before git, or before the last hook.
func TestStopDuringPush(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	data, work := crashData(t)
	refs := []string{"feat", "feat:new", ":old", "v1"}
	c := copyOf(t, data)
	c.push("admin", "admin/app", work, refs...).Finish()
	want := c.state()

	pushed := func(t *testing.T, change func(c *crashEnv, pre, post string)) string {
		c := copyOf(t, data)
		c.push("admin", "admin/app", work, refs...)
		pre, err := filepath.Glob(filepath.Join(c.dir, "pushes", "*.pre"))
		if err != nil || len(pre) != 1 {
			t.Fatalf("%v, %v", pre, err)
		}
		change(c, pre[0], strings.TrimSuffix(pre[0], ".pre"))
		c.start()
		c.f.Recover(ctx)()
		return c.state()
	}
	if got := pushed(t, func(*crashEnv, string, string) {}); got != want {
		t.Errorf("stopped after git:\n%s", diffLines(want, got))
	}
	if got := pushed(t, func(_ *crashEnv, _, post string) { os.Remove(post) }); got != want {
		t.Errorf("stopped before the post-receive hook:\n%s", diffLines(want, got))
	}

	// refused by a rule: noted by the hook, but it never happened
	c = copyOf(t, data)
	r := mustRepo(t, c.f, "admin/app")
	if err := c.f.SetProtection(ctx, c.user("admin"), r, protect.Rule{Pattern: "main", Push: protect.PushNone}); err != nil {
		t.Fatal(err)
	}
	before := c.state()
	c.push("admin", "admin/app", work, "feat:main")
	pre, _ := filepath.Glob(filepath.Join(c.dir, "pushes", "*.pre"))
	if len(pre) != 1 {
		t.Fatalf("%v", pre)
	}
	// git could still be at it: kept, and nothing happens meanwhile
	c.start()
	gone, cancel := context.WithCancel(ctx)
	cancel()
	c.f.Recover(gone)()
	if got := without(c.state(), "unfinished"); got != without(before, "unfinished") {
		t.Errorf("refused push, just now:\n%s", diffLines(before, got))
	}
	if _, err := os.Stat(pre[0]); err != nil {
		t.Errorf("forgotten too early: %v", err)
	}
	long := time.Now().Add(-time.Hour)
	if err := os.Chtimes(pre[0], long, long); err != nil {
		t.Fatal(err)
	}
	c.start()
	c.f.Recover(ctx)()
	if got := c.state(); got != before {
		t.Errorf("refused push:\n%s", diffLines(before, got))
	}
}
