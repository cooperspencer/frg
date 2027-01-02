package sshd

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

type runnerCmds struct {
	List     runnerListCmd     `cmd:"" help:"List runners (admin)."`
	Create   runnerCreateCmd   `cmd:"" help:"Register a runner and print its token."`
	RegToken runnerRegTokenCmd `cmd:"" name:"reg-token" help:"Create a single-use runner registration token."`
	Rm       runnerNameCmd     `cmd:"" help:"Delete a runner."`
	Disable  runnerToggleCmd   `cmd:"" help:"Stop assigning jobs to a runner."`
	Enable   runnerToggleCmd   `cmd:"" help:"Resume assigning jobs to a runner."`
	Drain    runnerDrainCmd    `cmd:"" help:"Drain a runner (let running jobs finish without claiming new ones)."`
	Undrain  runnerUndrainCmd  `cmd:"" help:"Take a runner out of drain mode."`
	Rotate   runnerRotateCmd   `cmd:"" help:"Rotate a runner's authentication token (revokes old token immediately)."`
	Labels   runnerLabelsCmd   `cmd:"" help:"Show or change the labels an admin gives a runner."`
	Repos    runnerReposCmd    `cmd:"" help:"Show or change which repositories a runner serves."`

	Protect   runnerProtectCmd   `cmd:"" help:"Give a runner only jobs on protected branches and tags."`
	Unprotect runnerUnprotectCmd `cmd:"" help:"Give a runner jobs on every branch and tag again."`
}

type userCmds struct {
	List    userListCmd    `cmd:"" help:"List users (admin)."`
	Create  userCreateCmd  `cmd:"" help:"Create a user (admin)."`
	Delete  userDeleteCmd  `cmd:"" help:"Delete a user and their repositories (admin)."`
	Admin   userAdminCmd   `cmd:"" help:"Grant or revoke site admin (admin)."`
	Addkey  userAddKeyCmd  `cmd:"" help:"Add an SSH key to a user (admin)."`
	Addgpg  userAddGPGCmd  `cmd:"" help:"Add a GPG public key to a user (admin)."`
	Profile userProfileCmd `cmd:"" help:"Show or update your profile and email notification preference."`
	Rename  userRenameCmd  `cmd:"" help:"Rename yourself, or a user (admin) or organization (its owners)."`
}

type keyCmds struct {
	List   keyListCmd   `cmd:"" help:"List your SSH keys."`
	Add    keyAddCmd    `cmd:"" help:"Add an SSH key."`
	Access keyAccessCmd `cmd:"" help:"Change an SSH key's access mode (full, git-read, git)."`
	Rm     keyRmCmd     `cmd:"" help:"Remove an SSH key."`
}

type tokenCmds struct {
	List   tokenListCmd   `cmd:"" help:"List your API tokens."`
	Create tokenCreateCmd `cmd:"" help:"Create an API token (printed once)."`
	Rm     tokenRmCmd     `cmd:"" help:"Revoke an API token."`
}

type orgCmds struct {
	Create  orgCreateCmd  `cmd:"" help:"Create an organization."`
	Members orgMembersCmd `cmd:"" help:"List members."`
	Add     orgAddCmd     `cmd:"" help:"Add or update a member."`
	Remove  orgRemoveCmd  `cmd:"" help:"Remove a member."`
}

type notifCmds struct {
	List  notifListCmd  `cmd:"" help:"Show your inbox."`
	Read  notifReadCmd  `cmd:"" help:"Mark everything as read."`
	Email notifEmailCmd `cmd:"" help:"Show or toggle email notifications (on|off)."`
}

// ---------------------------------------------------------------- runners

type runnerListCmd struct {
	Org  string `help:"List runners scoped to an organization."`
	Repo string `help:"List runners scoped to a repository (owner/name)."`
}

