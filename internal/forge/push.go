package forge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

// Push follows one `git receive-pack`. Git tells the post-receive hook which
// refs that push changed; comparing all refs before and after instead would
// also pick up what other pushes did meanwhile, and run their pipelines again.
type Push struct {
	// Config (key=value) and Env must be given to the git process.
	Config, Env []string

	g      *gitx.Repo
	file   string            // written by the post-receive hook
	before map[string]string // only when hooks can't run here
}

// HooksReady also checks for a missing or disabled hook after startup.
func (f *Forge) HooksReady() bool {
	if !f.hooksOK {
		return false
	}
	path := f.Cfg.Path("hooks", "pre-receive")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return false
	}
	_, err = exec.LookPath(path)
	return err == nil
}

// BeginPush prepares a push by actor to g: r's repository or, with wiki, its
// wiki. The caller runs git with Config and Env, then calls Updates.
func (f *Forge) BeginPush(ctx context.Context, actor *store.User, r *store.Repo, g *gitx.Repo, wiki bool) (*Push, error) {
	p := &Push{g: g, Config: []string{"core.hooksPath=" + f.Cfg.Path("hooks")}}
	var err error
	if !wiki {
		if _, p.Env, err = f.PushHook(ctx, actor, r); err != nil { // branch protection
			return nil, err
		}
	}
	if !f.hooksOK {
		if p.before, err = g.RefMap(ctx); err != nil {
			return nil, err
		}
		return p, nil
	}
	t, err := os.CreateTemp("", "frg-push-*")
	if err != nil {
		return nil, err
	}
	p.file = t.Name()
	p.Env = append(p.Env, protect.EnvUpdates+"="+p.file)
	return p, t.Close()
}

// Updates returns the branches and tags the push changed. Call it once,
// after git has finished.
func (p *Push) Updates() ([]RefUpdate, error) {
	if p.file == "" {
		after, err := p.g.RefMap(context.Background())
		if err != nil {
			return nil, err
		}
		return DiffRefs(p.before, after), nil
	}
	defer os.Remove(p.file)
	b, err := os.ReadFile(p.file)
	if err != nil {
		return nil, err
	}
	return parseUpdates(string(b)), nil
}

// parseUpdates reads the "<old> <new> <ref>" lines git gives to hooks,
// keeping branches and tags.
func parseUpdates(s string) []RefUpdate {
	var ups []RefUpdate
	for _, l := range strings.Split(s, "\n") {
		w := strings.Fields(l)
		if len(w) != 3 || w[0] == w[1] || (!strings.HasPrefix(w[2], "refs/heads/") && !strings.HasPrefix(w[2], "refs/tags/")) {
			continue
		}
		ups = append(ups, RefUpdate{Ref: w[2], Old: w[0], New: w[1]})
	}
	sortUpdates(ups)
	return ups
}

// RefChanged is PostReceive for a single ref that frg changed itself.
func (f *Forge) RefChanged(ctx context.Context, actor *store.User, r *store.Repo, ref, old, new string) {
	f.PostReceive(ctx, actor, r, []RefUpdate{{Ref: ref, Old: old, New: new}})
}

// tagCreated is RefChanged for a new tag (an annotated tag's ref points at
// the tag object, not at the commit).
func (f *Forge) tagCreated(ctx context.Context, actor *store.User, r *store.Repo, name string) {
	ref := "refs/tags/" + name
	refs, err := f.Git(r).RefMap(ctx)
	if err != nil || refs[ref] == "" {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Str("tag", name).Msg("reading the new tag")
		return
	}
	f.RefChanged(ctx, actor, r, ref, gitx.ZeroSHA, refs[ref])
}

// installHooks writes the hooks used for pushes: pre-receive runs this binary
// to enforce branch protection, post-receive reports what a push changed.
func (f *Forge) installHooks() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	dir := f.Cfg.Path("hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, script := range map[string]string{"pre-receive": protect.HookScript(exe), "post-receive": protect.PostReceiveScript} {
		if err := writeHook(filepath.Join(dir, name), script); err != nil {
			return err
		}
	}
	return tryHook(filepath.Join(dir, "post-receive"))
}

// writeHook replaces the file in one step, and only if it differs: `frg admin`
// gets here too, while the server may be handling pushes.
func writeHook(path, script string) error {
	if b, err := os.ReadFile(path); err == nil && bytes.Equal(b, []byte(script)) {
		return os.Chmod(path, 0o755)
	}
	t, err := os.CreateTemp(filepath.Dir(path), ".hook-*")
	if err != nil {
		return err
	}
	defer os.Remove(t.Name()) // gone already after the rename
	_, err = t.WriteString(script)
	if err = errors.Join(err, t.Chmod(0o755), t.Close()); err != nil {
		return err
	}
	return os.Rename(t.Name(), path)
}

// tryHook runs the post-receive hook without any updates. It fails where
// scripts can't be executed, such as a data directory mounted noexec: git
// would silently skip the hooks there.
func tryHook(path string) error {
	var err error
	for range 3 { // "text file busy" if another process was started while it was written
		c := exec.Command(path)
		c.Dir = filepath.Dir(path)
		c.Env = append(gitx.CleanEnv(), protect.EnvUpdates+"="+os.DevNull, "GIT_DIR="+c.Dir)
		if err = c.Run(); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("git hooks can't run: %w", err)
}
