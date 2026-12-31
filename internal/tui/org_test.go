package tui

import (
	"context"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
)

// TestSecurityOrgMembersHiddenAfterLeaving: whoever was removed from an
// organization doesn't see its members any more, also on a page that is open.
func TestSecurityOrgMembersHiddenAfterLeaving(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	owner, _ := f.Store.CreateUser(ctx, "owner", false, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	org, err := f.CreateOrg(ctx, owner, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetOrgMember(ctx, owner, org, "bob", "member"); err != nil {
		t.Fatal(err)
	}
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	p, ok := newOrgPage(&Ctx{F: f, User: bob, St: st, Ctx: ctx}, org).(*TabPage)
	if !ok {
		t.Fatal("not a page of tabs")
	}
	members := p.tabs[0]
	if n := len(members.Load()); n != 2 {
		t.Fatalf("a member sees %d members, want 2", n)
	}
	if err := f.RemoveOrgMember(ctx, owner, org, bob.ID); err != nil {
		t.Fatal(err)
	}
	if rows := members.Load(); len(rows) != 0 {
		t.Fatalf("still sees %d members after leaving", len(rows))
	}
}