func (x *runnerListCmd) Run(c *CLI) error {
	var (
		rs  []*store.Runner
		err error
	)
	switch {
	case x.Org != "":
		org, oerr := c.F.Store.UserByName(c.Ctx, x.Org)
		if oerr != nil {
			return oerr
		}
		rs, err = c.F.OrgRunners(c.Ctx, c.User, org)
	case x.Repo != "":
		rp, _, rerr := c.F.ResolveRepo(c.Ctx, c.User, x.Repo, store.AccessAdmin)
		if rerr != nil {
			return rerr
		}
		rs, err = c.F.RepoRunners(c.Ctx, c.User, rp)
	default:
		if err := c.admin(); err != nil {
			return err
		}
		rs, err = c.F.Store.Runners(c.Ctx)
	}
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "NAME\tSCOPE\tPLATFORM\tSTATE\tACTIVE\tLABELS\tREPOSITORIES\tVERSION\tLAST SEEN")
	for _, r := range rs {
		state := "offline"
		if r.Online() {
			state = "online"
		}
		if r.Draining {
			state += " (draining)"
		}
		if !r.Enabled {
			state += " (disabled)"
		}
		if r.Protected {
			state += " (protected)"
		}
		scope := r.Scope
		if scope == "" {
			scope = store.RunnerScopeInstance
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
		if plat == "" {
			plat = "-"
		}
		active := fmt.Sprintf("%d", r.ActiveJobs)
		if r.Concurrency > 0 {
			active = fmt.Sprintf("%d/%d", r.ActiveJobs, r.Concurrency)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, scope, plat, state, active, strings.Join(r.Labels, ","), c.F.RunnerRepos(r), r.Version, ts(r.LastSeen))
	}
	return w.Flush()
}

type runnerCreateCmd struct {
	Name   string `arg:""`
	Labels string `arg:"" optional:"" help:"Comma-separated extra labels."`

	Org       string `help:"Scope runner to an organization."`
	Repo      string `help:"Scope runner to a repository (owner/name)."`
	Repos     string `help:"Comma-separated repositories it serves (owner/name), or * for all (instance runners)."`
	Protected bool   `help:"Only for jobs on protected branches and tags."`
}

func (x *runnerCreateCmd) Run(c *CLI) error {
	if x.Org != "" && x.Repo != "" {
		return fmt.Errorf("choose either --org or --repo, not both")
	}
	var labels []string
	if x.Labels != "" {
		labels = strings.Split(x.Labels, ",")
	}
	var (
		tok string
		err error
	)
	switch {
	case x.Org != "":
		org, oerr := c.F.Store.UserByName(c.Ctx, x.Org)
		if oerr != nil {
			return oerr
		}
		tok, err = c.F.CreateOrgRunner(c.Ctx, c.User, org, x.Name, labels, x.Protected)
	case x.Repo != "":
		rp, _, rerr := c.F.ResolveRepo(c.Ctx, c.User, x.Repo, store.AccessAdmin)
		if rerr != nil {
			return rerr
		}
		tok, err = c.F.CreateRepoRunner(c.Ctx, c.User, rp, x.Name, labels, x.Protected)
	default:
		if err := c.admin(); err != nil {
			return err
		}
		tok, err = c.F.CreateRunner(c.Ctx, c.User, x.Name, labels, forge.RunnerAccess{Repos: forge.SplitRepos(x.Repos), Protected: x.Protected})
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "runner %s registered. Start it with:\n\n  frg runner --server %s --token %s\n", x.Name, c.F.Cfg.HTTP.PublicURL, tok)
	return nil
}

type runnerRegTokenCmd struct {
	Org       string `help:"Scope registration token to an organization."`
	Repo      string `help:"Scope registration token to a repository (owner/name)."`
	Labels    string `help:"Comma-separated extra labels."`
	Protected bool   `help:"Only for jobs on protected branches and tags."`
	TTL       string `default:"1h" help:"Token validity duration (up to 24h)."`
}

