package protect

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRules(t *testing.T) {
	r := Rule{Pattern: " refs/heads/release/* ", Checks: []string{" ci ", "ci", "lint"}}
	if err := r.Validate(); err != nil || r.Pattern != "release/*" || r.Push != PushWrite || strings.Join(r.Checks, ",") != "ci,lint" {
		t.Errorf("validate: %v %+v", err, r)
	}
	for _, bad := range []Rule{{Pattern: ""}, {Pattern: "a b"}, {Pattern: "[x"}, {Pattern: "main", Push: "maybe"}, {Pattern: "main", Approvals: 99}} {
		if err := bad.Validate(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if !r.Matches("release/1.0") || r.Matches("release/1/hotfix") || r.Matches("main") {
		t.Error("pattern matching")
	}
	rules := []Rule{
		{Pattern: "*", Push: PushAdmin, Approvals: 1, AllowForce: true, AdminBypass: true, RequireSigned: true, MergeResult: true, Checks: []string{"lint"}},
		{Pattern: "main", Push: PushNone, Approvals: 2, AllowDelete: true, Checks: []string{"ci"}},
	}
	e, ok := Effective(rules, "main")
	if !ok || e.Push != PushNone || e.Approvals != 2 || e.AllowForce || e.AllowDelete || e.AdminBypass || !e.RequireSigned || !e.MergeResult || strings.Join(e.Checks, ",") != "lint,ci" {
		t.Errorf("effective: %+v", e)
	}
	if !strings.Contains(e.Summary(), "signed commits") || !strings.Contains(e.Summary(), "merge-result pipelines") {
		t.Errorf("summary missing expected fields: %q", e.Summary())
	}
	if _, ok := Effective(rules[1:], "dev"); ok {
		t.Error("dev is not protected")
	}
	ff := func(old, new string) bool { return old == "a" }
	cases := []struct {
		access string
		u      Update
		want   string
	}{
		{"write", Update{"a", "b", "refs/heads/dev"}, "only repository admins"},
		{"admin", Update{"a", "b", "refs/heads/dev"}, ""}, // bypass
		{"write", Update{"a", "b", "refs/tags/v1"}, ""},   // tags aren't branches
		{"write", Update{ZeroSHA, "b", "refs/heads/main"}, "pull request"},
		{"write", Update{"x", ZeroSHA, "refs/heads/main"}, "can't be deleted"},
	}
	for _, c := range cases {
		err := CheckPush(rules, c.access, c.u, ff)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s %+v: %v, want %q", c.access, c.u, err, c.want)
		}
	}
	force := []Rule{{Pattern: "main", Push: PushWrite}}
	if err := CheckPush(force, "write", Update{"z", "b", "refs/heads/main"}, ff); err == nil || !strings.Contains(err.Error(), "force") {
		t.Errorf("force push: %v", err)
	}

	// Effective must normalize Checks (dedupe and collapse "*") across multiple matching rules.
	wild := []Rule{
		{Pattern: "main", Push: PushNone, Checks: []string{"lint", "ci"}},
		{Pattern: "*", Push: PushWrite, Checks: []string{"ci", "*"}},
	}
	if eff, ok := Effective(wild, "main"); !ok || len(eff.Checks) != 1 || eff.Checks[0] != "*" {
		t.Errorf("multi-rule wildcard checks: ok=%v checks=%v", ok, eff.Checks)
	}
	dedupe := []Rule{
		{Pattern: "main", Checks: []string{"lint", "ci"}},
		{Pattern: "*", Checks: []string{"ci", "test"}},
	}
	if eff, ok := Effective(dedupe, "main"); !ok || strings.Join(eff.Checks, ",") != "lint,ci,test" {
		t.Errorf("multi-rule dedupe checks: ok=%v checks=%v", ok, eff.Checks)
	}

	// AllowDelete must still respect PushNone and PushAdmin.
	delNone := []Rule{{Pattern: "main", Push: PushNone, AllowDelete: true}}
	if err := CheckPush(delNone, PushAdmin, Update{"a", ZeroSHA, "refs/heads/main"}, ff); err == nil {
		t.Error("AllowDelete bypassed PushNone")
	}
	delAdmin := []Rule{{Pattern: "release/*", Push: PushAdmin, AllowDelete: true}}
	if err := CheckPush(delAdmin, PushWrite, Update{"a", ZeroSHA, "refs/heads/release/1"}, ff); err == nil {
		t.Error("AllowDelete bypassed PushAdmin for non-admin writer")
	}
	if err := CheckPush(delAdmin, PushAdmin, Update{"a", ZeroSHA, "refs/heads/release/1"}, ff); err != nil {
		t.Errorf("admin delete with PushAdmin+AllowDelete: %v", err)
	}
}

func TestTagRules(t *testing.T) {
	const z = ZeroSHA
	v := DefaultRules()[0]
	if err := v.Validate(); err != nil || v.Pattern != "refs/tags/v*" || v.Title() != "tags v*" || v.Summary() != "no moving · no delete" {
		t.Errorf("default rule: %v %+v %q", err, v, v.Summary())
	}
	admins := Rule{Pattern: "refs/tags/v*", Push: PushAdmin, AllowForce: true, AllowDelete: true}
	bypass := Rule{Pattern: "refs/tags/v*", Push: PushNone, AdminBypass: true}
	for _, c := range []struct {
		what   string
		rule   Rule
		access string
		u      Update
		want   string // "" = allowed
	}{
		{"create", v, PushWrite, Update{z, "a", "refs/tags/v1"}, ""},
		{"move", v, PushWrite, Update{"a", "b", "refs/tags/v1"}, "tag v1 is protected and can't be moved"},
		{"move, admin", v, PushAdmin, Update{"a", "b", "refs/tags/v1"}, "can't be moved"},
		{"delete", v, PushAdmin, Update{"a", z, "refs/tags/v1"}, "can't be deleted"},
		{"other tag", v, PushWrite, Update{"a", z, "refs/tags/nightly"}, ""},
		{"a branch of that name", v, PushWrite, Update{"a", z, "refs/heads/v1"}, ""},
		{"a branch called refs/tags/v1", v, PushWrite, Update{"a", z, "refs/heads/refs/tags/v1"}, ""},
		{"a branch rule", Rule{Pattern: "v*", Push: PushNone}, PushWrite, Update{"a", z, "refs/tags/v1"}, ""},
		{"admins create, writer", admins, PushWrite, Update{z, "a", "refs/tags/v1"}, "only repository admins may create"},
		{"admins create, writer moves", admins, PushWrite, Update{"a", "b", "refs/tags/v1"}, "only repository admins may move"},
		{"admins create, writer deletes", admins, PushWrite, Update{"a", z, "refs/tags/v1"}, "only repository admins may delete"},
		{"admins create, admin moves", admins, PushAdmin, Update{"a", "b", "refs/tags/v1"}, ""},
		{"nobody", bypass, PushWrite, Update{z, "a", "refs/tags/v1"}, "nobody may create"},
		{"bypass", bypass, PushAdmin, Update{"a", "b", "refs/tags/v1"}, ""},
	} {
		err := CheckPush([]Rule{c.rule}, c.access, c.u, func(_, _ string) bool { return true })
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.what, err, c.want)
		}
	}
	// the strictest of several rules wins
	if r, ok := EffectiveTag([]Rule{admins, v}, "v1"); !ok || r.Push != PushAdmin || r.AllowForce || r.AllowDelete {
		t.Errorf("combined: %+v", r)
	}
	for _, bad := range []Rule{{Pattern: "refs/tags/"}, {Pattern: "refs/tags/-x"}, {Pattern: "refs/tags/[a"}, {Pattern: "refs/tags/v*", Approvals: 1},
		{Pattern: "refs/tags/v*", Checks: []string{"ci"}}, {Pattern: "refs/tags/v*", RequireSigned: true}, {Pattern: "refs/tags/v*", MergeResult: true}} {
		if bad.Validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if TagPattern(" refs/tags/v* ") != "refs/tags/v*" {
		t.Error("the prefix was added twice")
	}
}

