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

func TestWebhookSettingsTUI(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Mirror.AllowLoopback = true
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
	tab := (&repoState{ctx: ctx, repo: r, git: f.Git(r)}).settingsTab()

	hookRows := func() (out []Row) {
		for _, row := range tab.Load() {
			if row.Data.(settingItem).kind == "webhook" {
				out = append(out, row)
			}
		}
		return out
	}

	// Add webhook via W
	cmd, ok := tab.Handle("W", nil)
	if !ok || cmd == nil {
		t.Fatal("W did not open webhook form")
	}
	fp := cmd().(pushMsg).p.(*FormPage)
	v := map[string]string{}
	for _, fl := range fp.fields {
		v[fl.Label] = fl.Value
	}
	v["URL"] = "http://127.0.0.1:9999/hook"
	v["Events"] = "push,issue"
	if _, err := fp.submit(v); err != nil {
		t.Fatalf("add webhook: %v", err)
	}
	rows := hookRows()
	if len(rows) != 1 || !strings.Contains(ansi.Strip(rows[0].Cols[1]), "127.0.0.1:9999/hook") {
		t.Fatalf("webhook rows after add: %+v", rows)
	}

	// Edit webhook via enter
	cmd, ok = tab.Handle("enter", &rows[0])
	if !ok || cmd == nil {
		t.Fatal("enter did not open edit webhook form")
	}
	fp = cmd().(pushMsg).p.(*FormPage)
	v = map[string]string{}
	for _, fl := range fp.fields {
		v[fl.Label] = fl.Value
	}
	v["Events"] = "pipeline"
	v["Active"] = "false"
	if _, err := fp.submit(v); err != nil {
		t.Fatalf("edit webhook: %v", err)
	}
	hs, err := f.Webhooks(c, u, forge.WebhookScope{Repo: r})
	if err != nil || len(hs) != 1 || hs[0].Active || strings.Join(hs[0].Events, ",") != "pipeline" {
		t.Fatalf("edited webhook: %+v %v", hs, err)
	}

	// Ping via g, inspect deliveries via v
	cmd, ok = tab.Handle("g", &rows[0])
	if !ok || cmd == nil {
		t.Fatal("g did not queue ping")
	}
	cmd() // run the do() action
	cmd, ok = tab.Handle("v", &rows[0])
	if !ok || cmd == nil {
		t.Fatal("v did not open deliveries page")
	}
	dp := cmd().(pushMsg).p.(*TabPage)
	drows := dp.tabs[0].Load()
	if len(drows) != 1 {
		t.Fatalf("expected 1 delivery row, got %d", len(drows))
	}
	// Inspect delivery detail via enter
	cmd, ok = dp.tabs[0].Handle("enter", &drows[0])
	if !ok || cmd == nil {
		t.Fatal("enter on delivery did not open detail page")
	}
	tp := cmd().(pushMsg).p.(*TextPage)
	if !strings.Contains(ansi.Strip(tp.content), "ping") {
		t.Fatalf("delivery detail missing event: %s", tp.content)
	}

	// Remove webhook via d
	cmd, ok = tab.Handle("d", &rows[0])
	if !ok || cmd == nil {
		t.Fatal("d did not open confirm")
	}
	cp := cmd().(pushMsg).p.(*ConfirmPage)
	cp.onYes()()
	if len(hookRows()) != 0 {
		t.Fatalf("webhook still present after delete")
	}
}
