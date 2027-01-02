package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cooperspencer/frg/internal/store"
)

// Stand for the actor, and for nobody, where a name of an assignee is expected.
// Names of users can't start with @.
const (
	AssigneeMe   = "@me"
	AssigneeNone = "@none"
)

const maxFilterLabels = 10

// NewIssue is an issue to open.
type NewIssue struct {
	Title, Body string
	// Assignees takes write access. With a template, nil means those that it
	// names, and an empty list nobody, if actor may decide that.
	Assignees []string
	// Template is the ID or name of an issue template, which sets the labels.
	Template string
	// TemplateBody: if Body is empty, the template's text is the description.
	TemplateBody bool
}

// MayAssign: people with write access decide who is responsible.
func (f *Forge) MayAssign(ctx context.Context, actor *store.User, r *store.Repo) bool {
	return actor.CanWriteScope(store.ScopeIssues) && actor.Grant.Covers(r.Owner, r.Name) && f.AccessLevel(ctx, actor, r) >= store.AccessWrite
}

// Assign changes who is responsible for an issue or pull request, and tells
// those people. That takes write access, but everyone can remove themselves.
// People with write access to the repository can be assigned, and who takes
// part in the conversation. It returns whether something changed.
func (f *Forge) Assign(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, add, remove []string) (bool, error) {
	if !actor.CanWriteScope(store.ScopeIssues) || !actor.Grant.Covers(r.Owner, r.Name) || f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return false, ErrForbidden
	}
	if i == nil || i.RepoID != r.ID {
		return false, store.ErrNotFound
	}
	if len(add)+len(remove) == 0 {
		return false, errors.New("name somebody to assign")
	}
	onlySelf := len(add) == 0 && !slices.ContainsFunc(remove, func(n string) bool { return n != AssigneeMe && !strings.EqualFold(n, actor.Name) })
	if !onlySelf && !f.MayAssign(ctx, actor, r) {
		return false, ErrForbidden
	}
	in, err := f.assignable(ctx, actor, r, i, add)
	if err != nil {
		return false, err
	}
	var out []*store.User
	for _, name := range remove {
		u := actor
		if name != AssigneeMe {
			if u, err = f.Store.UserByName(ctx, name); err != nil {
				return false, fmt.Errorf("%s: %w", name, err)
			}
		}
		if slices.ContainsFunc(in, func(x *store.User) bool { return x.ID == u.ID }) {
			return false, fmt.Errorf("%s can't be both assigned and removed", u.Name)
		}
		out = append(out, u)
	}
	return f.assign(ctx, actor, r, i, in, out)
}

// assignable looks up people who can be assigned to i (nil: a new issue of
// actor).
func (f *Forge) assignable(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, names []string) ([]*store.User, error) {
	if len(names) > store.MaxAssignees {
		return nil, fmt.Errorf("at most %d people can be assigned", store.MaxAssignees)
	}
	var out []*store.User
	for _, name := range names {
		if name == AssigneeMe {
			name = actor.Name
		}
		u, err := f.Store.UserByName(ctx, name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		ok := err == nil && !u.IsOrg
		if ok {
			acc := f.Store.AccessLevel(ctx, u, r)
			if ok = acc >= store.AccessWrite; !ok && acc >= store.AccessRead && i != nil {
				if ok, err = f.Store.TakesPart(ctx, u.ID, i.ID); err != nil {
					return nil, err
				}
			}
		}
		if !ok {
			return nil, fmt.Errorf("%s can't be assigned: there is no such user who has write access to %s or takes part in this", name, r.FullName())
		}
		out = append(out, u)
	}
	return out, nil
}

func (f *Forge) assign(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue, add, remove []*store.User) (bool, error) {
	what := "issue"
	if i.IsPR {
		what = "PR"
	}
	added, removed, err := f.Store.Assign(ctx, i, actor.ID, add, remove, func(added, removed []string) string {
		var did []string
		if len(added) > 0 {
			did = append(did, "assigned "+strings.Join(added, ", ")+" to")
		}
		if len(removed) > 0 {
			did = append(did, "unassigned "+strings.Join(removed, ", ")+" from")
		}
		return fmt.Sprintf("%s %s %s #%d: %s", actor.Name, strings.Join(did, " and "), what, i.Number, i.Title)
	})
	if err != nil || len(added)+len(removed) == 0 {
		return false, err
	}
	if cur, err := f.Store.IssueByID(ctx, i.ID); err == nil {
		i.Assignees = cur.Assignees
		if len(added) > 0 {
			f.issueWebhook(ctx, r, cur, "assigned", actor.Name)
		}
		if len(removed) > 0 {
			f.issueWebhook(ctx, r, cur, "unassigned", actor.Name)
		}
	}
	f.Broker.Publish(fmt.Sprintf("issue:%d", i.ID))
	return true, nil
}

// SuggestedAssignees names people to assign to i (nil: a new issue), for those
// who may: who has write access, and the author.
func (f *Forge) SuggestedAssignees(ctx context.Context, actor *store.User, r *store.Repo, i *store.Issue) ([]string, error) {
	if !f.MayAssign(ctx, actor, r) {
		return nil, nil
	}
	names, err := f.Store.SuggestedReviewers(ctx, r, 0, 200)
	if err != nil || i == nil {
		return names, err
	}
	if i.AuthorID != 0 && !slices.Contains(names, i.Author) {
		names = append(names, i.Author)
	}
	return slices.DeleteFunc(names, func(n string) bool { return slices.Contains(i.Assignees, n) }), nil
}

// ChangedNames compares a list of names that somebody edited with what it was.
func ChangedNames(was, is []string) (added, removed []string) {
	missing := func(from, in []string) (out []string) {
		for _, n := range from {
			if !slices.ContainsFunc(in, func(x string) bool { return strings.EqualFold(x, n) }) {
				out = append(out, n)
			}
		}
		return out
	}
	return missing(is, was), missing(was, is)
}

// FilterIssues makes a list show only what has all the labels, and is assigned
// to somebody: a name, AssigneeMe or AssigneeNone. Empty means any.
func FilterIssues(actor *store.User, filter *store.IssueFilter, labels []string, assignee string) error {
	filter.Labels = nil
	for _, l := range strings.Split(strings.Join(labels, ","), ",") {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(filter.Labels, l) {
			filter.Labels = append(filter.Labels, l)
		}
	}
	if len(filter.Labels) > maxFilterLabels {
		return fmt.Errorf("at most %d labels", maxFilterLabels)
	}
	filter.Assignee, filter.Unassigned = strings.TrimSpace(assignee), false
	switch filter.Assignee {
	case AssigneeMe:
		if actor == nil {
			return errors.New("sign in to see what is assigned to you")
		}
		filter.Assignee = actor.Name
	case AssigneeNone:
		filter.Assignee, filter.Unassigned = "", true
	}
	return nil
}