// A repository's own hook runs after the rules, and can refuse as well.
func TestOwnHook(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_DIR", dir)
	t.Setenv(EnvRules, `[{"pattern":"refs/tags/v*","push":"write"}]`)
	t.Setenv(EnvAccess, "write")
	t.Setenv(EnvHint, "pr create")
	hook := func(script string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(dir, "hooks", "pre-receive")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.Remove(p)
		if err := os.WriteFile(p, []byte(script), mode); err != nil {
			t.Fatal(err)
		}
	}
	run := func(in string) (int, string) {
		var stderr bytes.Buffer
		return RunHook(strings.NewReader(in), &stderr), stderr.String()
	}
	const ok, bad = ZeroSHA + " a refs/tags/v1\n", "a b refs/tags/v1\n"
	if code, out := run(ok); code != 0 {
		t.Errorf("no own hook: %d %s", code, out)
	}
	hook("#!/bin/sh\necho own; cat; exit 3\n", 0o755)
	if code, out := run(ok); code != 3 || out != "own\n"+ok {
		t.Errorf("own hook: %d %q", code, out)
	}
	if code, out := run(bad); code != 1 || strings.Contains(out, "own") || !strings.Contains(out, "can't be moved") || strings.Contains(out, "pull request") {
		t.Errorf("refused by a rule: %d %q", code, out)
	}
	hook("#!/bin/sh\nexit 3\n", 0o644)
	if code, _ := run(ok); code != 0 {
		t.Error("a hook that isn't executable must be skipped, as git does")
	}
}