func (x *runnerRegTokenCmd) Run(c *CLI) error {
	if x.Org != "" && x.Repo != "" {
		return fmt.Errorf("choose either --org or --repo, not both")
	}
	ttl, err := time.ParseDuration(x.TTL)
	if err != nil || ttl <= 0 {
		return fmt.Errorf("invalid --ttl %q", x.TTL)
	}
	labels, err := store.ParseLabels(x.Labels)
	if err != nil {
		return err
	}
	var (
		scope = store.RunnerScopeInstance
		org   *store.User
		rp    *store.Repo
	)
	switch {
	case x.Org != "":
		scope = store.RunnerScopeOrg
		if org, err = c.F.Store.UserByName(c.Ctx, x.Org); err != nil {
			return err
		}
	case x.Repo != "":
		scope = store.RunnerScopeRepo
		if rp, _, err = c.F.ResolveRepo(c.Ctx, c.User, x.Repo, store.AccessAdmin); err != nil {
			return err
		}
	}
	tok, rt, err := c.F.CreateRunnerRegToken(c.Ctx, c.User, scope, org, rp, labels, x.Protected, ttl)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "registration token (%s, expires %s):\n\n  frg register-runner --server %s --registration-token %s --name runner-1 --token-file /etc/frg/runner.token\n",
		rt.Scope, rt.ExpiresAt.UTC().Format(time.RFC3339), c.F.Cfg.HTTP.PublicURL, tok)
	return nil
}

type runnerDrainCmd struct {
	Name string `arg:""`
}

func (x *runnerDrainCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	r, err := c.runnerByName(x.Name)
	if err != nil || !c.F.CanManageRunner(c.Ctx, c.User, r) {
		return store.ErrNotFound
	}
	return c.F.SetRunnerDraining(c.Ctx, c.User, r.ID, true)
}

type runnerUndrainCmd struct {
	Name string `arg:""`
}

func (x *runnerUndrainCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	r, err := c.runnerByName(x.Name)
	if err != nil || !c.F.CanManageRunner(c.Ctx, c.User, r) {
		return store.ErrNotFound
	}
	return c.F.SetRunnerDraining(c.Ctx, c.User, r.ID, false)
}

type runnerRotateCmd struct {
	Name string `arg:""`
}

func (x *runnerRotateCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	r, err := c.runnerByName(x.Name)
	if err != nil || !c.F.CanManageRunner(c.Ctx, c.User, r) {
		return store.ErrNotFound
	}
	tok, err := c.F.RotateRunnerToken(c.Ctx, c.User, r.ID)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "runner %s token rotated (old token revoked). Restart with:\n\n  frg runner --server %s --token %s\n", r.Name, c.F.Cfg.HTTP.PublicURL, tok)
	return nil
}

func (c *CLI) runnerByName(name string) (*store.Runner, error) {
	return c.F.Store.RunnerByName(c.Ctx, name)
}

type runnerNameCmd struct {
	Name string `arg:""`
}

func (x *runnerNameCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	r, err := c.runnerByName(x.Name)
	if err != nil {
		return err
	}
	return c.F.DeleteRunner(c.Ctx, c.User, r.ID)
}

type runnerLabelsCmd struct {
	Name   string `arg:""`
	Labels string `arg:"" optional:"" help:"Comma-separated labels replacing the current ones."`
	Add    string `help:"Comma-separated labels to add."`
	Rm     string `name:"rm" help:"Comma-separated labels to remove."`
	Clear  bool   `help:"Remove all labels given on the server."`
}

func (x *runnerLabelsCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	r, err := c.runnerByName(x.Name)
	if err != nil {
		return err
	}
	if x.Labels != "" || x.Add != "" || x.Rm != "" || x.Clear {
		if x.Labels != "" && x.Clear {
			return fmt.Errorf("give labels or --clear, not both")
		}
		extra := r.Extra
		if x.Clear {
			extra = nil
		}
		if x.Labels != "" {
			if extra, err = store.ParseLabels(x.Labels); err != nil {
				return err
			}
		}
		add, err := store.ParseLabels(x.Add)
		if err != nil {
			return err
		}
		rm, err := store.ParseLabels(x.Rm)
		if err != nil {
			return err
		}
		drop := map[string]bool{}
		for _, l := range rm {
			drop[l] = true
		}
		var next []string
		for _, l := range store.MergeLabels(extra, add) {
			if !drop[l] {
				next = append(next, l)
			}
		}
		if err := c.F.SetRunnerLabels(c.Ctx, c.User, r.ID, next); err != nil {
			return err
		}
		if r, err = c.runnerByName(x.Name); err != nil {
			return err
		}
	}
	w := c.table()
	fmt.Fprintf(w, "labels\t%s\n", orNone(r.Labels))
	fmt.Fprintf(w, "  from the runner\t%s\n", orNone(r.Reported))
	fmt.Fprintf(w, "  set on the server\t%s\n", orNone(r.Extra))
	return w.Flush()
}

