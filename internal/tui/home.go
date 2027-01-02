package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func NewHome(ctx *Ctx) Page {
	st := ctx.St
	f, c := ctx.F, ctx.Ctx
	var tabs []*Tab

	// --- repositories
	repos := &Tab{Name: "Repositories", List: NewList(st,
		Column{Title: "REPOSITORY", Flex: 2}, Column{Title: "DESCRIPTION", Flex: 3}, Column{Title: "", Width: 8}, Column{Title: "UPDATED", Width: 10, Right: true})}
	repos.List.Empty = "No repositories yet. Press n to create one, or push to an empty one."
	repos.Load = func() []Row {
		rs, _ := f.VisibleRepos(c, ctx.User)
		var rows []Row
		for _, r := range rs {
			vis := st.Faint.Render("public")
			if r.Private {
				vis = st.StatusRun.Render("private")
			}
			name := st.Bold.Render(r.FullName())
			if r.ForkOf != 0 {
				name += st.Faint.Render(" ⑂")
			}
			if r.Mirror {
				name += st.Accent.Render(" ⇣")
			}
			if r.Archived {
				name += st.Faint.Render(" archived")
			}
			desc := SanitizeLine(r.Description)
			rows = append(rows, Row{Cols: []string{name, st.Subtle.Render(desc), vis, st.Faint.Render(ago(r.UpdatedAt))},
				Filter: r.FullName() + " " + desc, Data: r})
		}
		return rows
	}
	repos.Keys = []Key{{"enter", "open"}, {"n", "new repo"}, {"m", "new mirror"}}
	repos.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "enter":
			if row != nil {
				return push(NewRepoPage(ctx, row.Data.(*store.Repo))), true
			}
		case "n":
			return push(newRepoForm(ctx)), true
		case "m":
			return push(newMirrorForm(ctx)), true
		}
		return nil, false
	}
	tabs = append(tabs, repos)

	// --- activity feed
	activity := &Tab{Name: "Activity", List: NewList(st, Column{Title: "REPOSITORY", Width: 24}, Column{Title: "EVENT", Flex: 1}, Column{Title: "WHEN", Width: 10, Right: true})}
	var graph *activityGraph // yours, above the feed
	if ctx.User != nil {
		graph = newActivityGraph(ctx, ctx.User)
	}
	activity.Load = func() []Row {
		if graph != nil {
			graph.Load()
		}
		evs, _ := f.Feed(c, ctx.User, 200)
		return eventRows(st, evs)
	}
	activity.Keys = []Key{{"enter", "open repo"}}
	activity.Handle = openEventRepo(ctx)
	tabs = append(tabs, activity)

	if ctx.User != nil {
		notif := &Tab{Name: "Inbox", List: NewList(st, Column{Title: "", Width: 1}, Column{Title: "REPOSITORY", Width: 24}, Column{Title: "EVENT", Flex: 1}, Column{Title: "WHEN", Width: 10, Right: true})}
		notif.List.Empty = "No notifications. You get them for your conversations and mentions, and for repositories you watch (w)."
		notif.Load = func() []Row {
			evs, _ := f.Notifications(c, ctx.User, 200)
			var rows []Row
			for _, e := range evs {
				dot := " "
				if !e.Read {
					dot = st.Label.Render("●")
				}
				what := SanitizeLine(e.Summary)
				if e.Reason == store.ReasonMentioned {
					what = st.Label.Render("@you ") + what
				}
				rows = append(rows, Row{Cols: []string{dot, st.Accent.Render(e.Repo), what, st.Faint.Render(ago(e.CreatedAt))}, Data: e})
			}
			return rows
		}
		notif.Keys = []Key{{"enter", "open repo"}, {"m", "mark all read"}}
		openRepo := openEventRepo(ctx)
		notif.Handle = func(k string, row *Row) (tea.Cmd, bool) {
			if k == "m" {
				return do(func() error { return f.ReadNotifications(c, ctx.User) }, "marked as read", refreshCmd), true
			}
			return openRepo(k, row)
		}
		tabs = append(tabs, notif, toReviewTab(ctx))
		tabs = append(tabs, orgsTab(ctx), accountTab(ctx))
	}
	if ctx.User != nil && ctx.User.IsAdmin {
		admin := func() bool { return ctx.User.SiteAdmin() }
		tabs = append(tabs, guardKeys(runnersTab(ctx), admin), guardKeys(usersTab(ctx), admin))
	}
	if f.Cfg.Packages.Enabled && len(tabs) >= 2 {
		pk := packagesTab(ctx, "No packages yet. Push an image or upload a file — see `ssh host help package`.", func() []*store.Package {
			ps, _ := f.VisiblePackages(c, ctx.pkgActor(), nil)
			return ps
		})
		tabs = append(tabs[:2], append([]*Tab{pk}, tabs[2:]...)...)
	}
	// code search across every repository, right after the repository list
	search := newSearchPane(ctx, nil, false)
	tabs = append(tabs[:1], append([]*Tab{{Name: "Search", Custom: search}}, tabs[1:]...)...)
	p := NewTabPage(ctx, "Home", tabs)
	if graph != nil {
		activity.Header = func() string { return graph.View(p.w, p.h) }
	}
	p.global = func(k string) (tea.Cmd, bool) {
		if k == "S" {
			p.selectTab(1, false)
			return search.focusInput(), true
		}
		return nil, false
	}
	p.globalKeys = []Key{{"S", "search code"}}
	p.top = func() string {
		if ctx.User == nil {
			return st.Subtle.Render(" Browsing anonymously. Register an SSH key to collaborate.")
		}
		return ""
	}
	if ctx.User != nil {
		p.top = nil
	}
	return p
}

