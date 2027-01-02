package forge

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/store"
)

// IssueTemplateDir has a repository's issue templates: Markdown files on the
// default branch.
const IssueTemplateDir = ".frg/issue_templates"

// issueTemplateDirs: the first one with templates counts, so that repositories
// that come from elsewhere keep theirs.
var issueTemplateDirs = []string{IssueTemplateDir, ".gitea/ISSUE_TEMPLATE", ".github/ISSUE_TEMPLATE", ".gitlab/issue_templates"}

const maxIssueTemplates = 30

// IssueTemplate is what a new issue can start from.
type IssueTemplate struct {
	ID        string // the file name without .md
	Path      string
	Name      string
	About     string
	Title     string
	Body      string
	Labels    []string
	Assignees []string
	Problem   string // why it can't be used
}

// issueTemplateHead is the front matter of a template. Other keys are left for
// the forges that know them.
type issueTemplateHead struct {
	Name        string   `yaml:"name"`
	About       string   `yaml:"about"`
	Description string   `yaml:"description"` // another name for about
	Title       string   `yaml:"title"`
	Labels      nameList `yaml:"labels"`
	Assignees   nameList `yaml:"assignees"`
}

// nameList is a list, or a text with commas.
type nameList []string

func (l *nameList) UnmarshalYAML(n *yaml.Node) error {
	var list []string
	if n.Kind == yaml.ScalarNode {
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		list = []string{s}
	} else if err := n.Decode(&list); err != nil {
		return err
	}
	*l = nil
	for _, s := range strings.Split(strings.Join(list, ","), ",") {
		if s = oneLine(s); s != "" && !slices.Contains(*l, s) {
			*l = append(*l, s)
		}
	}
	return nil
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// IssueTemplates lists the repository's issue templates by name. Whoever can
// read the repository can use them.
func (f *Forge) IssueTemplates(ctx context.Context, actor *store.User, r *store.Repo) ([]*IssueTemplate, error) {
	if f.AccessLevel(ctx, actor, r) < store.AccessRead {
		return nil, f.refused(ctx, actor, r)
	}
	g := f.Git(r)
	rev := "refs/heads/" + r.DefaultBranch
	files, err := g.TreeOfDirs(ctx, rev, issueTemplateDirs...)
	if err != nil {
		if _, rerr := g.ResolveRef(ctx, rev); errors.Is(rerr, gitx.ErrNotFound) {
			return nil, nil // nothing was pushed yet
		}
		return nil, err
	}
	var out []*IssueTemplate
	var shas []string
	for _, dir := range issueTemplateDirs {
		for _, e := range files {
			ext := path.Ext(e.Name)
			if path.Dir(e.Name) != dir || e.Type != "blob" || e.Mode == "120000" || !strings.EqualFold(ext, ".md") || len(out) == maxIssueTemplates {
				continue
			}
			out = append(out, &IssueTemplate{ID: strings.TrimSuffix(path.Base(e.Name), ext), Path: e.Name})
			shas = append(shas, e.SHA)
		}
		if len(out) > 0 {
			break
		}
	}
	_, texts, err := g.Objects(ctx, shas, maxTextBytes, maxIssueTemplates*maxTextBytes)
	if err != nil {
		return nil, err
	}
	for i, t := range out {
		if text, ok := texts[shas[i]]; ok {
			t.parse(string(text))
		} else {
			t.Problem = fmt.Sprintf("it is larger than %d KiB", maxTextBytes>>10)
		}
		if t.Name == "" {
			t.Name = t.ID
		}
	}
	slices.SortStableFunc(out, func(a, b *IssueTemplate) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out, nil
}

func (t *IssueTemplate) parse(text string) {
	text = strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n")
	t.Body = text
	head, body, ok := strings.Cut("\n"+strings.TrimPrefix(text, "---\n")+"\n", "\n---\n")
	if ok && strings.HasPrefix(text, "---\n") { // otherwise a line is just that
		var h issueTemplateHead
		if err := yaml.Unmarshal([]byte(head), &h); err != nil {
			t.Problem = "what is between the --- lines can't be read: " + oneLine(err.Error())
			return
		}
		if h.About == "" {
			h.About = h.Description
		}
		t.Body = body
		t.Name, t.About, t.Labels, t.Assignees = oneLine(h.Name), oneLine(h.About), h.Labels, h.Assignees
		t.Title = strings.NewReplacer("\n", " ", "\r", " ").Replace(h.Title) // can end with a space: "[Bug] "
	}
	t.Body = strings.Trim(t.Body, "\n")
	if err := errors.Join(checkSize("the title", t.Title, maxTitleBytes), checkSize("the list of labels", strings.Join(t.Labels, ","), maxLabelBytes)); err != nil {
		t.Problem = oneLine(err.Error())
	}
}

// IssueTemplate finds a template that can be used by its ID or name.
func (f *Forge) IssueTemplate(ctx context.Context, actor *store.User, r *store.Repo, id string) (*IssueTemplate, error) {
	ts, err := f.IssueTemplates(ctx, actor, r)
	if err != nil {
		return nil, err
	}
	n := slices.IndexFunc(ts, func(t *IssueTemplate) bool { return strings.EqualFold(t.ID, id) })
	if n < 0 {
		n = slices.IndexFunc(ts, func(t *IssueTemplate) bool { return strings.EqualFold(t.Name, id) })
	}
	if n < 0 {
		return nil, fmt.Errorf("%s has no issue template %q", r.FullName(), id)
	}
	if t := ts[n]; t.Problem != "" {
		return nil, fmt.Errorf("the issue template %s can't be used: %s", t.Path, t.Problem)
	}
	return ts[n], nil
}

// TemplateAssignees names who of the template's assignees can be assigned to a
// new issue of actor: people come and go, and the template may not know it.
func (f *Forge) TemplateAssignees(ctx context.Context, actor *store.User, r *store.Repo, t *IssueTemplate) []string {
	var names []string
	for _, u := range f.templateAssignees(ctx, actor, r, t) {
		names = append(names, u.Name)
	}
	return names
}

func (f *Forge) templateAssignees(ctx context.Context, actor *store.User, r *store.Repo, t *IssueTemplate) []*store.User {
	var out []*store.User
	for _, name := range t.Assignees[:min(len(t.Assignees), store.MaxAssignees)] {
		us, err := f.assignable(ctx, actor, r, nil, []string{name})
		if err == nil && !slices.ContainsFunc(out, func(u *store.User) bool { return u.ID == us[0].ID }) {
			out = append(out, us[0])
		}
	}
	return out
}
