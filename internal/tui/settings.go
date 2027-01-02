package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/store"
)

var forgeForbidden = forge.ErrForbidden

type settingItem struct {
	kind string // collab | secret
	name string
	id   int64
}

// days is the value of a form field for a number of days, empty for 0.
func days(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func serverDays(n int) string {
	if n == 0 {
		return "forever, like the server"
	}
	return fmt.Sprintf("%d, like the server (or less)", n)
}

func (s *repoState) settingsTab() *Tab {
	st, f, c := s.ctx.St, s.ctx.F, s.ctx.Ctx
	t := &Tab{Name: "Settings", List: NewList(st, Column{Title: "KIND", Width: 13}, Column{Title: "NAME", Flex: 1}, Column{Title: "VALUE", Flex: 1})}
	t.Header = func() string {
		r := s.repo
		vis := "public"
		if r.Private {
			vis = "private"
		}
		lfs := st.Faint.Render("off")
		if n, size, _ := f.Store.LFSUsage(c, r.ID); r.LFS {
			lfs = st.StatusOK.Render("on") + st.Faint.Render(fmt.Sprintf(" · %d object(s), %s", n, humanSize(size)))
		} else if n > 0 {
			lfs = st.Faint.Render(fmt.Sprintf("off · %d object(s), %s still served", n, humanSize(size)))
		}
		use, _ := f.ArtifactUsage(c, r)
		arts := humanSize(use.Bytes)
		if use.Limit > 0 {
			arts += " of " + humanSize(use.Limit)
		}
		cuse, _ := f.CacheUsage(c, r)
		caches := humanSize(cuse.Bytes)
		if cuse.Limit > 0 {
			caches += " of " + humanSize(cuse.Limit)
		}
		keepLogs, keepArts := f.KeepDays(r)
		return fmt.Sprintf(" %s %s   %s %s   %s %s   %s %s\n %s %s   %s %s   %s %s   %s %s", st.Subtle.Render("default branch"), st.Bold.Render(r.DefaultBranch),
			st.Subtle.Render("visibility"), st.Bold.Render(vis), st.Subtle.Render("owner"), st.Bold.Render(r.Owner),
			st.Subtle.Render("Git LFS"), lfs,
			st.Subtle.Render("artifacts"), st.Bold.Render(arts), st.Subtle.Render("caches"), st.Bold.Render(caches), st.Subtle.Render("kept"), st.Bold.Render(keepArts), st.Subtle.Render("logs kept"), st.Bold.Render(keepLogs))
	}
	t.Load = func() []Row {
		var rows []Row
		ms, _ := f.Store.RepoMirrors(c, s.repo.ID)
		for _, m := range ms {
			kind := st.Accent.Render("⇡ push mirror")
			if m.Direction == forge.MirrorPull {
				kind = st.Accent.Render("⇣ pull mirror")
			}
			rows = append(rows, Row{Cols: []string{kind, st.Bold.Render(m.URL), mirrorState(st, m)}, Data: settingItem{kind: "mirror", name: m.URL, id: m.ID}})
		}
		hs, _ := f.Webhooks(c, s.ctx.User, forge.WebhookScope{Repo: s.repo})
		for _, h := range hs {
			rows = append(rows, Row{Cols: []string{st.Accent.Render("webhook"), st.Bold.Render(h.URL), webhookState(st, h)}, Data: settingItem{kind: "webhook", name: h.URL, id: h.ID}})
		}
		rules, _ := f.Store.Protections(c, s.repo.ID)
		for _, pr := range rules {
			rows = append(rows, Row{Cols: []string{st.StatusRun.Render("🔒 protected"), st.Bold.Render(pr.Title()), st.Subtle.Render(pr.Summary())},
				Data: settingItem{kind: "protection", name: pr.Pattern}})
		}
		cs, _ := f.Store.Collaborators(c, s.repo.ID)
		for _, cb := range cs {
			rows = append(rows, Row{Cols: []string{st.Accent.Render("collaborator"), cb.User.Name, cb.Role}, Data: settingItem{"collab", cb.User.Name, cb.User.ID}})
		}
		locks, _, _ := f.ListLFSLocks(c, s.ctx.User, s.repo, "", "", "", forge.DefaultLFSLockLimit)
		for _, l := range locks {
			rows = append(rows, Row{Cols: []string{st.StatusWait.Render("lfs lock"), st.Bold.Render(l.Path), st.Subtle.Render(fmt.Sprintf("#%d · %s · %s", l.ID, l.Owner, ago(l.LockedAt)))},
				Data: settingItem{kind: "lfs-lock", name: l.Path, id: l.ID}})
		}
		envs, _ := f.Environments(c, s.ctx.User, s.repo)
		for _, env := range envs {
			summary := strings.Join(env.Refs, ", ")
			if summary == "" {
				summary = "any branch or tag"
			}
			if len(env.Approvers) > 0 {
				summary += " · approvers: " + strings.Join(env.Approvers, ", ")
			}
			rows = append(rows, Row{Cols: []string{st.Label.Render("environment"), st.Bold.Render(env.Name), st.Subtle.Render(summary)},
				Data: settingItem{kind: "environment", name: env.Name, id: env.ID}})
		}
		ss, _ := f.RepoSecrets(c, s.ctx.User, s.repo)
		for _, sc := range ss {
			if sc.Owner == "" {
				rows = append(rows, Row{Cols: []string{st.Label.Render("secret"), sc.Name, st.Faint.Render("•••••• (" + protectedNote(sc) + "set " + ago(sc.UpdatedAt) + ")")}, Data: settingItem{"secret", sc.Name, 0}})
				continue
			}
			note := protectedNote(sc) + "inherited from " + sc.Owner
			if sc.Overridden {
				note += " · overridden"
			}
			rows = append(rows, Row{Cols: []string{st.Faint.Render("secret"), st.Faint.Render(sc.Name), st.Faint.Render(note)}, Data: settingItem{"inherited", sc.Owner, 0}})
		}
		vs, _ := f.RepoVariables(c, s.ctx.User, s.repo)
		for _, v := range vs {
			if v.Owner == "" {
				rows = append(rows, Row{Cols: []string{st.Label.Render("variable"), v.Name, SanitizeLine(v.Value)}, Data: settingItem{kind: "variable", name: v.Name}})
				continue
			}
			note := " (inherited from " + v.Owner
			if v.Overridden {
				note += " · overridden"
			}
			rows = append(rows, Row{Cols: []string{st.Faint.Render("variable"), st.Faint.Render(v.Name), st.Faint.Render(SanitizeLine(v.Value) + note + ")")}, Data: settingItem{kind: "inherited variable", name: v.Owner}})
		}
		cachesList, _ := f.ListCaches(c, s.ctx.User, s.repo)
		for _, ce := range cachesList {
			rows = append(rows, Row{
				Cols: []string{st.Subtle.Render("ci cache"), st.Bold.Render(SanitizeLine(ce.CacheKey)), st.Subtle.Render(fmt.Sprintf("%s · %s · %s · used %s", ce.OSArch, humanSize(ce.Size), ce.Compression, ago(ce.LastUsedAt)))},
				Data: settingItem{kind: "cache", name: ce.CacheKey, id: ce.ID},
			})
		}
		t.List.Empty = "No protected branches or tags, collaborators, secrets or variables. Press p, t, c, s or V to add."
		return rows
	}
	t.Keys = []Key{{"e", "edit repo"}, {"E", "environment"}, {"M", "push mirror"}, {"y", "sync mirror"}, {"K", "deploy key"}, {"W", "webhook"}, {"v", "deliveries"}, {"g", "ping hook"}, {"p", "protect branch"}, {"t", "protect tags"}, {"c", "collaborator"}, {"s", "secret"}, {"P", "protect secret"}, {"V", "variable"}, {"C", "purge caches"}, {"enter", "open/edit"}, {"d", "remove"}, {"R", "rename"}, {"T", "transfer"}, {"A", "archive/unarchive"}, {"X", "delete repo"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		r := s.repo
		switch k {
		case "e":
			vis := "public"
			if r.Private {
				vis = "private"
			}
			return push(NewForm(s.ctx, "Edit "+r.FullName(), []*Field{
				{Label: "Description", Value: r.Description},
				{Label: "Default branch", Value: r.DefaultBranch},
				{Label: "Visibility", Options: []string{"public", "private"}, Value: vis},
				{Label: "Git LFS", Checkbox: true, Value: fmt.Sprint(r.LFS), Placeholder: "Store large files with Git LFS",
					Hint: "turning it off refuses new uploads; existing LFS files stay downloadable"},
				{Label: "Keep logs", Value: days(r.KeepLogDays), Placeholder: serverDays(f.Cfg.CI.KeepLogDays), Hint: "days after a run finished"},
				{Label: "Keep artifacts", Value: days(r.KeepArtifactDays), Placeholder: serverDays(f.Cfg.CI.KeepArtifactDays), Hint: "days after a run finished; the latest builds stay"},
			}, func(v map[string]string) (tea.Cmd, error) {
				cp := *r
				cp.Description, cp.DefaultBranch, cp.Private = v["Description"], v["Default branch"], v["Visibility"] == "private"
				cp.LFS = v["Git LFS"] == "true"
				var err error
				if cp.KeepLogDays, err = forge.ParseKeepDays(v["Keep logs"]); err != nil {
					return nil, err
				}
				if cp.KeepArtifactDays, err = forge.ParseKeepDays(v["Keep artifacts"]); err != nil {
					return nil, err
				}
				if _, err := s.git.ResolveRef(c, "refs/heads/"+cp.DefaultBranch); err != nil && !s.git.IsEmpty(c) {
					return nil, fmt.Errorf("branch %q does not exist", cp.DefaultBranch)
				}
				if err := f.UpdateRepo(c, s.ctx.User, &cp); err != nil {
					return nil, err
				}
				*r = cp
				return tea.Sequence(pop, toast("settings saved")), nil
			})), true
		case "c":
			return push(NewForm(s.ctx, "Add collaborator", []*Field{{Label: "User"}, {Label: "Role", Options: []string{"read", "write", "admin"}, Value: "write"}},
				func(v map[string]string) (tea.Cmd, error) {
					if err := f.SetCollaborator(c, s.ctx.User, r, v["User"], v["Role"]); err != nil {
						return nil, err
					}
					return tea.Sequence(pop, toast("collaborator saved")), nil
				})), true
		case "s":
			where := forge.NoSecretRefs
			if refs, _ := f.SecretRefs(c, s.ctx.User, r); len(refs) > 0 {
				where = "here: " + strings.Join(refs, ", ")
			}
			return push(secretForm(s.ctx, "Set CI secret", where, func(name, value string, protected *bool) error {
				return f.SetRepoSecret(c, s.ctx.User, r, name, value, protected)
			})), true
		case "V":
			return push(variableForm(s.ctx, r.FullName(), nil, func(name, value string) error {
				return f.SetRepoVariable(c, s.ctx.User, r, name, value)
			})), true
		case "P":
			if row == nil || row.Data.(settingItem).kind != "secret" {
				return toastErr(fmt.Errorf("select a secret of this repository first")), true
			}
			name := row.Data.(settingItem).name
			return toggleSecret(func() ([]forge.SecretInfo, error) { return f.RepoSecrets(c, s.ctx.User, r) }, name,
				func(on bool) error { return f.ProtectRepoSecret(c, s.ctx.User, r, name, on) }), true
		case "E":
			return push(envForm(s.ctx, r, nil)), true
		case "M":
			return push(mirrorForm(s.ctx, r, nil)), true
		case "W":
			return push(webhookForm(s.ctx, forge.WebhookScope{Repo: r}, nil)), true
		case "g":
			if row == nil || row.Data.(settingItem).kind != "webhook" {
				return toastErr(fmt.Errorf("select a webhook first")), true
			}
			it := row.Data.(settingItem)
			return do(func() error {
				_, err := f.PingWebhook(c, s.ctx.User, forge.WebhookScope{Repo: r}, it.id)
				return err
			}, "ping queued", refreshCmd), true
		case "v":
			if row == nil || row.Data.(settingItem).kind != "webhook" {
				return toastErr(fmt.Errorf("select a webhook first")), true
			}
			it := row.Data.(settingItem)
			sc := forge.WebhookScope{Repo: r}
			h, err := f.Webhook(c, s.ctx.User, sc, it.id)
			if err != nil {
				return toastErr(err), true
			}
			return push(webhookDeliveriesPage(s.ctx, sc, h)), true
		case "y", "K":
			if row == nil || row.Data.(settingItem).kind != "mirror" {
				return toastErr(fmt.Errorf("select a mirror first")), true
			}
			it := row.Data.(settingItem)
			if k == "y" {
				return do(func() error { return f.SyncMirrorNow(c, s.ctx.User, r, it.id) }, "syncing "+it.name+"…", refreshCmd), true
			}
			m, err := f.Store.MirrorByID(c, it.id)
			if err != nil || m.SSHPub == "" {
				return toastErr(fmt.Errorf("this mirror uses https; deploy keys are for ssh remotes")), true
			}
			access := "read access"
			if m.Direction == forge.MirrorPush {
				access = "write access"
			}
			body := st.Title.Render("Deploy key for "+m.URL) + "\n\n" +
				st.Subtle.Render("Add this public key to the remote repository with "+access+"\n(GitHub: Settings › Deploy keys; GitLab: Settings › Repository › Deploy keys),\nthen press y on the mirror to sync.") +
				"\n\n" + m.SSHPub + "\n"
			return push(NewTextPage(s.ctx, "deploy key", body)), true
		case "p":
			return push(protectForm(s.ctx, r, protect.Rule{Pattern: r.DefaultBranch, BlockOnChanges: true}, false)), true
		case "t":
			return push(tagRuleForm(s.ctx, r, protect.DefaultRules()[0], false)), true
		case "enter":
			if row == nil {
				return nil, false
			}
			if it := row.Data.(settingItem); it.kind == "variable" {
				vs, err := f.RepoVariables(c, s.ctx.User, r)
				if err != nil {
					return toastErr(err), true
				}
				return editVariable(s.ctx, r.FullName(), vs, it.name, func(name, value string) error {
					return f.SetRepoVariable(c, s.ctx.User, r, name, value)
				}), true
			}
			if it := row.Data.(settingItem); it.kind == "environment" {
				return push(environmentPage(s.ctx, r, it.name)), true
			}
			if it := row.Data.(settingItem); it.kind == "mirror" {
				m, err := f.Store.MirrorByID(c, it.id)
				if err != nil {
					return toastErr(err), true
				}
				return push(mirrorForm(s.ctx, r, m)), true
			}
			if it := row.Data.(settingItem); it.kind == "webhook" {
				sc := forge.WebhookScope{Repo: r}
				h, err := f.Webhook(c, s.ctx.User, sc, it.id)
				if err != nil {
					return toastErr(err), true
				}
				return push(webhookForm(s.ctx, sc, h)), true
			}
			if it := row.Data.(settingItem); it.kind == "protection" {
				rules, _ := f.Store.Protections(c, r.ID)
				for _, pr := range rules {
					if pr.Pattern == it.name && pr.IsTag() {
						return push(tagRuleForm(s.ctx, r, pr, true)), true
					}
					if pr.Pattern == it.name {
						return push(protectForm(s.ctx, r, pr, true)), true
					}
				}
			}
			return nil, false
		case "d":
			if row == nil {
				return nil, true
			}
			it := row.Data.(settingItem)
			if it.kind == "inherited" || it.kind == "inherited variable" {
				where := "Home › Account"
				if o, err := f.Store.UserByName(c, it.name); err == nil && o.IsOrg {
					where = "Home › Orgs › " + o.Name + " › Secrets"
					if it.kind != "inherited" {
						where = "Home › Orgs › " + o.Name + " › Variables"
					}
				}
				return toastErr(fmt.Errorf("inherited from %s; manage it in %s", it.name, where)), true
			}
			q := "Remove " + it.kind + " " + it.name + "?"
			if it.kind == "protection" {
				q = "Stop protecting " + protect.Rule{Pattern: it.name}.Title() + "?"
			}
			if it.kind == "mirror" && r.Mirror {
				if m, err := f.Store.MirrorByID(c, it.id); err == nil && m.Direction == forge.MirrorPull {
					q = "Stop mirroring " + it.name + "? The repository keeps its contents and becomes a normal, writable repository."
				}
			}
			return push(NewConfirm(s.ctx, q, func() tea.Cmd {
				return do(func() error {
					switch it.kind {
					case "environment":
						return f.DeleteEnvironment(c, s.ctx.User, r, it.name)
					case "secret":
						return f.DeleteRepoSecret(c, s.ctx.User, r, it.name)
					case "variable":
						return f.DeleteRepoVariable(c, s.ctx.User, r, it.name)
					case "protection":
						return f.RemoveProtection(c, s.ctx.User, r, it.name)
					case "mirror":
						err := f.RemoveMirror(c, s.ctx.User, r, it.id)
						if err == nil {
							r.Mirror = r.Mirror && func() bool { _, e := f.Store.PullMirror(c, r.ID); return e == nil }()
						}
						return err
					case "webhook":
						return f.RemoveWebhook(c, s.ctx.User, forge.WebhookScope{Repo: r}, it.id)
					case "lfs-lock":
						_, err := f.DeleteLFSLock(c, s.ctx.User, r, it.id, true)
						return err
					case "cache":
						return f.DeleteCache(c, s.ctx.User, r, it.id)
					}
					return f.RemoveCollaborator(c, s.ctx.User, r, it.id)
				}, "removed", refreshCmd)
			})), true
		case "C":
			return push(NewConfirm(s.ctx, "Purge all CI dependency caches for "+r.FullName()+"?", func() tea.Cmd {
				return do(func() error { _, err := f.PurgeRepoCaches(c, s.ctx.User, r); return err }, "caches purged", refreshCmd)
			})), true
		case "R":
			return push(NewForm(s.ctx, "Rename repository", []*Field{{Label: "New name", Value: r.Name}}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.RenameRepo(c, s.ctx.User, r, v["New name"]); err != nil {
					return nil, err
				}
				s.page.title = r.FullName()
				return tea.Sequence(pop, toast("renamed to "+r.FullName())), nil
			})), true
		case "T":
			owners, err := f.TransferTargets(c, s.ctx.User, r)
			if err != nil {
				return toastErr(err), true
			}
			hint := "you, or an organization you own"
			if len(owners) > 0 {
				hint = "for example " + strings.Join(owners, ", ")
			}
			return push(NewForm(s.ctx, "Transfer "+r.FullName(), []*Field{{Label: "New owner", Hint: hint + "; secrets, variables, runners and packages of " + r.Owner + " stay there"}}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.TransferRepo(c, s.ctx.User, r, strings.TrimSpace(v["New owner"])); err != nil {
					return nil, err
				}
				s.git, s.page.title = f.Git(r), r.FullName()
				return tea.Sequence(pop, toast("transferred to "+r.FullName()), refreshCmd), nil
			})), true
		case "A":
			q, done := "Archive "+r.FullName()+"? It becomes read-only for everyone: no pushes, issues, comments or pipelines, until you unarchive it.", "archived"
			if r.Archived {
				q, done = "Unarchive "+r.FullName()+"? People can change it again.", "unarchived"
			}
			return push(NewConfirm(s.ctx, q, func() tea.Cmd {
				return do(func() error { return f.SetArchived(c, s.ctx.User, r, !r.Archived) }, done, refreshCmd)
			})), true
		case "X":
			return push(NewForm(s.ctx, "Delete "+r.FullName(), []*Field{{Label: "Type the repository name to confirm", Placeholder: r.Name}},
				func(v map[string]string) (tea.Cmd, error) {
					if !confirmName(v["Type the repository name to confirm"], r.Name, r.FullName()) {
						return nil, fmt.Errorf("name does not match")
					}
					if err := f.DeleteRepo(c, s.ctx.User, r); err != nil {
						return nil, err
					}
					return tea.Sequence(pop, pop, toast("deleted "+r.FullName())), nil
				})), true
		}
		return nil, false
	}
	return t
}