// toReviewTab lists the pull requests that wait for the user's review.
func toReviewTab(ctx *Ctx) *Tab {
	st := ctx.St
	t := &Tab{Name: "To review", List: NewList(st, Column{Title: "REPOSITORY", Width: 24}, Column{Title: "PULL REQUEST", Flex: 1}, Column{Title: "ASKED BY", Width: 16}, Column{Title: "WHEN", Width: 10, Right: true})}
	t.List.Empty = "Nobody is waiting for your review."
	t.Load = func() []Row {
		ws, _ := ctx.F.ReviewsWanted(ctx.Ctx, ctx.User)
		var rows []Row
		for _, w := range ws {
			title := fmt.Sprintf("#%d %s", w.Issue.Number, SanitizeLine(w.Issue.Title))
			rows = append(rows, Row{Cols: []string{st.Accent.Render(w.Repo.FullName()), title, st.Subtle.Render(w.By), st.Faint.Render(ago(w.At))},
				Filter: w.Repo.FullName() + " " + title, Data: w})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "open"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if k != "enter" || row == nil {
			return nil, false
		}
		w := row.Data.(forge.WantedReview)
		return push(NewIssuePage(ctx, w.Repo, w.Issue)), true
	}
	return t
}

func refreshCmd() tea.Msg { return refreshMsg{"local"} }

func eventRows(st *Styles, evs []store.Event) []Row {
	var rows []Row
	for _, e := range evs {
		rows = append(rows, Row{Cols: []string{st.Accent.Render(e.Repo), SanitizeLine(e.Summary), st.Faint.Render(ago(e.CreatedAt))}, Data: e})
	}
	return rows
}

func openEventRepo(ctx *Ctx) func(string, *Row) (tea.Cmd, bool) {
	return func(k string, row *Row) (tea.Cmd, bool) {
		if k != "enter" || row == nil {
			return nil, false
		}
		e := row.Data.(store.Event)
		r, _, err := ctx.F.ResolveRepo(ctx.Ctx, ctx.User, e.Repo, store.AccessRead)
		if err != nil {
			return toastErr(err), true
		}
		return push(NewRepoPage(ctx, r)), true
	}
}

func newRepoForm(ctx *Ctx) Page {
	if ctx.User == nil {
		return NewConfirm(ctx, "You need an account to create repositories.", func() tea.Cmd { return nil })
	}
	owners := []string{ctx.User.Name}
	users, _ := ctx.F.Store.ListUsers(ctx.Ctx)
	for _, u := range users {
		if u.IsOrg && ctx.F.Store.CanCreateIn(ctx.Ctx, ctx.User, u) {
			owners = append(owners, u.Name)
		}
	}
	return NewForm(ctx, "New repository", []*Field{
		{Label: "Owner", Options: owners},
		{Label: "Name", Placeholder: "my-project"},
		{Label: "Description", Placeholder: "optional"},
		{Label: "Visibility", Options: []string{"public", "private"}},
		{Label: "Git LFS", Checkbox: true, Placeholder: "Store large files with Git LFS", Hint: "can be changed later in Settings"},
	}, func(v map[string]string) (tea.Cmd, error) {
		r, err := ctx.F.CreateRepoWith(ctx.Ctx, ctx.User, v["Owner"], v["Name"], v["Description"],
			forge.RepoOptions{Private: v["Visibility"] == "private", LFS: v["Git LFS"] == "true"})
		if err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("created "+r.FullName()), push(NewRepoPage(ctx, r))), nil
	})
}

var intervalChoices = []string{"10m", "1h", "8h", "1d"}