type runnerReposCmd struct {
	Name  string   `arg:""`
	Repos []string `arg:"" optional:"" placeholder:"owner/name" help:"The repositories, replacing the current ones; * for all."`
	Clear bool     `help:"Remove the list. Shell and Docker socket runners get no jobs without one, others serve every repository."`
}

func (x *runnerReposCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	r, err := c.runnerByName(x.Name)
	if err != nil {
		return err
	}
	repos := forge.SplitRepos(strings.Join(x.Repos, " "))
	if x.Clear && len(repos) > 0 {
		return fmt.Errorf("give repositories or --clear, not both")
	}
	if x.Clear || len(repos) > 0 {
		if err := c.F.SetRunnerRepos(c.Ctx, c.User, r.ID, repos); err != nil {
			return err
		}
		if r, err = c.runnerByName(x.Name); err != nil {
			return err
		}
	}
	fmt.Fprintln(c.Out, "serves "+c.F.RunnerRepos(r))
	return nil
}

type runnerProtectCmd struct {
	Name string `arg:""`
}

func (x *runnerProtectCmd) Run(c *CLI) error { return c.protectRunner(x.Name, true) }

type runnerUnprotectCmd struct {
	Name string `arg:""`
}

func (x *runnerUnprotectCmd) Run(c *CLI) error { return c.protectRunner(x.Name, false) }

func (c *CLI) protectRunner(name string, on bool) error {
	if err := c.admin(); err != nil {
		return err
	}
	r, err := c.runnerByName(name)
	if err != nil {
		return err
	}
	return c.F.SetRunnerProtected(c.Ctx, c.User, r.ID, on)
}

func orNone(l []string) string {
	if len(l) == 0 {
		return "-"
	}
	return strings.Join(l, ",")
}

type runnerToggleCmd struct {
	on   bool
	Name string `arg:""`
}

func (x *runnerToggleCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	r, err := c.runnerByName(x.Name)
	if err != nil {
		return err
	}
	return c.F.SetRunnerEnabled(c.Ctx, c.User, r.ID, x.on)
}

// ---------------------------------------------------------------- users

type userListCmd struct{}

func (userListCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	us, err := c.F.Store.ListUsers(c.Ctx)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "NAME\tTYPE\tADMIN\tCREATED")
	for _, u := range us {
		typ := "user"
		if u.IsOrg {
			typ = "org"
		}
		fmt.Fprintf(w, "%s\t%s\t%v\t%s\n", u.Name, typ, u.IsAdmin, ts(u.CreatedAt))
	}
	return w.Flush()
}

func resolveKeyAccess(access string, readOnly bool) (string, error) {
	if readOnly {
		a := strings.ToLower(strings.TrimSpace(access))
		if a != "" && a != store.KeyAccessFull && a != store.KeyAccessGitRead {
			return "", fmt.Errorf("--read-only cannot be combined with --access %s", access)
		}
		return store.KeyAccessGitRead, nil
	}
	return store.NormalizeKeyAccess(access)
}

type userCreateCmd struct {
	Admin    bool     `help:"Make the user a site admin."`
	Access   string   `default:"full" placeholder:"full|git-read|git" help:"Access mode for the initial SSH key: full (TUI, CLI, git), git-read (pull/clone only), or git (pull/push only, no TUI/CLI)."`
	ReadOnly bool     `name:"read-only" help:"Shortcut for --access git-read on the initial SSH key."`
	Name     string   `arg:""`
	Key      []string `arg:"" optional:"" name:"ssh-key" help:"Their public key (ssh-ed25519 AAAA… comment)."`
}