var forgeFingerprint = forge.Fingerprint

var pushChoices = []string{"everyone with write access", "admins only", "nobody: pull requests only"}
var pushValues = []string{protect.PushWrite, protect.PushAdmin, protect.PushNone}

// protectForm creates or edits a branch protection rule.
func protectForm(ctx *Ctx, r *store.Repo, rule protect.Rule, editing bool) Page {
	push := pushChoices[0]
	for i, v := range pushValues {
		if v == rule.Push {
			push = pushChoices[i]
		}
	}
	title := "Protect a branch"
	if editing {
		title = "Protection of " + rule.Pattern
	}
	return NewForm(ctx, title, []*Field{
		{Label: "Branches", Value: rule.Pattern, Hint: "a name or pattern: main, release/*"},
		{Label: "Direct pushes", Options: pushChoices, Value: push},
		{Label: "Required approvals", Value: fmt.Sprint(rule.Approvals), Hint: "to merge a pull request (not by the author or whoever pushed last)"},
		{Label: "Required checks", Value: strings.Join(rule.Checks, ", "), Placeholder: "pipeline names, comma separated; * = all; empty = none"},
		{Label: "Block on changes", Checkbox: true, Value: fmt.Sprint(rule.BlockOnChanges), Placeholder: "No merging while a reviewer requests changes"},
		{Label: "Block on threads", Checkbox: true, Value: fmt.Sprint(rule.BlockOnThreads), Placeholder: "No merging while threads of review comments are open"},
		{Label: "Signed commits", Checkbox: true, Value: fmt.Sprint(rule.RequireSigned), Placeholder: "Require all commits to have a verified GPG or SSH signature"},
		{Label: "Merge-result CI", Checkbox: true, Value: fmt.Sprint(rule.MergeResult), Placeholder: "Run pull request pipelines against the merge result with this branch"},
		{Label: "Force pushes", Checkbox: true, Value: fmt.Sprint(rule.AllowForce), Placeholder: "Allow force pushes (rewriting history)"},
		{Label: "Deletion", Checkbox: true, Value: fmt.Sprint(rule.AllowDelete), Placeholder: "Allow deleting the branch"},
		{Label: "Admins", Checkbox: true, Value: fmt.Sprint(rule.AdminBypass), Placeholder: "Repository admins can bypass these rules"},
	}, func(v map[string]string) (tea.Cmd, error) {
		n, err := strconv.Atoi(strings.TrimSpace(v["Required approvals"]))
		if err != nil && strings.TrimSpace(v["Required approvals"]) != "" {
			return nil, fmt.Errorf("required approvals must be a number")
		}
		nr := protect.Rule{Pattern: v["Branches"], Approvals: n, Checks: strings.Split(v["Required checks"], ","),
			BlockOnChanges: v["Block on changes"] == "true", BlockOnThreads: v["Block on threads"] == "true", RequireSigned: v["Signed commits"] == "true",
			MergeResult: v["Merge-result CI"] == "true",
			AllowForce:  v["Force pushes"] == "true", AllowDelete: v["Deletion"] == "true", AdminBypass: v["Admins"] == "true"}
		for i, ch := range pushChoices {
			if ch == v["Direct pushes"] {
				nr.Push = pushValues[i]
			}
		}
		if err := nr.Validate(); err != nil {
			return nil, err
		}
		if err := ctx.F.SetProtection(ctx.Ctx, ctx.User, r, nr); err != nil {
			return nil, err
		}
		if editing && nr.Pattern != rule.Pattern {
			ctx.F.RemoveProtection(ctx.Ctx, ctx.User, r, rule.Pattern)
		}
		return tea.Sequence(pop, toast("protected "+nr.Pattern)), nil
	})
}