func newMirrorForm(ctx *Ctx) Page {
	if ctx.User == nil {
		return NewConfirm(ctx, "You need an account to create repositories.", func() tea.Cmd { return nil })
	}
	owners := []string{ctx.User.Name}
	users, _ := ctx.F.Store.ListUsers(ctx.Ctx)
	for _, u := range users {
		if u.IsOrg && ctx.F.Store.CanCreateIn(ctx.Ctx, ctx.User, u) {
			owners = append(owners, u.Name)
		}
	}
	return NewForm(ctx, "New mirror of a remote repository", []*Field{
		{Label: "Remote URL", Placeholder: "https://github.com/owner/repo.git or git@github.com:owner/repo.git"},
		{Label: "Owner", Options: owners},
		{Label: "Name", Placeholder: "default: the remote's name"},
		{Label: "Username", Placeholder: "for private remotes (https)"},
		{Label: "Password or token", Secret: true, Placeholder: "for private remotes (https); stored encrypted"},
		{Label: "Sync every", Options: intervalChoices, Value: "8h"},
		{Label: "Visibility", Options: []string{"public", "private"}},
		{Label: "Pipelines", Checkbox: true, Placeholder: "Run pipelines for mirrored commits", Hint: "off: the original's CI is enough"},
	}, func(v map[string]string) (tea.Cmd, error) {
		iv, _ := forge.ParseInterval(v["Sync every"])
		r, err := ctx.F.CreatePullMirror(ctx.Ctx, ctx.User, v["Owner"], v["Name"], "", v["Visibility"] == "private", forge.MirrorOptions{
			URL: v["Remote URL"], Username: v["Username"], Password: v["Password or token"], Interval: iv, RunCI: v["Pipelines"] == "true"})
		if err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("mirroring into "+r.FullName()+"…"), push(NewRepoPage(ctx, r))), nil
	})
}

// ---------------------------------------------------------------- account

type accountItem struct {
	kind   string // key | gpg | token | secret
	id     int64
	name   string
	access string
}

var keyAccessChoices = []string{store.KeyAccessFull, store.KeyAccessGitRead, store.KeyAccessGit}

const keyAccessHint = "full: TUI/CLI/git · git-read: pull/clone only · git: pull & push only (no TUI/CLI)"