func TestRunHook(t *testing.T) {
	var stderr bytes.Buffer
	os.Unsetenv(EnvRules)
	if RunHook(strings.NewReader("a b refs/heads/main\n"), &stderr) != 0 {
		t.Error("no rules: the hook must allow")
	}
	t.Setenv(EnvRules, `[{"pattern":"main","push":"none"}]`)
	t.Setenv(EnvAccess, "write")
	t.Setenv(EnvHint, "ssh host pr create x/y <branch>")
	if RunHook(strings.NewReader("a b refs/heads/main\na b refs/heads/dev\n"), &stderr) != 1 {
		t.Error("protected branch: the hook must reject")
	}
	if out := stderr.String(); !strings.Contains(out, "✗ main is protected") || !strings.Contains(out, "pr create x/y") {
		t.Errorf("hook output: %q", out)
	}
	if s := HookScript("/opt/my forge/it's"); !strings.Contains(s, `exec '/opt/my forge/it'\''s' hook pre-receive`) {
		t.Errorf("script quoting: %s", s)
	}
}

func TestKeyringQueryError(t *testing.T) {
	if _, err := loadKeyringFromDB(t.TempDir() + "/empty.db"); err == nil {
		t.Fatal("accepted database without key tables")
	}
}

// TestReviewed: what a writer can change alone isn't reviewed, whatever else
// the rules forbid; several rules count together.
func TestReviewed(t *testing.T) {
	for _, c := range []struct {
		name  string
		rules []Rule
		want  bool
	}{
		{"no rule", nil, false},
		{"only no force push", []Rule{{Pattern: "main", Push: PushWrite}}, false},
		{"approvals, but writers push", []Rule{{Pattern: "main", Push: PushWrite, Approvals: 2}}, false},
		{"pull requests that writers merge alone", []Rule{{Pattern: "main", Push: PushNone, Checks: []string{"*"}}}, false},
		{"pull requests with an approval", []Rule{{Pattern: "main", Push: PushNone, Approvals: 1}}, true},
		{"admins push", []Rule{{Pattern: "main", Push: PushAdmin}}, true},
		{"two rules together", []Rule{{Pattern: "main", Push: PushNone}, {Pattern: "m*", Push: PushWrite, Approvals: 1}}, true},
		{"another branch", []Rule{{Pattern: "release/*", Push: PushAdmin}}, false},
		{"a rule for tags", []Rule{{Pattern: TagPattern("main"), Push: PushAdmin}}, false},
	} {
		if r, _ := Effective(c.rules, "main"); r.Reviewed() != c.want {
			t.Errorf("%s: %v", c.name, !c.want)
		}
	}
	for push, want := range map[string]bool{PushWrite: false, PushAdmin: true, PushNone: true} {
		if r, _ := EffectiveTag([]Rule{{Pattern: TagPattern("v*"), Push: push}}, "v1"); r.Reviewed() != want {
			t.Errorf("tags, %s: %v", push, !want)
		}
	}
	if r, _ := EffectiveTag(DefaultRules(), "v1"); r.Reviewed() {
		t.Error("the default rule lets every writer create v tags")
	}
}