func (x *userCreateCmd) Run(c *CLI) error {
	access, err := resolveKeyAccess(x.Access, x.ReadOnly)
	if err != nil {
		return err
	}
	u, err := c.F.AdminCreateUserWithAccess(c.Ctx, c.User, x.Name, strings.Join(x.Key, " "), access, x.Admin)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Out, "created user", u.Name)
	return nil
}

type userDeleteCmd struct {
	Name string `arg:""`
}

func (x *userDeleteCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	u, err := c.F.Store.UserByName(c.Ctx, x.Name)
	if err != nil {
		return err
	}
	return c.F.DeleteUser(c.Ctx, c.User, u)
}

type userAdminCmd struct {
	Name  string `arg:""`
	Admin string `arg:"" placeholder:"true|false"`
}

func (x *userAdminCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	u, err := c.F.Store.UserByName(c.Ctx, x.Name)
	if err != nil {
		return err
	}
	on, err := strconv.ParseBool(x.Admin)
	if err != nil {
		return fmt.Errorf("say true or false, not %q", x.Admin)
	}
	actor := c.User
	if c.Local && actor.ID == u.ID { // frg admin borrows the first admin's account
		actor = &store.User{Name: "local-admin", IsAdmin: true}
	}
	return c.F.SetAdmin(c.Ctx, actor, u, on)
}

type userAddKeyCmd struct {
	Access   string   `default:"full" placeholder:"full|git-read|git" help:"Key access: full (TUI, CLI, git), git-read (pull/clone only), or git (pull/push only, no TUI/CLI)."`
	ReadOnly bool     `name:"read-only" help:"Shortcut for --access git-read (pull/clone only, no TUI or CLI)."`
	Name     string   `arg:""`
	Key      []string `arg:"" name:"ssh-key"`
}

func (x *userAddKeyCmd) Run(c *CLI) error {
	if err := c.admin(); err != nil {
		return err
	}
	access, err := resolveKeyAccess(x.Access, x.ReadOnly)
	if err != nil {
		return err
	}
	u, err := c.F.Store.UserByName(c.Ctx, x.Name)
	if err != nil {
		return err
	}
	return c.F.AddKeyWithAccess(c.Ctx, c.User, u, strings.Join(x.Key, " "), access)
}

type userProfileCmd struct {
	FullName           *string `name:"full-name" help:"Full display name."`
	Email              *string `help:"Email address."`
	EmailNotifications string  `name:"email-notifications" enum:"true,false,on,off," default:"" placeholder:"on|off" help:"Get what is in your inbox by email, too."`
}

func (x *userProfileCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	if x.FullName != nil || x.Email != nil || x.EmailNotifications != "" {
		fullName, email := c.User.FullName, c.User.Email
		if x.FullName != nil {
			fullName = *x.FullName
		}
		if x.Email != nil {
			email = *x.Email
		}
		var notif *bool
		if x.EmailNotifications != "" {
			on := x.EmailNotifications == "true" || x.EmailNotifications == "on"
			notif = &on
		}
		if err := c.F.UpdateAccount(c.Ctx, c.User, c.User, fullName, email, notif); err != nil {
			return err
		}
	}
	w := c.table()
	fmt.Fprintf(w, "user\t%s\n", c.User.Name)
	fmt.Fprintf(w, "full name\t%s\n", c.User.FullName)
	fmt.Fprintf(w, "email\t%s\n", c.User.Email)
	state := "off"
	if c.User.EmailNotifications {
		state = "on"
	}
	fmt.Fprintf(w, "email notifications\t%s\n", state)
	return w.Flush()
}

type userRenameCmd struct {
	First  string `arg:"" placeholder:"[name] new-name" help:"The new name, or the user/organization to rename followed by its new name."`
	Second string `arg:"" optional:"" hidden:""`
}

