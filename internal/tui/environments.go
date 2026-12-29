package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envForm(ctx *Ctx, r *store.Repo, existing *store.Environment) Page {
	title := "New deployment environment"
	var e store.Environment
	if existing != nil {
		e = *existing
		title = "Environment " + e.Name
	}
	waitVal := ""
	if e.WaitSeconds > 0 {
		waitVal = fmt.Sprintf("%ds", e.WaitSeconds)
	}
	reqApp := "1"
	if e.RequiredApprovals > 0 {
		reqApp = fmt.Sprint(e.RequiredApprovals)
	}
	fields := []*Field{
		{Label: "Name", Value: e.Name, Placeholder: "production", Hint: "1-100 characters (e.g. production or review/pr-1)"},
		{Label: "URL", Value: e.URL, Placeholder: "https://app.example.com"},
		{Label: "Allowed refs", Value: strings.Join(e.Refs, ", "), Placeholder: "refs/heads/main, refs/tags/v*", Hint: "comma separated; empty allows any branch or tag"},
		{Label: "Required approvers", Value: strings.Join(e.Approvers, ", "), Placeholder: "alice, bob", Hint: "usernames with write access; empty = no manual approval"},
		{Label: "Approvals needed", Value: reqApp, Placeholder: "1", Hint: "number of distinct approvers required"},
		{Label: "Wait timer", Value: waitVal, Placeholder: "0", Hint: "seconds or duration like 30s, 5m"},
		{Label: "Protected refs only", Checkbox: true, Value: fmt.Sprint(e.ProtectedOnly), Placeholder: "Require branch or tag protection rules"},
		{Label: "Allow self-approval", Checkbox: true, Value: fmt.Sprint(e.AllowSelfApprove), Placeholder: "Allow the pusher or triggerer to approve their own deployment"},
		{Label: "Lock deployments", Checkbox: true, Value: fmt.Sprint(e.Locked), Placeholder: "Freeze new deployments to this environment"},
	}
	return NewForm(ctx, title, fields, func(v map[string]string) (tea.Cmd, error) {
		wait, err := forge.ParseEnvironmentWait(v["Wait timer"])
		if err != nil {
			return nil, err
		}
		nApp := 1
		if s := strings.TrimSpace(v["Approvals needed"]); s != "" {
			if nApp, err = strconv.Atoi(s); err != nil {
				return nil, fmt.Errorf("approvals needed must be a number")
			}
		}
		saved, err := ctx.F.SetEnvironment(ctx.Ctx, ctx.User, r, store.Environment{
			Name:              v["Name"],
			URL:               v["URL"],
			Refs:              splitCSV(v["Allowed refs"]),
			Approvers:         splitCSV(v["Required approvers"]),
			RequiredApprovals: nApp,
			WaitSeconds:       wait,
			ProtectedOnly:     v["Protected refs only"] == "true",
			AllowSelfApprove:  v["Allow self-approval"] == "true",
			Locked:            v["Lock deployments"] == "true",
		})
		if err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("saved environment "+saved.Name), refreshCmd), nil
	})
}