func accountTab(ctx *Ctx) *Tab {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Account", List: NewList(st, Column{Title: "TYPE", Width: 8}, Column{Title: "NAME", Flex: 1}, Column{Title: "DETAIL", Flex: 2}, Column{Title: "CREATED", Width: 10, Right: true})}
	t.Header = func() string {
		u := ctx.User
		email := orDash(u.Email)
		if u.EmailNotifications {
			email += " " + st.StatusOK.Render("(notifications on)")
		}
		return fmt.Sprintf(" %s %s  %s %s  %s %s\n", st.Subtle.Render("user"), st.Bold.Render(u.Name),
			st.Subtle.Render("name"), orDash(u.FullName), st.Subtle.Render("email"), email)
	}
	t.Load = func() []Row {
		var rows []Row
		keys, _ := f.Store.SSHKeys(c, ctx.User.ID)
		for _, k := range keys {
			detail := st.Faint.Render(k.Fingerprint)
			if k.Access != "" && k.Access != store.KeyAccessFull {
				detail = st.StatusWait.Render(k.Access) + st.Faint.Render(" · "+k.Fingerprint)
			}
			rows = append(rows, Row{Cols: []string{st.Accent.Render("ssh key"), k.Title, detail, st.Faint.Render(ago(k.CreatedAt))},
				Data: accountItem{kind: "key", id: k.ID, name: k.Title, access: k.Access}})
		}
		gpgKeys, _ := f.GPGKeys(c, ctx.User.ID)
		for _, k := range gpgKeys {
			detail := strings.Join(k.Emails, ", ")
			if detail == "" {
				detail = k.PrimaryUID
			}
			if !k.ExpiresAt.IsZero() {
				if detail != "" {
					detail += " · "
				}
				detail += "exp " + k.ExpiresAt.Format("2006-01-02")
			}
			rows = append(rows, Row{Cols: []string{st.StatusOK.Render("gpg key"), k.KeyID, st.Faint.Render(SanitizeLine(detail)), st.Faint.Render(ago(k.CreatedAt))}, Data: accountItem{kind: "gpg", id: k.ID}})
		}
		toks, _ := f.Store.AccessTokens(c, ctx.User.ID)
		for _, tk := range toks {
			rows = append(rows, Row{Cols: tokenRowCols(st, tk), Data: accountItem{kind: "token", id: tk.ID}})
		}
		ss, _ := f.OwnerSecrets(c, ctx.User, ctx.User)
		for _, sc := range ss {
			rows = append(rows, Row{Cols: []string{st.StatusWait.Render("secret"), sc.Name, st.Faint.Render("•••••• " + protectedNote(sc) + "inherited by all your repositories"), st.Faint.Render(ago(sc.UpdatedAt))}, Data: accountItem{kind: "secret", name: sc.Name}})
		}
		vs, _ := f.OwnerVariables(c, ctx.User, ctx.User)
		for _, v := range vs {
			rows = append(rows, Row{Cols: []string{st.StatusWait.Render("variable"), v.Name, SanitizeLine(v.Value), st.Faint.Render(ago(v.UpdatedAt))}, Data: accountItem{kind: "variable", name: v.Name}})
		}
		return rows
	}
	t.Keys = []Key{{"a", "add ssh key"}, {"g", "add gpg key"}, {"t", "new API token"}, {"s", "CI secret"}, {"P", "protect secret"}, {"V", "CI variable"}, {"e", "edit profile"}, {"R", "rename"}, {"T", "theme"}, {"d", "delete"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "enter":
			if row == nil {
				return nil, false
			}
			it := row.Data.(accountItem)
			if it.kind == "variable" {
				return editOwnerVariable(ctx, ctx.User, it.name), true
			}
			if it.kind != "key" {
				return nil, false
			}
			cur := it.access
			if cur == "" {
				cur = store.KeyAccessFull
			}
			return push(NewForm(ctx, "SSH key access", []*Field{
				{Label: "Access", Options: keyAccessChoices, Value: cur, Hint: keyAccessHint},
			}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.SetKeyAccess(c, ctx.User, it.id, v["Access"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("key access: "+v["Access"])), nil
			})), true
		case "a":
			return push(NewForm(ctx, "Add SSH key", []*Field{
				{Label: "Public key", Placeholder: "ssh-ed25519 AAAA… comment"},
				{Label: "Access", Options: keyAccessChoices, Value: store.KeyAccessFull, Hint: keyAccessHint},
			}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.AddKeyWithAccess(c, ctx.User, ctx.User, v["Public key"], v["Access"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("key added")), nil
			})), true
		case "g":
			return push(NewForm(ctx, "Add GPG key", []*Field{{Label: "Public key", Multiline: true, Placeholder: "-----BEGIN PGP PUBLIC KEY BLOCK-----", Hint: "export with: gpg --armor --export <key-id>"}},
				func(v map[string]string) (tea.Cmd, error) {
					gk, err := f.AddGPGKey(c, ctx.User, ctx.User, v["Public key"])
					if err != nil {
						return nil, err
					}
					return tea.Sequence(pop, toast("GPG key "+gk.KeyID+" added")), nil
				})), true
		case "t":
			return push(newTokenForm(ctx)), true
		case "s":
			return push(secretForm(ctx, "Set CI secret for all your repositories", "", func(name, value string, protected *bool) error {
				return f.SetOwnerSecret(c, ctx.User, ctx.User, name, value, protected)
			})), true
		case "V":
			return push(ownerVariableForm(ctx, ctx.User, nil)), true
		case "P":
			if row == nil || row.Data.(accountItem).kind != "secret" {
				return toastErr(fmt.Errorf("select a secret first")), true
			}
			return toggleOwnerSecret(ctx, ctx.User, row.Data.(accountItem).name), true
		case "R":
			return push(renameForm(ctx, ctx.User, pop)), true
		case "e":
			u := ctx.User
			return push(NewForm(ctx, "Edit profile", []*Field{
				{Label: "Full name", Value: u.FullName},
				{Label: "Email", Value: u.Email, Hint: "used for merge commits, SSH signature verification and email notifications"},
				{Label: "Email notifications", Checkbox: true, Value: fmt.Sprint(u.EmailNotifications), Placeholder: "Send what is in my inbox by email, too", Hint: "requires an email address above"},
			}, func(v map[string]string) (tea.Cmd, error) {
				on := v["Email notifications"] == "true"
				if err := f.UpdateAccount(c, u, u, v["Full name"], v["Email"], &on); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("profile updated")), nil
			})), true
		case "d":
			if row == nil {
				return nil, true
			}
			it := row.Data.(accountItem)
			return push(NewConfirm(ctx, "Delete this "+it.kind+"?", func() tea.Cmd {
				return do(func() error {
					switch it.kind {
					case "key":
						return f.DeleteKey(c, ctx.User, it.id)
					case "gpg":
						return f.DeleteGPGKey(c, ctx.User, it.id)
					case "secret":
						return f.DeleteOwnerSecret(c, ctx.User, ctx.User, it.name)
					case "variable":
						return f.DeleteOwnerVariable(c, ctx.User, ctx.User, it.name)
					}
					return f.RevokeAccessToken(c, ctx.User, ctx.User, it.id)
				}, "deleted", refreshCmd)
			})), true
		}
		return nil, false
	}
	return t
}

