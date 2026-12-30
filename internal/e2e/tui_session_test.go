package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/tui"
	gossh "golang.org/x/crypto/ssh"
)

// TestTUISessionReauth: an open TUI session follows changes to its account
// at the next key press: lost admin rights apply at once, and a removed key
// or deleted account ends the session.
func TestTUISessionReauth(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f

	session := func(u *store.User) (*tui.Ctx, func(string) bool) {
		t.Helper()
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		pk, _ := gossh.NewPublicKey(pub)
		if err := f.AddKey(ctx, u, string(gossh.MarshalAuthorizedKey(pk))); err != nil {
			t.Fatal(err)
		}
		cp := *u
		c := &tui.Ctx{F: f, User: &cp, PubKey: pk, St: tui.NewStyles(colorprofile.Ascii, true), Ctx: ctx}
		app := tui.New(c, tui.NewHome(c))
		t.Cleanup(app.Close)
		// press reports whether the session is still alive after a key
		press := func(k string) bool {
			r := []rune(k)
			_, cmd := app.Update(tea.KeyPressMsg{Code: r[0], Text: k})
			if cmd == nil {
				return true
			}
			_, quit := cmd().(tea.QuitMsg)
			return !quit
		}
		return c, press
	}

	// demoted while the session is open
	carol, _ := f.Store.CreateUser(ctx, "carol", true, false)
	c, press := session(carol)
	if !press("j") || !c.User.SiteAdmin() {
		t.Fatal("admin session should run as admin")
	}
	if err := f.SetAdmin(ctx, e.admin, carol, false); err != nil {
		t.Fatal(err)
	}
	if !press("j") {
		t.Fatal("a demoted admin keeps their session")
	}
	if c.User.SiteAdmin() {
		t.Error("the session still has admin rights after the demotion")
	}

	// key removed
	dave, _ := f.Store.CreateUser(ctx, "dave", false, false)
	_, press = session(dave)
	keys, _ := f.Store.SSHKeys(ctx, dave.ID)
	f.Store.DeleteSSHKey(ctx, dave.ID, keys[0].ID)
	if press("j") {
		t.Error("the session survived the removal of its key")
	}

	// key downgraded to git-read ends the open TUI session
	frank, _ := f.Store.CreateUser(ctx, "frank", false, false)
	_, press = session(frank)
	if !press("j") {
		t.Fatal("frank session should start alive")
	}
	fkeys, _ := f.Store.SSHKeys(ctx, frank.ID)
	if err := f.Store.SetSSHKeyAccess(ctx, frank.ID, fkeys[0].ID, store.KeyAccessGitRead); err != nil {
		t.Fatal(err)
	}
	if press("j") {
		t.Error("the TUI session survived its key being restricted to git-read")
	}

	// account deleted
	erin, _ := f.Store.CreateUser(ctx, "erin", false, false)
	_, press = session(erin)
	f.Store.DeleteUser(ctx, erin.ID)
	if press("j") {
		t.Error("the session survived the deletion of its account")
	}
}

func TestTUIRegisterEscRespectsAnonymousRead(t *testing.T) {
	t.Parallel()

	e := setup(t)
	ctx := context.Background()
	f := e.f

	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	pk, _ := gossh.NewPublicKey(pub)

	r, err := f.CreateRepo(ctx, e.admin, e.admin.Name, "pub", "visible only if anon allowed", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateIssue(ctx, e.admin, r, "hello", "world"); err != nil {
		t.Fatal(err)
	}

	t.Run("anonymous_read false quits on esc and hides feed/repos", func(t *testing.T) {
		f.Cfg.AnonymousRead = false
		c := &tui.Ctx{F: f, User: nil, PubKey: pk, St: tui.NewStyles(colorprofile.Ascii, true), Ctx: ctx}
		reg := tui.NewRegisterPage(c, false)
		app := tui.New(c, reg)
		t.Cleanup(app.Close)
		app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		view := app.View().Content
		if strings.Contains(view, "browse anonymously") {
			t.Errorf("register view advertised anonymous browsing with AnonymousRead=false: %q", view)
		}
		if !strings.Contains(view, "esc to quit") {
			t.Errorf("register view missing quit hint with AnonymousRead=false: %q", view)
		}

		_, cmd := app.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		if cmd == nil {
			t.Fatal("esc on register page returned nil cmd with AnonymousRead=false")
		}
		if _, quit := cmd().(tea.QuitMsg); !quit {
			t.Fatalf("esc on register page did not quit with AnonymousRead=false; got %T", cmd())
		}

		// Defense-in-depth: Forge read helpers return empty when AnonymousRead=false.
		if rs, err := f.VisibleRepos(ctx, nil); err != nil || len(rs) != 0 {
			t.Errorf("VisibleRepos(nil) with AnonymousRead=false = %d, %v", len(rs), err)
		}
		if evs, err := f.Feed(ctx, nil, 50); err != nil || len(evs) != 0 {
			t.Errorf("Feed(nil) with AnonymousRead=false = %d, %v", len(evs), err)
		}
		if cs, err := f.Contributions(ctx, nil, e.admin.ID, time.Now().Add(-24*time.Hour)); err != nil || len(cs) != 0 {
			t.Errorf("Contributions(nil) with AnonymousRead=false = %d, %v", len(cs), err)
		}
		if acc := c.Access(r); acc != store.AccessNone {
			t.Errorf("Ctx.Access(pub) with AnonymousRead=false = %v, want AccessNone", acc)
		}
	})

	t.Run("anonymous_read true allows browsing on esc", func(t *testing.T) {
		f.Cfg.AnonymousRead = true
		c := &tui.Ctx{F: f, User: nil, PubKey: pk, St: tui.NewStyles(colorprofile.Ascii, true), Ctx: ctx}
		reg := tui.NewRegisterPage(c, false)
		app := tui.New(c, reg)
		t.Cleanup(app.Close)
		app.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		if view := app.View().Content; !strings.Contains(view, "browse anonymously") {
			t.Errorf("register view missing anonymous browsing hint: %q", view)
		}

		_, cmd := app.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		if cmd == nil {
			t.Fatal("esc on register page returned nil cmd")
		}
		if _, quit := cmd().(tea.QuitMsg); quit {
			t.Fatal("esc on register page unexpectedly quit with AnonymousRead=true")
		}
	})
}
