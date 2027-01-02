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
	"github.com/rs/zerolog"
)

// A archives and unarchives a repository, whose settings stay; T transfers it.
func TestArchiveAndTransferKeys(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := context.Background()
	u, _ := f.Store.CreateUser(c, "andy", false, false)
	if _, err := f.CreateOrg(c, u, "acme"); err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(c, u, "andy", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	st := stylesFor(colorprofile.Ascii)
	defer st.Close()
	p := NewRepoPage(&Ctx{F: f, St: st, Ctx: c, User: u}, r).(*TabPage)
	settings := func() *Tab {
		t.Helper()
		if last := p.tabs[len(p.tabs)-1]; last.Name == "Settings" {
			return last
		}
		t.Fatal("no settings")
		return nil
	}
	press := func(k string) tea.Msg {
		t.Helper()
		cmd, _ := settings().Handle(k, nil)
		if cmd == nil {
			t.Fatalf("%s does nothing", k)
		}
		return cmd()
	}
	for _, want := range []bool{true, false, true} {
		m, ok := press("A").(pushMsg)
		if !ok {
			t.Fatal("A asks nothing")
		}
		m.p.(*ConfirmPage).onYes()()
		if !p.recheckFn() || r.Archived != want {
			t.Fatalf("archived: %v, want %v", r.Archived, want)
		}
		if got := strings.Contains(ansi.Strip(p.top()), "archived, read-only"); got != want {
			t.Errorf("the summary says archived: %v, want %v", got, want)
		}
	}
	if _, err := f.CreateIssue(c, u, r, "x", ""); err == nil {
		t.Error("an issue in an archived repository")
	}

	m, ok := press("T").(pushMsg)
	if !ok {
		t.Fatal("T opens nothing")
	}
	form := m.p.(*FormPage)
	if !strings.Contains(form.fields[0].Hint, "acme") {
		t.Errorf("hint: %s", form.fields[0].Hint)
	}
	if _, err := form.submit(map[string]string{"New owner": "nobody"}); err == nil {
		t.Error("transferred to nobody")
	}
	if _, err := form.submit(map[string]string{"New owner": " acme "}); err != nil {
		t.Fatal(err)
	}
	if r.FullName() != "acme/app" || p.title != "acme/app" || !r.Archived {
		t.Errorf("after the transfer: %+v, %s", r, p.title)
	}
	settings().Load()
}
