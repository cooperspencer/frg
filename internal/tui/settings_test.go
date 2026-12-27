package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/rs/zerolog"
)

// TestTagRuleForm: the settings show the rule for v* that new repositories
// have; enter edits it, t adds another.
func TestTagRuleForm(t *testing.T) {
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
	tab := (&repoState{ctx: &Ctx{F: f, St: st, Ctx: c, User: u}, repo: r, git: f.Git(r)}).settingsTab()

	rows := func() (out []Row) {
		for _, row := range tab.Load() {
			if row.Data.(settingItem).kind == "protection" {
				out = append(out, row)
			}
		}
		return out
	}
	form := func(k string, row *Row) *FormPage {
		t.Helper()
		cmd, _ := tab.Handle(k, row)
		if cmd == nil {
			t.Fatalf("%s does nothing", k)
		}
		m, ok := cmd().(pushMsg)
		if !ok {
			t.Fatalf("%s opens nothing", k)
		}
		return m.p.(*FormPage)
	}
	submit := func(p *FormPage, change map[string]string) {
		t.Helper()
		v := map[string]string{}
		for _, fl := range p.fields {
			v[fl.Label] = fl.Value
		}
		for k, x := range change {
			if _, ok := v[k]; !ok {
				t.Fatalf("no field %q", k)
			}
			v[k] = x
		}
		if _, err := p.submit(v); err != nil {
			t.Fatal(err)
		}
	}

	submit(form("e", nil), map[string]string{"Keep logs": "30"})
	if saved, err := f.Store.RepoByID(c, r.ID); err != nil || saved.KeepLogDays != 30 || saved.KeepArtifactDays != 0 {
		t.Errorf("days: %+v, %v", saved, err)
	}
	if h := ansi.Strip(tab.Header()); !strings.Contains(h, "kept 180 days") || !strings.Contains(h, "logs kept 30 days") || !strings.Contains(h, "0 B of 10.0 GB") {
		t.Errorf("header: %s", h)
	}
	e := form("e", nil)
	v := map[string]string{}
	for _, fl := range e.fields {
		v[fl.Label] = fl.Value
	}
	v["Keep artifacts"] = "181"
	if _, err := e.submit(v); err == nil || !strings.Contains(err.Error(), "keeps artifacts for 180 days") {
		t.Errorf("more days than the server: %v", err)
	}

	rs := rows()
	if len(rs) != 1 || !strings.Contains(rs[0].Cols[1], "tags v*") || !strings.Contains(rs[0].Cols[2], "no moving · no delete") {
		t.Fatalf("a new repository's rules: %+v", rs)
	}
	submit(form("enter", &rs[0]), map[string]string{"Created by": "admins only", "Tags": "release-*"})
	rules, _ := f.Protections(c, u, r)
	if len(rules) != 1 || rules[0].Pattern != "refs/tags/release-*" || rules[0].Push != "admin" || rules[0].AllowDelete || rules[0].AllowForce {
		t.Errorf("edited and renamed: %+v", rules)
	}
	submit(form("t", nil), nil)
	if rules, _ = f.Protections(c, u, r); len(rules) != 2 {
		t.Errorf("after adding one: %+v", rules)
	}
}
