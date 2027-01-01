package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
)

// TestVariableForms: V adds a variable, enter changes it, also one with
// several lines, and the lists show values on one line.
func TestVariableForms(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	f, err := forge.New(cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c := context.Background()
	u, _ := f.Store.CreateUser(c, "andy", true, false)
	r, err := f.CreateRepo(c, u, "andy", "app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	st := stylesFor(colorprofile.Ascii)
	defer st.Close()
	ctx := &Ctx{F: f, St: st, Ctx: c, User: u}
	org, err := f.CreateOrg(c, u, "acme")
	if err != nil {
		t.Fatal(err)
	}
	for name, tab := range map[string]*Tab{
		"repository": (&repoState{ctx: ctx, repo: r, git: f.Git(r)}).settingsTab(),
		"org":        ownerVariablesTab(ctx, org),
		"account":    accountTab(ctx),
	} {
		row := func(want string) *Row {
			t.Helper()
			for _, row := range tab.Load() {
				if cols := strings.Join(row.Cols, " "); strings.Contains(cols, "HOST") {
					if !strings.Contains(cols, want) || strings.Contains(cols, "\n") {
						t.Errorf("%s: %q, want %q", name, cols, want)
					}
					return &row
				}
			}
			t.Fatalf("%s: HOST isn't listed", name)
			return nil
		}
		form := func(key string, row *Row) *FormPage {
			t.Helper()
			cmd, _ := tab.Handle(key, row)
			if cmd == nil {
				t.Fatalf("%s: %s does nothing", name, key)
			}
			return cmd().(pushMsg).p.(*FormPage)
		}
		if _, err := form("V", nil).submit(map[string]string{"Name": "host", "Value": "a.example.com"}); err != nil {
			t.Fatal(err)
		}
		p := form("enter", row("a.example.com"))
		if len(p.fields) != 1 || p.values()["Value"] != "a.example.com" {
			t.Errorf("%s: edit form: %v", name, p.values())
		}
		if _, err := p.submit(map[string]string{"Value": "one\ntwo"}); err != nil {
			t.Fatal(err)
		}
		if p = form("enter", row("one")); p.values()["Value"] != "one\ntwo" {
			t.Errorf("%s: several lines: %q", name, p.values()["Value"])
		}
	}
}