// renameForm renames a user or organization; done closes the form (and
// anything showing the old name).
func renameForm(ctx *Ctx, u *store.User, done tea.Cmd) Page {
	what := "your account"
	if u.IsOrg {
		what = "organization " + u.Name
	} else if u.ID != ctx.User.ID {
		what = "user " + u.Name
	}
	return NewForm(ctx, "Rename "+what, []*Field{{Label: "New name", Value: u.Name,
		Hint: "clone URLs, git remotes and image names under " + u.Name + "/ change; old ones stop working"}},
		func(v map[string]string) (tea.Cmd, error) {
			old := u.Name
			if err := ctx.F.RenameUser(ctx.Ctx, ctx.User, u, v["New name"]); err != nil {
				return nil, err
			}
			if u.Name == old {
				return pop, nil
			}
			if u.ID == ctx.User.ID {
				ctx.User.Name = u.Name // renamed yourself from the Users tab
			}
			return tea.Sequence(done, toast("renamed "+old+" → "+u.Name), refreshCmd), nil
		})
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// ---------------------------------------------------------------- orgs

func orgsTab(ctx *Ctx) *Tab {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Orgs", List: NewList(st, Column{Title: "ORGANIZATION", Flex: 1}, Column{Title: "YOUR ROLE", Width: 10}, Column{Title: "MEMBERS", Width: 8, Right: true})}
	t.List.Empty = "You are not a member of any organization. Press n to create one."
	t.Load = func() []Row {
		users, _ := f.Store.ListUsers(c)
		var rows []Row
		for _, u := range users {
			if !u.IsOrg {
				continue
			}
			role, _ := f.Store.OrgRole(c, u.ID, ctx.User.ID)
			if role == "" && !ctx.User.IsAdmin {
				continue
			}
			ms, _ := f.Store.OrgMembers(c, u.ID)
			rows = append(rows, Row{Cols: []string{st.Bold.Render(u.Name), orDash(role), fmt.Sprint(len(ms))}, Data: u})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "members"}, {"n", "new org"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "n":
			return push(NewForm(ctx, "New organization", []*Field{{Label: "Name"}}, func(v map[string]string) (tea.Cmd, error) {
				if _, err := f.CreateOrg(c, ctx.User, v["Name"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("organization created")), nil
			})), true
		case "enter":
			if row != nil {
				return push(newOrgPage(ctx, row.Data.(*store.User))), true
			}
		}
		return nil, false
	}
	return t
}

func newOrgPage(ctx *Ctx, org *store.User) Page {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Members", List: NewList(st, Column{Title: "USER", Flex: 1}, Column{Title: "ROLE", Width: 10})}
	t.Load = func() []Row {
		if !f.CanViewOrg(c, ctx.User, org) { // not any more
			return nil
		}
		ms, _ := f.Store.OrgMembers(c, org.ID)
		var rows []Row
		for _, m := range ms {
			rows = append(rows, Row{Cols: []string{m.User.Name, m.Role}, Data: m})
		}
		return rows
	}
	t.Keys = []Key{{"a", "add/update member"}, {"d", "remove"}, {"R", "rename org"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if !f.CanManageOrg(c, ctx.User, org) && (k == "a" || k == "d" || k == "R") {
			return toastErr(fmt.Errorf("only org owners can manage the organization")), true
		}
		switch k {
		case "R":
			// the page title shows the old name: close it after renaming
			return push(renameForm(ctx, org, tea.Sequence(pop, pop))), true
		case "a":
			return push(NewForm(ctx, "Add member to "+org.Name, []*Field{{Label: "User"}, {Label: "Role", Options: []string{"member", "owner"}}},
				func(v map[string]string) (tea.Cmd, error) {
					if err := f.SetOrgMember(c, ctx.User, org, v["User"], v["Role"]); err != nil {
						return nil, err
					}
					return tea.Sequence(pop, toast("member saved")), nil
				})), true
		case "d":
			if row != nil {
				m := row.Data.(store.OrgMember)
				return push(NewConfirm(ctx, "Remove "+m.User.Name+" from "+org.Name+"?", func() tea.Cmd {
					return do(func() error { return f.RemoveOrgMember(c, ctx.User, org, m.User.ID) }, "removed", refreshCmd)
				})), true
			}
		}
		return nil, false
	}
	return NewTabPage(ctx, org.Name, []*Tab{t, ownerSecretsTab(ctx, org), ownerVariablesTab(ctx, org)})
}

// ownerSecretsTab manages secrets of an organization, inherited by all of its
// repositories.
func ownerSecretsTab(ctx *Ctx, owner *store.User) *Tab {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Secrets", List: NewList(st, Column{Title: "NAME", Flex: 1}, Column{Title: "VALUE", Flex: 1}, Column{Title: "UPDATED", Width: 10, Right: true})}
	t.Header = func() string {
		return " " + st.Subtle.Render("CI secrets available to every repository of "+owner.Name+" (a repository secret with the same name wins)")
	}
	t.Load = func() []Row {
		ss, err := f.OwnerSecrets(c, ctx.User, owner)
		if err != nil {
			t.List.Empty = "Only " + owner.Name + "'s owners can view and manage its secrets."
			return nil
		}
		t.List.Empty = "No secrets. Press s to add one."
		var rows []Row
		for _, sc := range ss {
			rows = append(rows, Row{Cols: []string{sc.Name, st.Faint.Render(strings.TrimSuffix("•••••• "+protectedNote(sc), " · ")), st.Faint.Render(ago(sc.UpdatedAt))}, Data: sc.Name})
		}
		return rows
	}
	t.Keys = []Key{{"s", "set secret"}, {"P", "protect"}, {"d", "remove"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "s":
			return push(secretForm(ctx, "Set "+owner.Name+" secret", "", func(name, value string, protected *bool) error {
				return f.SetOwnerSecret(c, ctx.User, owner, name, value, protected)
			})), true
		case "P":
			if row != nil {
				return toggleOwnerSecret(ctx, owner, row.Data.(string)), true
			}
		case "d":
			if row != nil {
				name := row.Data.(string)
				return push(NewConfirm(ctx, "Remove secret "+name+" from "+owner.Name+"?", func() tea.Cmd {
					return do(func() error { return f.DeleteOwnerSecret(c, ctx.User, owner, name) }, "removed", refreshCmd)
				})), true
			}
		}
		return nil, false
	}
	return t
}

func protectedNote(sc forge.SecretInfo) string {
	if sc.Protected {
		return "protected · "
	}
	return ""
}

// toggleSecret protects a secret, or stops protecting it.
func toggleSecret(list func() ([]forge.SecretInfo, error), name string, set func(on bool) error) tea.Cmd {
	ss, err := list()
	if err != nil {
		return toastErr(err)
	}
	on := !slices.ContainsFunc(ss, func(s forge.SecretInfo) bool { return s.Name == name && s.Owner == "" && s.Protected })
	msg := name + " is for runs on every branch and tag now"
	if on {
		msg = name + " is only for protected branches and tags now"
	}
	return do(func() error { return set(on) }, msg, refreshCmd)
}

func toggleOwnerSecret(ctx *Ctx, owner *store.User, name string) tea.Cmd {
	return toggleSecret(func() ([]forge.SecretInfo, error) { return ctx.F.OwnerSecrets(ctx.Ctx, ctx.User, owner) }, name,
		func(on bool) error { return ctx.F.ProtectOwnerSecret(ctx.Ctx, ctx.User, owner, name, on) })
}

// secretForm sets a secret; where says which runs get protected ones.
func secretForm(ctx *Ctx, title, where string, save func(name, value string, protected *bool) error) Page {
	if where == "" {
		where = "those that need an admin or an approval to change"
	}
	return NewForm(ctx, title, []*Field{
		{Label: "Name", Placeholder: "DEPLOY_TOKEN", Hint: "letters, digits, _ (upper-cased)"},
		{Label: "Value", Secret: true, Hint: "encrypted; only jobs that list it under secrets: receive it"},
		{Label: "Protected", Checkbox: true, Placeholder: "only for protected branches and tags", Hint: where + " (an existing secret stays protected)"},
	}, func(v map[string]string) (tea.Cmd, error) {
		var protected *bool
		if on := v["Protected"] == "true"; on {
			protected = &on
		}
		if err := save(v["Name"], v["Value"], protected); err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("secret saved")), nil
	})
}

// ---------------------------------------------------------------- admin

func runnerReposField(repos []string) *Field {
	return &Field{Label: "Repositories", Value: strings.Join(repos, ", "), Placeholder: "acme/api, acme/web",
		Hint: "* for all; empty: every one, but none for shell and Docker socket runners"}
}

func runnerProtectedField(on bool) *Field {
	return &Field{Label: "Protected", Checkbox: true, Value: fmt.Sprint(on), Placeholder: "only for protected branches and tags",
		Hint: "those that need an admin or an approval to change"}
}

func runnersTab(ctx *Ctx) *Tab {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Runners", List: NewList(st, Column{Title: "", Width: 1}, Column{Title: "RUNNER", Flex: 1}, Column{Title: "PLATFORM", Width: 16}, Column{Title: "LABELS", Flex: 1}, Column{Title: "REPOSITORIES", Flex: 1},
		Column{Title: "STATE", Width: 10}, Column{Title: "LAST SEEN", Width: 10, Right: true})}
	t.List.Empty = "No runners registered. Press n to create one, then run `frg runner` on a Docker host."
	t.Load = func() []Row {
		rs, _ := f.Store.Runners(c)
		var rows []Row
		for _, r := range rs {
			dot, state := st.StatusFail.Render("●"), st.Faint.Render("offline")
			if r.Online() {
				dot, state = st.StatusOK.Render("●"), st.StatusOK.Render("online")
			}
			if r.Draining {
				state = st.StatusRun.Render("draining")
			}
			if !r.Enabled {
				state = st.StatusRun.Render("disabled")
			}
			serves := f.RunnerRepos(r)
			if r.Protected {
				serves = "protected · " + serves
			}
			plat := r.Executor
			if r.OS != "" || r.Arch != "" {
				oa := strings.Trim(r.OS+"/"+r.Arch, "/")
				if plat != "" {
					plat += "/" + oa
				} else {
					plat = oa
				}
			}
			if r.ActiveJobs > 0 {
				plat = fmt.Sprintf("%s (%d)", orDash(plat), r.ActiveJobs)
			}
			rows = append(rows, Row{Cols: []string{dot, st.Bold.Render(r.Name), orDash(plat), strings.Join(r.Labels, ","), serves, state, st.Faint.Render(ago(r.LastSeen))}, Data: r})
		}
		return rows
	}
	t.Keys = []Key{{"n", "new runner"}, {"G", "reg token"}, {"L", "labels"}, {"a", "access"}, {"D", "drain"}, {"T", "rotate token"}, {"e", "enable/disable"}, {"d", "delete"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "n":
			return push(NewForm(ctx, "Register runner", []*Field{{Label: "Name", Placeholder: "builder-1"}, {Label: "Labels", Placeholder: "docker,linux,amd64", Hint: "comma separated"}, runnerReposField(nil), runnerProtectedField(false)},
				func(v map[string]string) (tea.Cmd, error) {
					labels, err := store.ParseLabels(v["Labels"])
					if err != nil {
						return nil, err
					}
					tok, err := f.CreateRunner(c, ctx.User, v["Name"], labels, forge.RunnerAccess{Repos: forge.SplitRepos(v["Repositories"]), Protected: v["Protected"] == "true"})
					if err != nil {
						return nil, err
					}
					body := st.Title.Render("Runner registered") + "\n\nStart it on any host:\n\n  " +
						st.Accent.Render(fmt.Sprintf("frg runner --server %s --token %s", f.Cfg.HTTP.PublicURL, tok)) +
						"\n\n" + st.Subtle.Render("The token is shown only once.")
					return replace(NewTextPage(ctx, "Runner token", body)), nil
				})), true
		case "G":
			return push(NewForm(ctx, "Create registration token", []*Field{{Label: "Labels", Placeholder: "linux,arm64", Hint: "optional extra labels"}, runnerProtectedField(false)},
				func(v map[string]string) (tea.Cmd, error) {
					labels, err := store.ParseLabels(v["Labels"])
					if err != nil {
						return nil, err
					}
					tok, _, err := f.CreateRunnerRegToken(c, ctx.User, store.RunnerScopeInstance, nil, nil, labels, v["Protected"] == "true", 0)
					if err != nil {
						return nil, err
					}
					body := st.Title.Render("Registration token created (valid 1 hour)") + "\n\nRun on the target runner host:\n\n  " +
						st.Accent.Render(fmt.Sprintf("frg register-runner --server %s --registration-token %s --name runner-1 --token-file /etc/frg/runner.token", f.Cfg.HTTP.PublicURL, tok)) +
						"\n\n" + st.Subtle.Render("The token is single-use and shown only once.")
					return replace(NewTextPage(ctx, "Registration token", body)), nil
				})), true
		case "L":
			if row != nil {
				r := row.Data.(*store.Runner)
				from := "-"
				if len(r.Reported) > 0 {
					from = strings.Join(r.Reported, ",")
				}
				return push(NewForm(ctx, "Labels of "+r.Name, []*Field{{Label: "Labels", Value: strings.Join(r.Extra, ","), Placeholder: "gpu,big",
					Hint: "comma separated, added to the runner's own: " + from}},
					func(v map[string]string) (tea.Cmd, error) {
						labels, err := store.ParseLabels(v["Labels"])
						if err != nil {
							return nil, err
						}
						if err := f.SetRunnerLabels(c, ctx.User, r.ID, labels); err != nil {
							return nil, err
						}
						return tea.Sequence(pop, toast("labels saved")), nil
					})), true
			}
		case "a":
			if row != nil {
				r := row.Data.(*store.Runner)
				return push(NewForm(ctx, "Access of "+r.Name, []*Field{runnerReposField(r.Repos), runnerProtectedField(r.Protected)},
					func(v map[string]string) (tea.Cmd, error) {
						a := forge.RunnerAccess{Repos: forge.SplitRepos(v["Repositories"]), Protected: v["Protected"] == "true"}
						if err := f.SetRunnerAccess(c, ctx.User, r.ID, a); err != nil {
							return nil, err
						}
						return tea.Sequence(pop, toast("access saved")), nil
					})), true
			}
		case "D":
			if row != nil {
				r := row.Data.(*store.Runner)
				msg := "draining"
				if r.Draining {
					msg = "resumed"
				}
				return do(func() error { return f.SetRunnerDraining(c, ctx.User, r.ID, !r.Draining) }, msg, refreshCmd), true
			}
		case "T":
			if row != nil {
				r := row.Data.(*store.Runner)
				return push(NewConfirm(ctx, "Rotate token for "+r.Name+"?", func() tea.Cmd {
					tok, err := f.RotateRunnerToken(c, ctx.User, r.ID)
					if err != nil {
						return toast(err.Error())
					}
					body := st.Title.Render("Token rotated for "+r.Name) + "\n\nThe old token has been revoked. Restart with:\n\n  " +
						st.Accent.Render(fmt.Sprintf("frg runner --server %s --token %s", f.Cfg.HTTP.PublicURL, tok)) +
						"\n\n" + st.Subtle.Render("The token is shown only once.")
					return replace(NewTextPage(ctx, "Rotated runner token", body))
				})), true
			}
		case "e":
			if row != nil {
				r := row.Data.(*store.Runner)
				return do(func() error { return f.SetRunnerEnabled(c, ctx.User, r.ID, !r.Enabled) }, "updated", refreshCmd), true
			}
		case "d":
			if row != nil {
				r := row.Data.(*store.Runner)
				return push(NewConfirm(ctx, "Delete runner "+r.Name+"?", func() tea.Cmd {
					return do(func() error { return f.DeleteRunner(c, ctx.User, r.ID) }, "runner deleted", refreshCmd)
				})), true
			}
		}
		return nil, false
	}
	return t
}

