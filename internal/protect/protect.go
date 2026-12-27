// Package protect holds branch protection rules and their evaluation. It is
// shared by the server (merges, branch deletion) and by the pre-receive hook
// that frg installs for repositories with rules (pushes): the hook is the
// frg binary itself, run by git with the rules in its environment.
package protect

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"

	"github.com/cooperspencer/frg/internal/sigverify"
)

// Who may push directly to a protected branch.
const (
	PushWrite = "write" // anyone with write access
	PushAdmin = "admin" // repository admins only
	PushNone  = "none"  // nobody: changes go through pull requests
)

// Rule protects the branches matching Pattern ("main", "release/*").
type Rule struct {
	Pattern        string   `json:"pattern"`
	Push           string   `json:"push"`
	AllowForce     bool     `json:"allow_force_push"`
	AllowDelete    bool     `json:"allow_delete"`
	Approvals      int      `json:"required_approvals"`
	Checks         []string `json:"required_checks"` // pipeline names; "*" = all of them
	BlockOnChanges bool     `json:"block_on_requested_changes"`
	AdminBypass    bool     `json:"admins_bypass"`
	RequireSigned  bool     `json:"require_signed_commits"`
}

// Validate normalises and checks a rule.
func (r *Rule) Validate() error {
	r.Pattern = strings.TrimPrefix(strings.TrimSpace(r.Pattern), "refs/heads/")
	if r.Pattern == "" || strings.ContainsAny(r.Pattern, " \t\n\\") || strings.HasPrefix(r.Pattern, "-") {
		return fmt.Errorf("invalid branch pattern %q", r.Pattern)
	}
	if _, err := path.Match(r.Pattern, "x"); err != nil {
		return fmt.Errorf("invalid branch pattern %q: %v", r.Pattern, err)
	}
	switch r.Push {
	case "":
		r.Push = PushWrite
	case PushWrite, PushAdmin, PushNone:
	default:
		return fmt.Errorf("push must be write, admin or none")
	}
	if r.Approvals < 0 || r.Approvals > 20 {
		return fmt.Errorf("required approvals must be between 0 and 20")
	}
	r.Checks = normalizeChecks(r.Checks)
	return nil
}

func normalizeChecks(in []string) []string {
	var checks []string
	seen := map[string]bool{}
	for _, c := range in {
		if c = strings.TrimSpace(c); c != "" && !seen[c] {
			seen[c] = true
			checks = append(checks, c)
		}
	}
	if seen["*"] {
		return []string{"*"}
	}
	return checks
}

// Matches reports whether the rule covers branch.
func (r Rule) Matches(branch string) bool {
	if r.Pattern == branch {
		return true
	}
	ok, _ := path.Match(r.Pattern, branch)
	return ok
}

// Summary describes a rule in a few words.
func (r Rule) Summary() string {
	var p []string
	switch r.Push {
	case PushNone:
		p = append(p, "pull requests only")
	case PushAdmin:
		p = append(p, "admins push")
	}
	if r.Approvals > 0 {
		p = append(p, fmt.Sprintf("%d approval(s)", r.Approvals))
	}
	if len(r.Checks) == 1 && r.Checks[0] == "*" {
		p = append(p, "all checks pass")
	} else if len(r.Checks) > 0 {
		p = append(p, "checks: "+strings.Join(r.Checks, ", "))
	}
	if !r.AllowForce {
		p = append(p, "no force push")
	}
	if !r.AllowDelete {
		p = append(p, "no delete")
	}
	if r.RequireSigned {
		p = append(p, "signed commits")
	}
	if r.AdminBypass {
		p = append(p, "admins bypass")
	}
	if len(p) == 0 {
		return "no restrictions"
	}
	return strings.Join(p, " · ")
}

// Effective combines all rules matching branch, strictest wins.
func Effective(rules []Rule, branch string) (Rule, bool) {
	var out Rule
	found := false
	strict := map[string]int{PushWrite: 0, PushAdmin: 1, PushNone: 2}
	for _, r := range rules {
		if !r.Matches(branch) {
			continue
		}
		if !found {
			out, found = r, true
			out.Checks = append([]string(nil), r.Checks...)
			continue
		}
		if strict[r.Push] > strict[out.Push] {
			out.Push = r.Push
		}
		out.AllowForce = out.AllowForce && r.AllowForce
		out.AllowDelete = out.AllowDelete && r.AllowDelete
		out.Approvals = max(out.Approvals, r.Approvals)
		out.Checks = append(out.Checks, r.Checks...)
		out.BlockOnChanges = out.BlockOnChanges || r.BlockOnChanges
		out.AdminBypass = out.AdminBypass && r.AdminBypass
		out.RequireSigned = out.RequireSigned || r.RequireSigned
		out.Pattern += ", " + r.Pattern
	}
	if found {
		out.Checks = normalizeChecks(out.Checks)
	}
	return out, found
}

// ZeroSHA is the "no commit" id of a created or deleted ref.
const ZeroSHA = "0000000000000000000000000000000000000000"

// Update is one ref change of a push.
type Update struct{ Old, New, Ref string }

