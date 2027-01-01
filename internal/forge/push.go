package forge

import (
	"bytes"
	"context"
	"encoding/json"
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

// Push follows one git command that changes refs on behalf of somebody. Git
// tells the post-receive hook which refs a `git receive-pack` changed; comparing
// all refs before and after instead would also pick up what other pushes did
// meanwhile, and run their pipelines again.
//
// What is known about it is in files in <data>/pushes until it is recorded in
// the database, so that Recover can finish it if the server stops: <id>.json
// (pushInfo), <id>.pre and <id> (see protect.EnvUpdates).
type Push struct {
	// Config (key=value) and Env must be given to the git process.
	Config, Env []string

	f    *Forge
	r    *store.Repo
	id   string
	info pushInfo
}

type pushInfo struct {
	Repo, Actor int64
	Repos       []string `json:",omitempty"` // see store.RefChange
	Who         string
	NoCI, Wiki  bool
	Before      map[string]string // the refs, if no hook tells which ones change
}

func (i pushInfo) git(f *Forge, r *store.Repo) *gitx.Repo {
	if i.Wiki {
		return gitx.Open(f.WikiPath(r))
	}
	return f.Git(r)
}

func (f *Forge) pushFile(name string) string { return f.Cfg.Path("pushes", name) }

// removePush deletes a push's files. Without the first one the others mean
// nothing any more.
func (f *Forge) removePush(id string) {
	for _, ext := range []string{".json", ".pre", ""} {
		if err := os.Remove(f.pushFile(id + ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			f.Log.Error().Err(err).Msg("removing a finished push")
		}
	}
}

// follow writes down who is about to change refs of r. The caller runs git,
// then calls Finish.
func (f *Forge) follow(r *store.Repo, info pushInfo) (*Push, error) {
	info.Repo = r.ID
	b, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(f.Cfg.Path("pushes"), 0o700); err != nil {
		return nil, err
	}
	t, err := os.CreateTemp(f.Cfg.Path("pushes"), "*.json")
	if err != nil {
		return nil, err
	}
	p := &Push{f: f, r: r, id: strings.TrimSuffix(filepath.Base(t.Name()), ".json"), info: info}
	_, err = t.Write(b)
	if err = errors.Join(err, t.Close()); err != nil {
		f.removePush(p.id)
		return nil, err
	}
	return p, nil
}

// HooksReady also checks for a missing or disabled hook after startup.
func (f *Forge) HooksReady() bool {
	if !f.hooksOK {
		return false
	}
	return hookReady(f.Cfg.Path("hooks", "pre-receive"), f.hookScript) &&
		hookReady(f.Cfg.Path("hooks", "post-receive"), protect.PostReceiveScript)
}

func hookReady(path, script string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 ||
		info.Size() != int64(len(script)) || script == "" {
		return false
	}
	if _, err := exec.LookPath(path); err != nil {
		return false
	}
	b, err := os.ReadFile(path)
	return err == nil && bytes.Equal(b, []byte(script))
}

// BeginPush prepares a push by actor to r or, with wiki, to its wiki. The
// caller runs git with Config and Env, then calls Finish.
func (f *Forge) BeginPush(ctx context.Context, actor *store.User, r *store.Repo, wiki bool) (*Push, error) {
	cfg, env, err := f.pushHook(ctx, actor, r, wiki)
	if err != nil {
		return nil, err
	}
	info := pushInfo{Wiki: wiki, Actor: actor.ID, Repos: actor.OnlyRepos()}
	p, err := f.follow(r, info)
	if err != nil {
		return nil, err
	}
	p.Config = cfg
	p.Env = append(env, protect.EnvUpdates+"="+f.pushFile(p.id))
	return p, nil
}

// Finish records what git changed, then does everything that follows from it:
// events, pull requests, pipelines. Call it once, after git has ended. It
// returns the changed branches and tags.
func (p *Push) Finish() []RefUpdate {
	ctx := context.Background() // whoever pushed may be gone already
	log := p.f.Log.With().Str("repo", p.r.FullName()).Logger()
	ups, err := p.updates(ctx)
	if err != nil {
		log.Error().Err(err).Msg("reading what a push changed")
	}
	p.f.step("git done")
	cs := p.info.changes(p.id, ups)
	for i := range cs {
		cs[i].Moved = true
	}
	if err := p.f.Store.AddRefChanges(ctx, cs); err != nil {
		log.Error().Err(err).Msg("recording what a push changed")
		if p.info.Before == nil {
			return ups // the files stay: the next start tries again
		}
		cs = nil // by then, the refs differ for other reasons too
	}
	p.f.step("push recorded")
	p.f.removePush(p.id)
	p.f.applyChanges(ctx, p.r, cs)
	return ups
}

// updates returns the branches and tags that changed.
func (p *Push) updates(ctx context.Context) ([]RefUpdate, error) {
	if p.info.Before != nil {
		after, err := p.info.git(p.f, p.r).RefMap(ctx)
		if err != nil {
			return nil, err
		}
		return DiffRefs(p.info.Before, after), nil
	}
	b, err := os.ReadFile(p.f.pushFile(p.id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // refused, or nothing to change
	}
	return parseUpdates(string(b)), err
}

// changes are the updates of push id as they are recorded.
func (i pushInfo) changes(id string, ups []RefUpdate) []store.RefChange {
	if i.Wiki && len(ups) > 1 {
		ups = ups[:1] // a push to the wiki is one event
	}
	var cs []store.RefChange
	for _, u := range ups {
		cs = append(cs, store.RefChange{RepoID: i.Repo, ActorID: i.Actor, Repos: i.Repos, Who: i.Who, NoCI: i.NoCI, Wiki: i.Wiki,
			Ref: u.Ref, Old: u.Old, New: u.New, Push: id})
	}
	return cs
}

// parseUpdates reads the "<old> <new> <ref>" lines git gives to hooks,
// keeping branches and tags.
func parseUpdates(s string) []RefUpdate {
	var ups []RefUpdate
	for _, l := range strings.Split(s, "\n") {
		w := strings.SplitN(l, " ", 3)
		if len(w) != 3 || w[0] == w[1] || (!strings.HasPrefix(w[2], "refs/heads/") && !strings.HasPrefix(w[2], "refs/tags/")) {
			continue
		}
		ups = append(ups, RefUpdate{Ref: w[2], Old: w[0], New: w[1]})
	}
	sortUpdates(ups)
	return ups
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
	f.hookScript = protect.HookScript(exe)
	for name, script := range map[string]string{"pre-receive": f.hookScript, "post-receive": protect.PostReceiveScript} {
		if err := writeHook(filepath.Join(dir, name), script); err != nil {
			return err
		}
	}
	return tryHook(filepath.Join(dir, "post-receive"))
}

// writeHook replaces the file in one step, and only if it differs: `frg admin`
// gets here too, while the server may be handling pushes.
func writeHook(path, script string) error {
	if hookReady(path, script) {
		return nil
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