func usersTab(ctx *Ctx) *Tab {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Users", List: NewList(st, Column{Title: "NAME", Flex: 1}, Column{Title: "TYPE", Width: 6}, Column{Title: "ROLE", Width: 6}, Column{Title: "KEYS", Width: 5, Right: true}, Column{Title: "CREATED", Width: 10, Right: true})}
	t.Load = func() []Row {
		us, _ := f.Store.ListUsers(c)
		var rows []Row
		for _, u := range us {
			typ, role := "user", ""
			if u.IsOrg {
				typ = "org"
			}
			if u.IsAdmin {
				role = st.Label.Render("admin")
			}
			keys, _ := f.Store.SSHKeys(c, u.ID)
			rows = append(rows, Row{Cols: []string{st.Bold.Render(u.Name), typ, role, fmt.Sprint(len(keys)), st.Faint.Render(ago(u.CreatedAt))}, Data: u})
		}
		return rows
	}
	t.Keys = []Key{{"n", "new user"}, {"k", "add key"}, {"a", "toggle admin"}, {"R", "rename"}, {"d", "delete"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "n":
			return push(NewForm(ctx, "New user", []*Field{
				{Label: "Name"},
				{Label: "SSH public key", Placeholder: "ssh-ed25519 AAAA…"},
				{Label: "Key access", Options: keyAccessChoices, Value: store.KeyAccessFull, Hint: keyAccessHint},
				{Label: "Role", Options: []string{"user", "admin"}},
			}, func(v map[string]string) (tea.Cmd, error) {
				if _, err := f.AdminCreateUserWithAccess(c, ctx.User, v["Name"], v["SSH public key"], v["Key access"], v["Role"] == "admin"); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("user created")), nil
			})), true
		}
		if row == nil {
			return nil, false
		}
		u := row.Data.(*store.User)
		switch k {
		case "R":
			return push(renameForm(ctx, u, pop)), true
		case "k":
			return push(NewForm(ctx, "Add key for "+u.Name, []*Field{
				{Label: "SSH public key"},
				{Label: "Access", Options: keyAccessChoices, Value: store.KeyAccessFull, Hint: keyAccessHint},
			}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.AddKeyWithAccess(c, ctx.User, u, v["SSH public key"], v["Access"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("key added")), nil
			})), true
		case "a":
			return do(func() error { return f.SetAdmin(c, ctx.User, u, !u.IsAdmin) }, "updated", refreshCmd), true
		case "d":
			if u.ID == ctx.User.ID {
				return toastErr(fmt.Errorf("you cannot delete yourself")), true
			}
			return push(NewConfirm(ctx, "Delete "+u.Name+" and all their repositories?", func() tea.Cmd {
				return do(func() error { return f.DeleteUser(c, ctx.User, u) }, "deleted", refreshCmd)
			})), true
		}
		return nil, false
	}
	return t
}