// CheckPush decides whether a direct push may make this change. access is
// "write" or "admin"; isAncestor reports whether old is an ancestor of new.
func CheckPush(rules []Rule, access string, u Update, isAncestor func(old, new string) bool) error {
	branch, ok := strings.CutPrefix(u.Ref, "refs/heads/")
	if !ok {
		return nil
	}
	r, ok := Effective(rules, branch)
	if !ok || (access == PushAdmin && r.AdminBypass) {
		return nil
	}
	if u.New == ZeroSHA {
		if !r.AllowDelete {
			return fmt.Errorf("%s is protected and can't be deleted", branch)
		}
		switch {
		case r.Push == PushNone:
			return fmt.Errorf("%s is protected: changes must go through a pull request", branch)
		case r.Push == PushAdmin && access != PushAdmin:
			return fmt.Errorf("%s is protected: only repository admins may delete it", branch)
		}
		return nil
	}
	switch {
	case r.Push == PushNone:
		return fmt.Errorf("%s is protected: changes must go through a pull request", branch)
	case r.Push == PushAdmin && access != PushAdmin:
		return fmt.Errorf("%s is protected: only repository admins may push to it", branch)
	}
	if u.Old != ZeroSHA && !r.AllowForce && !isAncestor(u.Old, u.New) {
		return fmt.Errorf("%s is protected: force pushes (rewriting its history) are not allowed", branch)
	}
	return nil
}

// Hook environment, set by the server when it runs git receive-pack.
const (
	EnvRules  = "FRG_PROTECT_RULES"
	EnvAccess = "FRG_PROTECT_ACCESS"
	EnvHint   = "FRG_PROTECT_HINT" // how to open a pull request instead
	EnvDB     = "FRG_PROTECT_DB"   // SQLite DB path for verifying signed commits
)

// EnvUpdates names the file the post-receive hook writes a push's ref
// updates to, for the server to read.
const EnvUpdates = "FRG_PUSH_UPDATES"

// HookEnv is the environment that makes the pre-receive hook enforce rules.
func HookEnv(rules []Rule, access, hint string) []string {
	b, _ := json.Marshal(rules)
	return []string{EnvRules + "=" + string(b), EnvAccess + "=" + access, EnvHint + "=" + hint}
}

// HookScript is the pre-receive hook: it runs the frg binary at exe for
// protected repositories. Others keep a pre-receive hook of their own.
func HookScript(exe string) string {
	return `#!/bin/sh
# installed by frg: enforces branch protection
if [ -z "${` + EnvRules + `+x}" ]; then
	own="${GIT_DIR:-.}/hooks/pre-receive"
	[ -x "$own" ] && exec "$own"
	exit 0
fi
exec '` + strings.ReplaceAll(exe, "'", `'\''`) + `' hook pre-receive
`
}

// PostReceiveScript is the post-receive hook: it passes the ref updates git
// lists on stdin to the server, then to the repository's own hook, if any.
const PostReceiveScript = `#!/bin/sh
# installed by frg: tells the server which refs a push changed
cat > "$` + EnvUpdates + `" || exit 1
own="${GIT_DIR:-.}/hooks/post-receive"
[ -x "$own" ] && exec "$own" < "$` + EnvUpdates + `"
exit 0
`

// RunHook is `frg hook pre-receive`: it reads "<old> <new> <ref>" lines and
// rejects the whole push if any change breaks a rule. Git runs it inside the
// repository with the pushed objects visible (quarantine environment).
func RunHook(stdin io.Reader, stderr io.Writer) int {
	raw, ok := os.LookupEnv(EnvRules)
	if !ok {
		return 0 // not a protected repository
	}
	var rules []Rule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		fmt.Fprintf(stderr, "frg: invalid branch protection rules: %v\n", err)
		return 1
	}
	access := os.Getenv(EnvAccess)
	isAncestor := func(old, new string) bool {
		return exec.Command("git", "merge-base", "--is-ancestor", old, new).Run() == nil
	}
	var kr *sigverify.Keyring
	krLoaded := false
	var krErr error
	loadKeyring := func() (*sigverify.Keyring, error) {
		if !krLoaded {
			krLoaded = true
			kr, krErr = loadKeyringFromDB(os.Getenv(EnvDB))
		}
		return kr, krErr
	}
	var problems []string
	sc := bufio.NewScanner(stdin)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			continue
		}
		u := Update{Old: f[0], New: f[1], Ref: f[2]}
		if err := CheckPush(rules, access, u, isAncestor); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if err := CheckSigned(rules, access, u, hookGit, loadKeyring); err != nil {
			problems = append(problems, err.Error())
		}
	}
	if len(problems) == 0 {
		return 0
	}
	fmt.Fprintln(stderr, "")
	for _, p := range problems {
		fmt.Fprintf(stderr, "frg: ✗ %s\n", p)
	}
	if h := os.Getenv(EnvHint); h != "" {
		fmt.Fprintf(stderr, "frg:   push to another branch and open a pull request: %s\n", h)
	}
	fmt.Fprintln(stderr, "")
	return 1
}
