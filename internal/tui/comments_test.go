package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

func TestEditComment(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Web.Enabled = true
	cfg.HTTP.PublicURL = "https://frg.example.com"
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	ctx := context.Background()
	admin, _ := f.Store.CreateUser(ctx, "admin", true, false)
	bob, _ := f.Store.CreateUser(ctx, "bob", false, false)
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	pic, err := f.AddAttachment(ctx, admin, r, "shot.png", strings.NewReader("\x89PNG\r\n\x1a\n"))
	if err != nil {
		t.Fatal(err)
	}
	i, err := f.CreateIssue(ctx, admin, r, "x", forge.AttachmentMarkdown(pic))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		u    *store.User
		body string
	}{{bob, "first"}, {admin, "the owner's"}, {bob, "second"}} {
		if err := f.Comment(ctx, c.u, r, i, &store.Comment{Body: c.body}); err != nil {
			t.Fatal(err)
		}
	}
	st := stylesFor(colorprofile.TrueColor)
	t.Cleanup(st.Close)
	open := func(u *store.User) *issueState {
		return &issueState{ctx: &Ctx{F: f, User: u, St: st, Ctx: ctx}, repo: r, issue: i}
	}
	s := open(bob)
	if view := strings.ReplaceAll(ansi.Strip(s.renderConversation(200)), "\n", ""); !strings.Contains(view, "https://frg.example.com/-/attachments/"+pic.UID) {
		t.Errorf("the picture has no address:\n%s", view)
	}
	cmd, ok := s.handle("E")
	if !ok || cmd == nil {
		t.Fatal("E does nothing")
	}
	form, ok := cmd().(pushMsg).p.(*FormPage)
	if !ok {
		t.Fatal("no form")
	}
	form.SetSize(120, 40)
	if v := form.values(); v["Comment"] != "second" {
		t.Errorf("starts with %q", v["Comment"])
	}
	if view := ansi.Strip(form.View()); !strings.Contains(view, "1 of 2") || strings.Contains(view, "the owner's") {
		t.Errorf("choice:\n%s", view)
	}
	form.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	if v := form.values(); v["Comment"] != "first" {
		t.Errorf("the other one is %q", v["Comment"])
	}
	form.Set("Comment", "changed")
	if _, err := form.submit(form.values()); err != nil {
		t.Fatal(err)
	}
	s.invalidate()
	if view := ansi.Strip(s.renderConversation(100)); !strings.Contains(view, "changed") || !strings.Contains(view, "edited") || strings.Contains(view, "first") {
		t.Errorf("after the edit:\n%s", view)
	}
	eve, _ := f.Store.CreateUser(ctx, "eve", false, false)
	if _, ok := open(eve).editComment()().(pushMsg); ok {
		t.Error("somebody without comments gets a form")
	}
}