var createChoices = []string{"everyone with write access", "admins only", "nobody"}

// tagRuleForm creates or edits a protection rule for tags.
func tagRuleForm(ctx *Ctx, r *store.Repo, rule protect.Rule, editing bool) Page {
	title := "Protect tags"
	if editing {
		title = "Protection of " + rule.Title()
	}
	return NewForm(ctx, title, []*Field{
		{Label: "Tags", Value: rule.Name(), Hint: "a name or pattern: v*"},
		{Label: "Created by", Options: createChoices, Value: createChoices[max(0, slices.Index(pushValues, rule.Push))]},
		{Label: "Moving", Checkbox: true, Value: fmt.Sprint(rule.AllowForce), Placeholder: "Allow moving them to another commit"},
		{Label: "Deletion", Checkbox: true, Value: fmt.Sprint(rule.AllowDelete), Placeholder: "Allow deleting them"},
		{Label: "Admins", Checkbox: true, Value: fmt.Sprint(rule.AdminBypass), Placeholder: "Repository admins can bypass these rules"},
	}, func(v map[string]string) (tea.Cmd, error) {
		nr := protect.Rule{Pattern: protect.TagPattern(v["Tags"]), Push: pushValues[max(0, slices.Index(createChoices, v["Created by"]))],
			AllowForce: v["Moving"] == "true", AllowDelete: v["Deletion"] == "true", AdminBypass: v["Admins"] == "true"}
		if err := ctx.F.SetProtection(ctx.Ctx, ctx.User, r, nr); err != nil {
			return nil, err
		}
		if editing && nr.Pattern != rule.Pattern {
			if err := ctx.F.RemoveProtection(ctx.Ctx, ctx.User, r, rule.Pattern); err != nil {
				return nil, err
			}
		}
		return tea.Sequence(pop, toast("protected "+nr.Title())), nil
	})
}