func deploymentsTab(ctx *Ctx, r *store.Repo, envName string) *Tab {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Deployments", List: NewList(st,
		Column{Title: "", Width: 1},
		Column{Title: "ID", Width: 6},
		Column{Title: "ENV", Width: 14},
		Column{Title: "RUN", Width: 6},
		Column{Title: "SHA", Width: 8},
		Column{Title: "REF", Flex: 1},
		Column{Title: "ACTOR", Width: 12},
		Column{Title: "APPROVER", Width: 14},
		Column{Title: "CREATED", Width: 10, Right: true})}
	t.List.Empty = "No deployments yet."
	t.Load = func() []Row {
		ds, _ := f.Deployments(c, ctx.User, r, envName, 100, 0)
		var rows []Row
		for _, d := range ds {
			dep := d
			approver := dep.Approver
			if approver == "" && dep.RejectedBy != "" {
				approver = "✗ " + dep.RejectedBy
			}
			rows = append(rows, Row{
				Cols: []string{
					st.StatusIcon(dep.Status),
					fmt.Sprintf("#%d", dep.ID),
					st.Bold.Render(SanitizeLine(dep.Environment)),
					fmt.Sprintf("#%d", dep.RunNumber),
					st.Faint.Render(shortSHA(dep.SHA)),
					st.Accent.Render(SanitizeLine(trimRef(dep.Ref))),
					SanitizeLine(dep.Actor),
					SanitizeLine(approver),
					st.Faint.Render(ago(dep.CreatedAt)),
				},
				Filter: fmt.Sprintf("#%d %s %s %s %s %s", dep.ID, dep.Environment, dep.Status, dep.Ref, dep.SHA, dep.Actor),
				Data:   dep,
			})
		}
		return rows
	}
	t.Keys = []Key{{"enter", "view run"}, {"b", "rollback"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if row == nil {
			return nil, false
		}
		dep := row.Data.(store.Deployment)
		switch k {
		case "enter":
			if run, err := f.Store.RunByID(c, dep.RunID); err == nil {
				return push(NewRunPage(ctx, r, run)), true
			}
			return toastErr(store.ErrNotFound), true
		case "b":
			if dep.Status != store.StatusSuccess {
				return toastErr(fmt.Errorf("only a successful deployment can be rolled back to")), true
			}
			q := fmt.Sprintf("Roll back %s to deployment #%d (%s)?", SanitizeLine(dep.Environment), dep.ID, shortSHA(dep.SHA))
			return push(NewConfirm(ctx, q, func() tea.Cmd {
				return do(func() error {
					_, err := f.RollbackDeployment(c, ctx.User, r, dep.Environment, dep.ID)
					return err
				}, fmt.Sprintf("rollback of %s started", SanitizeLine(dep.Environment)), refreshCmd)
			})), true
		}
		return nil, false
	}
	return t
}

func deploymentsPage(ctx *Ctx, r *store.Repo, envName string) Page {
	title := "deployments"
	if envName != "" {
		title = "deployments · " + envName
	}
	return NewTabPage(ctx, title, []*Tab{deploymentsTab(ctx, r, envName)})
}

