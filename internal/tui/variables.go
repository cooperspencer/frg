package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// variableForm sets a CI variable of a repository or owner; old is the one to
// change, nil for a new one.
func variableForm(ctx *Ctx, of string, old *forge.VariableInfo, save func(name, value string) error) Page {
	title, value := "Set CI variable of "+of, &Field{Label: "Value", Placeholder: "app.example.com",
		Hint: "every job gets it, and it isn't hidden: use a secret for passwords and tokens"}
	fields := []*Field{{Label: "Name", Placeholder: "DEPLOY_HOST", Hint: "letters, digits, _ (upper-cased)"}, value}
	if old != nil {
		title, fields = old.Name+" of "+of, fields[1:]
		value.Value, value.Multiline = old.Value, strings.Contains(old.Value, "\n")
	}
	return NewForm(ctx, title, fields, func(v map[string]string) (tea.Cmd, error) {
		name := v["Name"]
		if old != nil {
			name = old.Name
		}
		if err := save(name, v["Value"]); err != nil {
			return nil, err
		}
		return tea.Sequence(pop, toast("variable saved"), refreshCmd), nil
	})
}

// editVariable opens the one called name.
func editVariable(ctx *Ctx, of string, vs []forge.VariableInfo, name string, save func(name, value string) error) tea.Cmd {
	i := slices.IndexFunc(vs, func(v forge.VariableInfo) bool { return v.Owner == "" && v.Name == name })
	if i < 0 {
		return toastErr(fmt.Errorf("%s is gone", name))
	}
	return push(variableForm(ctx, of, &vs[i], save))
}

func ownerVariableForm(ctx *Ctx, owner *store.User, old *forge.VariableInfo) Page {
	return variableForm(ctx, "all repositories of "+owner.Name, old, func(name, value string) error {
		return ctx.F.SetOwnerVariable(ctx.Ctx, ctx.User, owner, name, value)
	})
}

func editOwnerVariable(ctx *Ctx, owner *store.User, name string) tea.Cmd {
	vs, err := ctx.F.OwnerVariables(ctx.Ctx, ctx.User, owner)
	if err != nil {
		return toastErr(err)
	}
	return editVariable(ctx, "all repositories of "+owner.Name, vs, name, func(name, value string) error {
		return ctx.F.SetOwnerVariable(ctx.Ctx, ctx.User, owner, name, value)
	})
}

// ownerVariablesTab manages variables of an organization, inherited by all of
// its repositories.
func ownerVariablesTab(ctx *Ctx, owner *store.User) *Tab {
	st, f, c := ctx.St, ctx.F, ctx.Ctx
	t := &Tab{Name: "Variables", List: NewList(st, Column{Title: "NAME", Flex: 1}, Column{Title: "VALUE", Flex: 2}, Column{Title: "UPDATED", Width: 10, Right: true})}
	t.Header = func() string {
		return " " + st.Subtle.Render("CI variables for every repository of "+owner.Name+" (a repository variable with the same name wins)")
	}
	t.Load = func() []Row {
		vs, err := f.OwnerVariables(c, ctx.User, owner)
		if err != nil {
			t.List.Empty = "Only " + owner.Name + "'s owners can view and manage its variables."
			return nil
		}
		t.List.Empty = "No variables. Press V to add one."
		var rows []Row
		for _, v := range vs {
			rows = append(rows, Row{Cols: []string{v.Name, SanitizeLine(v.Value), st.Faint.Render(ago(v.UpdatedAt))}, Filter: v.Name + " " + v.Value, Data: v.Name})
		}
		return rows
	}
	t.Keys = []Key{{"V", "set variable"}, {"enter", "edit"}, {"d", "remove"}}
	t.Handle = func(k string, row *Row) (tea.Cmd, bool) {
		if k == "V" {
			return push(ownerVariableForm(ctx, owner, nil)), true
		}
		if row == nil {
			return nil, false
		}
		name := row.Data.(string)
		switch k {
		case "enter":
			return editOwnerVariable(ctx, owner, name), true
		case "d":
			return push(NewConfirm(ctx, "Remove variable "+name+" from "+owner.Name+"?", func() tea.Cmd {
				return do(func() error { return f.DeleteOwnerVariable(c, ctx.User, owner, name) }, "removed", refreshCmd)
			})), true
		}
		return nil, false
	}
	return t
}
