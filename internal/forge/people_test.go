package forge

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// TestInterfacesUseTheService: SSH commands, TUI, API and web UI don't change
// people, access, keys, runners or repositories in the store by themselves.
// The checks and the audit log are in this package.
func TestInterfacesUseTheService(t *testing.T) {
	t.Parallel()

	direct := regexp.MustCompile(`Store\.((Set|Remove)(Collaborator|OrgMember)|Set(Profile|Admin|EmailNotifications)|(Create|Register|Delete)User|(Create|Delete)Runner|SetRunner(Labels|Enabled)|` +
		`AddSSHKey\w*|SetSSHKeyAccess|DeleteSSHKey|ChangeOwnKey|(Add|Delete)GPGKey|(Save|Delete)Protection|(Create|Update|Rename|Delete)Repo)\(`)
	hidden := regexp.MustCompile(`=\s*[\w.]+\.Store\s*$`) // an alias would get past the check above
	n := 0
	for _, dir := range []string{"../sshd", "../tui", "../web", "../webui", "../../cmd/frg"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, p := range files {
			if strings.HasSuffix(p, "_test.go") {
				continue
			}
			n++
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			for i, l := range strings.Split(string(b), "\n") {
				if direct.MatchString(l) || hidden.MatchString(l) {
					t.Errorf("%s:%d changes the store directly; add or use a method of Forge: %s", p, i+1, strings.TrimSpace(l))
				}
			}
		}
	}
	if n < 40 {
		t.Errorf("only %d files checked: did the packages move?", n)
	}
}

func TestPeople(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var log bytes.Buffer
	f, err := New(cfg, zerolog.New(&log))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	user := func(name string, admin bool) *store.User {
		t.Helper()
		u, err := f.Store.CreateUser(ctx, name, admin, false)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	root, eve, bob := user("root", true), user("eve", false), user("bob", false)
	org, err := f.CreateOrg(ctx, eve, "acme")
	if err != nil {
		t.Fatal(err)
	}
	refused := func(what, want string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	logged := func(what string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(log.String(), w) {
				t.Errorf("%s: %s is not in the log:\n%s", what, w, log.String())
			}
		}
		log.Reset()
	}
	ok := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	forbidden := ErrForbidden.Error()

	// site admins
	log.Reset()
	refused("a user makes themselves admin", forbidden, f.SetAdmin(ctx, eve, eve, true))
	refused("nobody", forbidden, f.SetAdmin(ctx, nil, eve, true))
	refused("own flag", "your own", f.SetAdmin(ctx, root, root, false))
	refused("an organization", "organization", f.SetAdmin(ctx, root, org, true))
	refused("the last admin", "another site admin", f.SetAdmin(ctx, &store.User{Name: "local-admin", IsAdmin: true}, root, false))
	if u, _ := f.Store.UserByID(ctx, root.ID); !u.IsAdmin || log.Len() != 0 {
		t.Errorf("refused changes had an effect: %+v, log %s", u, log.String())
	}
	ok("a second admin", f.SetAdmin(ctx, root, bob, true))
	logged("a second admin", `"by":"root"`, `"action":"user.set_admin"`, `"target":"bob"`, `"detail":"admin=true"`)
	ok("the first steps back", f.SetAdmin(ctx, bob, root, false))
	ok("and returns", f.SetAdmin(ctx, bob, root, true))
	ok("bob steps back", f.SetAdmin(ctx, root, bob, false))

	// a profile change from an old session leaves the admin flag alone
	stale := *bob
	stale.IsAdmin = true
	ok("profile", f.UpdateProfile(ctx, &stale, &stale, "Bob", "bob@example.com"))
	if u, _ := f.Store.UserByID(ctx, bob.ID); u.IsAdmin || u.FullName != "Bob" || u.Email != "bob@example.com" {
		t.Errorf("after the profile change: %+v", u)
	}
	refused("someone else's profile", forbidden, f.UpdateProfile(ctx, eve, bob, "x", "x"))
	ok("an owner's organization", f.UpdateProfile(ctx, eve, org, "Acme", ""))

	// organizations keep an owner
	refused("the last owner leaves", "needs an owner", f.RemoveOrgMember(ctx, eve, org, eve.ID))
	refused("a site admin removes them", "needs an owner", f.RemoveOrgMember(ctx, root, org, eve.ID))
	refused("the last owner steps down", "needs an owner", f.SetOrgMember(ctx, eve, org, "eve", "member"))
	ok("still an owner", f.SetOrgMember(ctx, eve, org, "eve", "owner"))
	log.Reset()
	ok("a member", f.SetOrgMember(ctx, eve, org, "bob", "member"))
	logged("a member", `"action":"org.member.set"`, `"target":"acme"`, `"detail":"user=bob role=member"`)
	refused("one owner and a member", "needs an owner", f.RemoveOrgMember(ctx, eve, org, eve.ID))
	refused("a member manages", forbidden, f.SetOrgMember(ctx, bob, org, "bob", "owner"))
	ok("promoted", f.SetOrgMember(ctx, eve, org, "bob", "owner"))
	ok("now eve can step down", f.SetOrgMember(ctx, eve, org, "eve", "member"))
	ok("and leave", f.RemoveOrgMember(ctx, bob, org, eve.ID))
	logged("leaving", `"action":"org.member.remove"`, `"target":"acme"`, `"detail":"user=eve"`)
	ok("not a member", f.RemoveOrgMember(ctx, bob, org, eve.ID))

	// keys
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl x"
	refused("someone else's key", forbidden, f.AddKeyWithAccess(ctx, eve, bob, key, "full"))
	refused("a key for an organization", "no keys", f.AddKeyWithAccess(ctx, root, org, key, "full"))
	log.Reset()
	ok("an admin adds a key", f.AddKeyWithAccess(ctx, root, bob, key, "git"))
	logged("an admin adds a key", `"by":"root"`, `"action":"ssh_key.add"`, `"target":"bob"`, "SHA256:", `access=git`)
	if _, err := f.AddGPGKey(ctx, eve, bob, "x"); err == nil || err.Error() != forbidden {
		t.Errorf("someone else's GPG key: %v", err)
	}

	// runners
	_, err = f.CreateRunner(ctx, eve, "r1", nil, RunnerAccess{})
	refused("a user creates a runner", forbidden, err)
	tok, err := f.CreateRunner(ctx, root, "r1", []string{"docker"}, RunnerAccess{})
	ok("a runner", err)
	if strings.Contains(log.String(), tok) {
		t.Error("the runner's token is in the log")
	}
	logged("a runner", `"action":"runner.create"`, `"target":"r1"`, `"by":"root"`)
	rn, _ := f.Store.RunnerByToken(ctx, tok)
	refused("a user enables", forbidden, f.SetRunnerEnabled(ctx, eve, rn.ID, true))
	refused("a user labels", forbidden, f.SetRunnerLabels(ctx, eve, rn.ID, []string{"x"}))
	refused("a user deletes", forbidden, f.DeleteRunner(ctx, eve, rn.ID))
	log.Reset()
	if err := f.SetRunnerLabels(ctx, root, rn.ID, []string{"a b"}); err == nil || log.Len() != 0 {
		t.Errorf("a bad label: %v, log %s", err, log.String())
	}
	ok("disable", f.SetRunnerEnabled(ctx, root, rn.ID, false))
	logged("disable", `"action":"runner.change"`, `"target":"r1"`, `"detail":"enabled=false"`)
	ok("delete", f.DeleteRunner(ctx, root, rn.ID))
	refused("no such runner", store.ErrNotFound.Error(), f.DeleteRunner(ctx, root, rn.ID))
}
