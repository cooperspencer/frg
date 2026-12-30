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

// TestSecretProtection: the form protects a secret and a new value keeps
// that; P switches it; the list shows it.
func TestSecretProtection(t *testing.T) {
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
		"org":        ownerSecretsTab(ctx, org),
	} {
		row := func() *Row {
			for _, row := range tab.Load() {
				if strings.Contains(strings.Join(row.Cols, " "), "KEY") {
					return &row
				}
			}
			t.Fatalf("%s: KEY isn't listed", name)
			return nil
		}
		save := func(protected string) {
			t.Helper()
			cmd, _ := tab.Handle("s", nil)
			p := cmd().(pushMsg).p.(*FormPage)
			if _, err := p.submit(map[string]string{"Name": "KEY", "Value": "x", "Protected": protected}); err != nil {
				t.Fatal(err)
			}
		}
		shows := func(what string, want bool) {
			t.Helper()
			if got := strings.Contains(strings.Join(row().Cols, " "), "protected"); got != want {
				t.Errorf("%s: %s: shown as protected: %v", name, what, got)
			}
		}
		save("false")
		shows("new", false)
		save("true")
		shows("protected in the form", true)
		save("false")
		shows("a new value", true)
		for _, want := range []bool{false, true} {
			cmd, _ := tab.Handle("P", row())
			if cmd == nil {
				t.Fatalf("%s: P does nothing", name)
			}
			cmd()
			shows("P", want)
		}
	}
}