func (x *userRenameCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	target, newName := c.User, x.First
	if x.Second != "" {
		u, err := c.F.Store.UserByName(c.Ctx, x.First)
		if err != nil {
			return err
		}
		target, newName = u, x.Second
	}
	old := target.Name
	if err := c.F.RenameUser(c.Ctx, c.User, target, newName); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "renamed %s to %s\n", old, target.Name)
	if old != target.Name {
		fmt.Fprintf(c.Out, "update your remotes, e.g.: git remote set-url origin %s\n", c.F.Cfg.HTTP.PublicURL+"/"+target.Name+"/REPO.git")
	}
	return nil
}

// ---------------------------------------------------------------- keys

type keyListCmd struct{}

func (keyListCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	ks, err := c.F.Store.SSHKeys(c.Ctx, c.User.ID)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "ID\tACCESS\tFINGERPRINT\tTITLE\tADDED")
	for _, k := range ks {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", k.ID, k.Access, k.Fingerprint, k.Title, ts(k.CreatedAt))
	}
	return w.Flush()
}

type keyAddCmd struct {
	Access   string   `default:"full" placeholder:"full|git-read|git" help:"Key access: full (TUI, CLI, git), git-read (pull/clone only), or git (pull/push only, no TUI/CLI)."`
	ReadOnly bool     `name:"read-only" help:"Shortcut for --access git-read (pull/clone only, no TUI or CLI)."`
	Key      []string `arg:"" name:"ssh-key" help:"ssh-ed25519 AAAA… comment"`
}

func (x *keyAddCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	access, err := resolveKeyAccess(x.Access, x.ReadOnly)
	if err != nil {
		return err
	}
	if err := c.F.AddKeyWithAccess(c.Ctx, c.User, c.User, strings.Join(x.Key, " "), access); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "key added (%s)\n", access)
	return nil
}

type keyAccessCmd struct {
	ID     string `arg:"" name:"id" help:"See key list."`
	Access string `arg:"" placeholder:"full|git-read|git" help:"New access mode."`
}

func (x *keyAccessCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	id, err := atoi64(x.ID, "key id")
	if err != nil {
		return err
	}
	access, err := store.NormalizeKeyAccess(x.Access)
	if err != nil {
		return err
	}
	if err := c.F.SetKeyAccess(c.Ctx, c.User, id, access); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "key %d access set to %s\n", id, access)
	return nil
}

type keyRmCmd struct {
	ID string `arg:"" name:"id" help:"See key list."`
}

func (x *keyRmCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	id, err := atoi64(x.ID, "key id")
	if err != nil {
		return err
	}
	return c.F.DeleteKey(c.Ctx, c.User, id)
}

// ---------------------------------------------------------------- tokens

type tokenListCmd struct{}

func (tokenListCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	toks, err := c.F.Store.AccessTokens(c.Ctx, c.User.ID)
	if err != nil {
		return err
	}
	w := c.table()
	fmt.Fprintln(w, "ID\tNAME\tSCOPES\tREPOS\tEXPIRES\tCREATED\tLAST USED")
	for _, t := range toks {
		scopes, repos := "full access", "all"
		if !t.Grant.Full {
			scopes = strings.ReplaceAll(t.Grant.String(), " ", ",")
		}
		if len(t.Grant.Repos) > 0 {
			repos = strings.Join(t.Grant.Repos, ",")
		}
		exp := "never"
		if !t.ExpiresAt.IsZero() {
			exp = ts(t.ExpiresAt)
			if t.Expired() {
				exp += " (expired)"
			}
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, scopes, repos, exp, ts(t.CreatedAt), ts(t.LastUsed))
	}
	return w.Flush()
}

type tokenCreateCmd struct {
	Scopes  string `default:"code:read" placeholder:"code:write,issues:read,…" help:"What the token may do: code, issues, ci, packages (each :read or :write), admin, site-admin; * is full access."`
	Repos   string `placeholder:"owner/name,owner/*" help:"Limit the token to these repositories (default: all)."`
	Expires string `default:"90d" placeholder:"30d|1y|2027-03-31" help:"Lifetime or date, up to one year."`
	Name    string `arg:""`
}

func (x *tokenCreateCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	g, err := forge.GrantFrom(x.Scopes, x.Repos)
	if err != nil {
		return err
	}
	exp, err := forge.ParseExpiry(x.Expires, time.Now())
	if err != nil {
		return err
	}
	tok, err := c.F.CreateToken(c.Ctx, c.User, forge.TokenSpec{Name: x.Name, Grant: g, Expires: exp})
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Out, tok)
	return nil
}