func environmentPage(ctx *Ctx, r *store.Repo, envName string) Page {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	dt := deploymentsTab(ctx, r, envName)
	dt.Header = func() string {
		e, err := f.Environment(c, ctx.User, r, envName)
		if err != nil {
			return st.Error.Render(err.Error())
		}
		refs := strings.Join(e.Refs, ", ")
		if refs == "" {
			refs = "any branch or tag"
		}
		approvers := strings.Join(e.Approvers, ", ")
		if approvers == "" {
			approvers = "none"
		}
		return fmt.Sprintf(" %s %s   %s %s   %s %ds",
			st.Subtle.Render("refs"), st.Bold.Render(refs),
			st.Subtle.Render("approvers"), st.Bold.Render(approvers),
			st.Subtle.Render("wait"), e.WaitSeconds)
	}
	dt.Keys = append(dt.Keys, Key{"e", "edit env"}, Key{"X", "stop env"})
	origHandle := dt.Handle
	dt.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "e":
			e, err := f.Environment(c, ctx.User, r, envName)
			if err != nil {
				return toastErr(err), true
			}
			return push(envForm(ctx, r, &e)), true
		case "X":
			return push(NewConfirm(ctx, "Stop environment "+envName+"?", func() tea.Cmd {
				return do(func() error {
					_, err := f.StopEnvironment(c, ctx.User, r, envName, "manual stop")
					return err
				}, "stopped "+envName, refreshCmd)
			})), true
		}
		return origHandle(k, row)
	}

	varTab := &Tab{Name: "Variables", List: NewList(st, Column{Title: "NAME", Width: 24}, Column{Title: "VALUE", Flex: 1}, Column{Title: "UPDATED", Width: 14, Right: true})}
	varTab.List.Empty = "No environment variables. Press v to add one."
	varTab.Load = func() []Row {
		vs, _ := f.EnvironmentVariables(c, ctx.User, r, envName)
		var rows []Row
		for _, v := range vs {
			rows = append(rows, Row{Cols: []string{st.Bold.Render(v.Name), SanitizeLine(v.Value), st.Faint.Render(ago(v.UpdatedAt))}, Filter: v.Name + " " + v.Value, Data: v.Name})
		}
		return rows
	}
	varTab.Keys = []Key{{"v", "set variable"}, {"d", "remove variable"}}
	varTab.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "v":
			return push(NewForm(ctx, "Set variable for "+envName, []*Field{
				{Label: "Name", Placeholder: "KUBE_NAMESPACE"},
				{Label: "Value", Placeholder: "app-prod"},
			}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.SetEnvironmentVariable(c, ctx.User, r, envName, v["Name"], v["Value"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("variable saved"), refreshCmd), nil
			})), true
		case "d":
			if row == nil {
				return nil, true
			}
			name := row.Data.(string)
			return push(NewConfirm(ctx, "Remove variable "+name+" from "+envName+"?", func() tea.Cmd {
				return do(func() error { return f.DeleteEnvironmentVariable(c, ctx.User, r, envName, name) }, "removed "+name, refreshCmd)
			})), true
		}
		return nil, false
	}

	auditTab := &Tab{Name: "Audit", List: NewList(st, Column{Title: "ACTION", Width: 16}, Column{Title: "ACTOR", Width: 14}, Column{Title: "DETAIL", Flex: 1}, Column{Title: "WHEN", Width: 12, Right: true})}
	auditTab.List.Empty = "No audit records yet."
	auditTab.Load = func() []Row {
		as, _ := f.DeploymentAudit(c, ctx.User, r, envName, 50)
		var rows []Row
		for _, a := range as {
			rows = append(rows, Row{Cols: []string{st.Label.Render(a.Action), SanitizeLine(a.Actor), SanitizeLine(a.Detail), st.Faint.Render(ago(a.CreatedAt))}, Filter: a.Action + " " + a.Actor + " " + a.Detail})
		}
		return rows
	}

	secTab := &Tab{Name: "Secrets", List: NewList(st, Column{Title: "NAME", Flex: 1}, Column{Title: "UPDATED", Width: 16, Right: true})}
	secTab.List.Empty = "No environment secrets. Press s to add one."
	secTab.Load = func() []Row {
		ss, _ := f.EnvironmentSecrets(c, ctx.User, r, envName)
		var rows []Row
		for _, s := range ss {
			rows = append(rows, Row{Cols: []string{st.Bold.Render(s.Name), st.Faint.Render(ago(s.UpdatedAt))}, Filter: s.Name, Data: s.Name})
		}
		return rows
	}
	secTab.Keys = []Key{{"s", "set secret"}, {"d", "remove secret"}}
	secTab.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		switch k {
		case "s":
			return push(NewForm(ctx, "Set secret for "+envName, []*Field{
				{Label: "Name", Placeholder: "PROD_TOKEN"},
				{Label: "Value", Secret: true},
			}, func(v map[string]string) (tea.Cmd, error) {
				if err := f.SetEnvironmentSecret(c, ctx.User, r, envName, v["Name"], v["Value"]); err != nil {
					return nil, err
				}
				return tea.Sequence(pop, toast("secret saved"), refreshCmd), nil
			})), true
		case "d":
			if row == nil {
				return nil, true
			}
			name := row.Data.(string)
			return push(NewConfirm(ctx, "Remove secret "+name+" from "+envName+"?", func() tea.Cmd {
				return do(func() error { return f.DeleteEnvironmentSecret(c, ctx.User, r, envName, name) }, "removed "+name, refreshCmd)
			})), true
		}
		return nil, false
	}
	return NewTabPage(ctx, "environment "+envName, []*Tab{dt, varTab, secTab, auditTab})
}