func mirrorState(st *Styles, m *store.Mirror) string {
	every := "after every push"
	if m.Interval > 0 {
		every = "every " + forge.FormatInterval(m.Interval)
		if m.Direction == forge.MirrorPush {
			every = "after pushes and " + every
		}
	}
	switch {
	case m.LastError != "":
		return st.StatusFail.Render("✗ " + m.LastError)
	case m.LastSync.IsZero() && m.SSHPub != "" && m.LastTry.IsZero() && m.NextSync.IsZero():
		return st.StatusRun.Render("add the deploy key (K), then sync (y)")
	case m.LastSync.IsZero():
		return st.StatusRun.Render("waiting for the first sync")
	}
	return st.StatusOK.Render("✓ synced "+ago(m.LastSync)) + st.Faint.Render(" · "+every)
}

// mirrorForm adds a push mirror (m nil) or edits a mirror.
func mirrorForm(ctx *Ctx, r *store.Repo, m *store.Mirror) Page {
	title, url, user, iv, runCI := "Add a push mirror", "", "", "0", false
	choices := append([]string{"0"}, intervalChoices...)
	hint := "0 = only after pushes"
	if m != nil {
		title, url, user, runCI = "Mirror "+m.URL, m.URL, m.Username, m.RunCI
		iv = "0"
		for _, c := range intervalChoices {
			if d, _ := forge.ParseInterval(c); d == m.Interval {
				iv = c
			}
		}
		if m.Direction == forge.MirrorPull {
			choices, hint = intervalChoices, ""
		}
	}
	fields := []*Field{
		{Label: "Remote URL", Value: url, Placeholder: "https://github.com/owner/repo.git or git@github.com:owner/repo.git",
			Hint: "pushes branches and tags, and deletes remote branches frg doesn't have"},
		{Label: "Username", Value: user, Placeholder: "https remotes"},
		{Label: "Password or token", Secret: true, Placeholder: "https remotes; leave empty to keep the current one"},
		{Label: "Sync every", Options: choices, Value: iv, Hint: hint},
	}
	pull := m != nil && m.Direction == forge.MirrorPull
	if pull {
		fields[0].Hint = ""
		fields = append(fields, &Field{Label: "Pipelines", Checkbox: true, Value: fmt.Sprint(runCI), Placeholder: "Run pipelines for mirrored commits"})
	}
	return NewForm(ctx, title, fields, func(v map[string]string) (tea.Cmd, error) {
		d, _ := forge.ParseInterval(v["Sync every"])
		o := forge.MirrorOptions{URL: v["Remote URL"], Username: v["Username"], Password: v["Password or token"], Interval: d, RunCI: v["Pipelines"] == "true"}
		if m == nil {
			nm, err := ctx.F.AddPushMirror(ctx.Ctx, ctx.User, r, o)
			if err != nil {
				return nil, err
			}
			if nm.SSHPub != "" {
				return tea.Sequence(pop, toast("added; now add its deploy key to the remote (K)")), nil
			}
			return tea.Sequence(pop, toast("push mirror added")), nil
		}
		if err := ctx.F.UpdateMirror(ctx.Ctx, ctx.User, r, m.ID, o); err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("mirror saved, syncing…")), nil
	})
}