type tokenRmCmd struct {
	ID string `arg:"" name:"id" help:"See token list."`
}

func (x *tokenRmCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	id, err := strconv.ParseInt(x.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid token id %q", x.ID)
	}
	return c.F.RevokeAccessToken(c.Ctx, c.User, c.User, id)
}

// ---------------------------------------------------------------- orgs

type orgCreateCmd struct {
	Name string `arg:""`
}

func (x *orgCreateCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	if _, err := c.F.CreateOrg(c.Ctx, c.User, x.Name); err != nil {
		return err
	}
	fmt.Fprintln(c.Out, "created organization", x.Name)
	return nil
}

func (c *CLI) org(name string) (*store.User, error) {
	o, err := c.F.Store.UserByName(c.Ctx, name)
	if err != nil || !o.IsOrg {
		return nil, fmt.Errorf("unknown organization %q", name)
	}
	return o, nil
}

type orgMembersCmd struct {
	Org string `arg:""`
}

func (x *orgMembersCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	o, err := c.org(x.Org)
	if err != nil {
		return err
	}
	if !c.F.CanViewOrg(c.Ctx, c.User, o) {
		return forge.ErrForbidden
	}
	ms, err := c.F.Store.OrgMembers(c.Ctx, o.ID)
	if err != nil {
		return err
	}
	for _, m := range ms {
		fmt.Fprintf(c.Out, "%s\t%s\n", m.User.Name, m.Role)
	}
	return nil
}

type orgAddCmd struct {
	Org  string `arg:""`
	User string `arg:""`
	Role string `arg:"" optional:"" default:"member" enum:"owner,member" help:"owner or member."`
}

func (x *orgAddCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	o, err := c.org(x.Org)
	if err != nil {
		return err
	}
	return c.F.SetOrgMember(c.Ctx, c.User, o, x.User, x.Role)
}

type orgRemoveCmd struct {
	Org  string `arg:""`
	User string `arg:""`
}

func (x *orgRemoveCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	o, err := c.org(x.Org)
	if err != nil {
		return err
	}
	if !c.F.CanManageOrg(c.Ctx, c.User, o) {
		return forge.ErrForbidden
	}
	u, err := c.F.Store.UserByName(c.Ctx, x.User)
	if err != nil {
		return err
	}
	return c.F.RemoveOrgMember(c.Ctx, c.User, o, u.ID)
}

// ---------------------------------------------------------------- notifications

type notifListCmd struct{}

func (notifListCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	evs, err := c.F.Notifications(c.Ctx, c.User, 50)
	if err != nil {
		return err
	}
	w := c.table()
	for _, e := range evs {
		mark := " "
		if !e.Read {
			mark = "*"
		}
		you := ""
		if e.Reason == store.ReasonMentioned {
			you = " (mentions you)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s%s\n", mark, ts(e.CreatedAt), e.Repo, e.Summary, you)
	}
	return w.Flush()
}

type notifReadCmd struct{}

func (notifReadCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	return c.F.ReadNotifications(c.Ctx, c.User)
}

type notifEmailCmd struct {
	State string `arg:"" optional:"" enum:"on,off,true,false," default:"" placeholder:"on|off" help:"Turn email notifications on or off."`
}

func (x *notifEmailCmd) Run(c *CLI) error {
	if err := c.needUser(); err != nil {
		return err
	}
	if x.State != "" {
		on := x.State == "on" || x.State == "true"
		if err := c.F.SetEmailNotifications(c.Ctx, c.User, c.User, on); err != nil {
			return err
		}
	}
	state := "off"
	if c.User.EmailNotifications {
		state = "on"
	}
	if c.User.Email != "" {
		fmt.Fprintf(c.Out, "email notifications: %s (%s)\n", state, c.User.Email)
	} else {
		fmt.Fprintf(c.Out, "email notifications: %s (no email address set)\n", state)
	}
	return nil
}
