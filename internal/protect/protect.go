// Package protect holds protection rules for branches and tags and their
// evaluation. It is shared by the server (merges, branches and tags it creates
// or deletes itself) and by the pre-receive hook
// that frg installs for repositories with rules (pushes): the hook is the
// frg binary itself, run by git with the rules in its environment.
package protect

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/sigverify"
)

// Who may push directly to a protected branch.
const (
	PushWrite = "write" // anyone with write access
	PushAdmin = "admin" // repository admins only
	PushNone  = "none"  // nobody: changes go through pull requests
)

// TagPrefix starts the pattern of a rule for tags.
const TagPrefix = "refs/tags/"

// TagPattern is the Pattern of a rule for the tags matching s ("v*").
func TagPattern(s string) string {
	return TagPrefix + strings.TrimPrefix(strings.TrimSpace(s), TagPrefix)
}

// DefaultRules protect new repositories: versions stay what they were.
func DefaultRules() []Rule { return []Rule{{Pattern: TagPattern("v*"), Push: PushWrite}} }

// Rule protects the branches matching Pattern ("main", "release/*"), or tags
// if it starts with TagPrefix ("refs/tags/v*"). For tags, Push is who may
// create them, AllowForce whether they may be moved to another commit, and
// what is about merging doesn't apply.
type Rule struct {
	Pattern             string   `json:"pattern"`
	Push                string   `json:"push"`
	AllowForce          bool     `json:"allow_force_push"`
	AllowDelete         bool     `json:"allow_delete"`
	Approvals           int      `json:"required_approvals"`
	Checks              []string `json:"required_checks"` // pipeline names; "*" = all of them
	BlockOnChanges      bool     `json:"block_on_requested_changes"`
	BlockOnThreads      bool     `json:"block_on_unresolved_threads"`
	AdminBypass         bool     `json:"admins_bypass"`
	RequireSigned       bool     `json:"require_signed_commits"`
	MergeResult         bool     `json:"merge_result_pipelines"`
	MaxCriticalVulns    *int     `json:"max_critical_vulns,omitempty"`     // nil = disabled; 0 = block any critical finding
	MaxHighVulns        *int     `json:"max_high_vulns,omitempty"`         // nil = disabled; 0 = block any high finding
	BlockOnSecrets      bool     `json:"block_on_secrets,omitempty"`       // block merge if secret scanner reports findings
	BlockOnTestFailures bool     `json:"block_on_test_failures,omitempty"` // block merge if test report has failures
	MaxCoverageDrop     *float64 `json:"max_coverage_drop,omitempty"`      // nil = disabled; max allowed pp drop vs base branch
	MinCoverage         *float64 `json:"min_coverage,omitempty"`           // nil = disabled; minimum coverage percentage (0..100)
}

// Validate normalises and checks a rule.
func (r *Rule) Validate() error {
	r.Pattern = strings.TrimPrefix(strings.TrimSpace(r.Pattern), "refs/heads/")
	kind, name := "branch", r.Pattern
	if r.IsTag() {
		kind, name = "tag", r.Name()
	}
	if name == "" || strings.ContainsAny(name, " \t\n\\") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("invalid %s pattern %q", kind, name)
	}
	if _, err := path.Match(name, "x"); err != nil {
		return fmt.Errorf("invalid %s pattern %q: %v", kind, name, err)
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
	if r.MaxCriticalVulns != nil && (*r.MaxCriticalVulns < 0 || *r.MaxCriticalVulns > 10000) {
		return fmt.Errorf("max critical vulnerabilities must be between 0 and 10000")
	}
	if r.MaxHighVulns != nil && (*r.MaxHighVulns < 0 || *r.MaxHighVulns > 10000) {
		return fmt.Errorf("max high vulnerabilities must be between 0 and 10000")
	}
	if r.MaxCoverageDrop != nil && (*r.MaxCoverageDrop < 0 || *r.MaxCoverageDrop > 100) {
		return fmt.Errorf("max coverage drop must be between 0 and 100")
	}
	if r.MinCoverage != nil && (*r.MinCoverage < 0 || *r.MinCoverage > 100) {
		return fmt.Errorf("minimum coverage must be between 0 and 100")
	}
	r.Checks = normalizeChecks(r.Checks)
	if r.IsTag() {
		if r.Approvals > 0 || len(r.Checks) > 0 || r.RequireSigned || r.MergeResult ||
			r.MaxCriticalVulns != nil || r.MaxHighVulns != nil || r.BlockOnSecrets || r.BlockOnTestFailures ||
			r.MaxCoverageDrop != nil || r.MinCoverage != nil {
			return fmt.Errorf("required approvals, checks, report policies, merge-result pipelines and signed commits are for branches, not for tags")
		}
		r.BlockOnChanges, r.BlockOnThreads = false, false // about merging; the first is on by default
	}
	return nil
}

// IsTag reports whether the rule is for tags.
func (r Rule) IsTag() bool { return strings.HasPrefix(r.Pattern, TagPrefix) }

// Name is the pattern without TagPrefix.
func (r Rule) Name() string { return strings.TrimPrefix(r.Pattern, TagPrefix) }

// Title names what the rule protects, for people.
func (r Rule) Title() string {
	if r.IsTag() {
		return "tags " + r.Name()
	}
	return r.Pattern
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
func (r Rule) Matches(branch string) bool { return !r.IsTag() && r.matches(branch) }

// matches compares names only: the caller knows whether it is a tag.
func (r Rule) matches(name string) bool {
	return r.matchesFold(name, false)
}

func (r Rule) matchesFold(name string, caseFold bool) bool {
	pat := r.Name()
	if caseFold {
		pat = strings.ToLower(pat)
		name = strings.ToLower(name)
	}
	if pat == name {
		return true
	}
	ok, _ := path.Match(pat, name)
	return ok
}

// IsCaseInsensitiveDir reports whether gitDir resides on a case-insensitive
// filesystem (e.g. macOS APFS default or Windows NTFS) where refs/heads/MAIN
// aliases refs/heads/main. Uses read-only os.SameFile on HEAD vs head.
func IsCaseInsensitiveDir(gitDir string) bool {
	if gitDir == "" {
		gitDir = "."
	}
	fiUpper, err1 := os.Stat(filepath.Join(gitDir, "HEAD"))
	if err1 != nil {
		return false
	}
	fiLower, err2 := os.Stat(filepath.Join(gitDir, "head"))
	if err2 != nil {
		return false
	}
	return os.SameFile(fiUpper, fiLower)
}

// Reviewed reports whether nobody with only write access can change what the
// rule covers by themselves: pushing is for admins, or changes need a pull
// request that somebody else approved. A rule that just forbids force pushes
// doesn't count. Use it on the effective rule.
func (r Rule) Reviewed() bool {
	switch r.Push {
	case PushAdmin:
		return true // merging is for admins then, too
	case PushNone:
		return r.IsTag() || r.Approvals > 0
	}
	return false
}

// Summary describes a rule in a few words.
func (r Rule) Summary() string {
	if r.IsTag() {
		return r.tagSummary()
	}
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
	if r.BlockOnThreads {
		p = append(p, "threads resolved")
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
	if r.MergeResult {
		p = append(p, "merge-result pipelines")
	}
	if r.MaxCriticalVulns != nil {
		p = append(p, fmt.Sprintf("max %d critical vulns", *r.MaxCriticalVulns))
	}
	if r.MaxHighVulns != nil {
		p = append(p, fmt.Sprintf("max %d high vulns", *r.MaxHighVulns))
	}
	if r.BlockOnSecrets {
		p = append(p, "no secrets")
	}
	if r.BlockOnTestFailures {
		p = append(p, "no test failures")
	}
	if r.MinCoverage != nil {
		p = append(p, fmt.Sprintf("min %.1f%% coverage", *r.MinCoverage))
	}
	if r.MaxCoverageDrop != nil {
		p = append(p, fmt.Sprintf("max %.1fpp coverage drop", *r.MaxCoverageDrop))
	}
	if r.AdminBypass {
		p = append(p, "admins bypass")
	}
	if len(p) == 0 {
		return "no restrictions"
	}
	return strings.Join(p, " · ")
}

func (r Rule) tagSummary() string {
	var p []string
	switch r.Push {
	case PushNone:
		p = append(p, "nobody creates them")
	case PushAdmin:
		p = append(p, "admins create them")
	}
	if !r.AllowForce {
		p = append(p, "no moving")
	}
	if !r.AllowDelete {
		p = append(p, "no delete")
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
	return effectiveFold(rules, branch, false, false)
}

// EffectiveTag is Effective for a tag.
func EffectiveTag(rules []Rule, tag string) (Rule, bool) {
	return effectiveFold(rules, tag, true, false)
}

// EffectiveFold combines all rules matching branch, optionally matching
// case-insensitively on case-insensitive filesystems.
func EffectiveFold(rules []Rule, branch string, caseFold bool) (Rule, bool) {
	return effectiveFold(rules, branch, false, caseFold)
}

// EffectiveTagFold is EffectiveFold for a tag.
func EffectiveTagFold(rules []Rule, tag string, caseFold bool) (Rule, bool) {
	return effectiveFold(rules, tag, true, caseFold)
}

func effectiveFold(rules []Rule, name string, tag, caseFold bool) (Rule, bool) {
	var out Rule
	found := false
	strict := map[string]int{PushWrite: 0, PushAdmin: 1, PushNone: 2}
	for _, r := range rules {
		if r.IsTag() != tag || !r.matchesFold(name, caseFold) {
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
		out.BlockOnThreads = out.BlockOnThreads || r.BlockOnThreads
		out.AdminBypass = out.AdminBypass && r.AdminBypass
		out.RequireSigned = out.RequireSigned || r.RequireSigned
		out.MergeResult = out.MergeResult || r.MergeResult
		out.BlockOnSecrets = out.BlockOnSecrets || r.BlockOnSecrets
		out.BlockOnTestFailures = out.BlockOnTestFailures || r.BlockOnTestFailures
		if r.MaxCriticalVulns != nil {
			v := *r.MaxCriticalVulns
			if out.MaxCriticalVulns == nil || v < *out.MaxCriticalVulns {
				out.MaxCriticalVulns = &v
			}
		}
		if r.MaxHighVulns != nil {
			v := *r.MaxHighVulns
			if out.MaxHighVulns == nil || v < *out.MaxHighVulns {
				out.MaxHighVulns = &v
			}
		}
		if r.MaxCoverageDrop != nil {
			v := *r.MaxCoverageDrop
			if out.MaxCoverageDrop == nil || v < *out.MaxCoverageDrop {
				out.MaxCoverageDrop = &v
			}
		}
		if r.MinCoverage != nil {
			v := *r.MinCoverage
			if out.MinCoverage == nil || v > *out.MinCoverage {
				out.MinCoverage = &v
			}
		}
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
	return CheckPushFold(rules, access, u, isAncestor, false)
}

// CheckPushFold is CheckPush with optional case-insensitive ref matching for
// repositories stored on case-insensitive filesystems.
func CheckPushFold(rules []Rule, access string, u Update, isAncestor func(old, new string) bool, caseFold bool) error {
	refLower := strings.ToLower(u.Ref)
	if caseFold {
		for _, prefix := range []string{"refs/heads/", TagPrefix} {
			if strings.HasPrefix(refLower, prefix) && !strings.HasPrefix(u.Ref, prefix) {
				return errors.New("noncanonical branch or tag namespace")
			}
		}
	}
	if refLower == "head" {
		return errors.New("ref HEAD cannot be pushed directly")
	}
	if refLower == "refs/replace" || strings.HasPrefix(refLower, "refs/replace/") {
		return errors.New("refs/replace/* pushes are not allowed")
	}
	if refLower == "refs/pull" || strings.HasPrefix(refLower, "refs/pull/") {
		return errors.New("refs/pull/* is managed by FRG and cannot be pushed directly")
	}
	if tag, ok := strings.CutPrefix(u.Ref, TagPrefix); ok {
		return checkTagFold(rules, access, tag, u, caseFold)
	}
	branch, ok := strings.CutPrefix(u.Ref, "refs/heads/")
	if !ok {
		return nil
	}
	r, ok := EffectiveFold(rules, branch, caseFold)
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

func checkTagFold(rules []Rule, access, tag string, u Update, caseFold bool) error {
	r, ok := EffectiveTagFold(rules, tag, caseFold)
	if !ok || (access == PushAdmin && r.AdminBypass) {
		return nil
	}
	do := "create"
	switch {
	case u.New == ZeroSHA:
		if do = "delete"; !r.AllowDelete {
			return fmt.Errorf("tag %s is protected and can't be deleted", tag)
		}
	case u.Old != ZeroSHA:
		if do = "move"; !r.AllowForce {
			return fmt.Errorf("tag %s is protected and can't be moved to another commit", tag)
		}
	}
	switch {
	case r.Push == PushNone:
		return fmt.Errorf("tag %s is protected: nobody may %s it", tag, do)
	case r.Push == PushAdmin && access != PushAdmin:
		return fmt.Errorf("tag %s is protected: only repository admins may %s it", tag, do)
	}
	return nil
}

// Hook environment, set by the server when it runs git receive-pack.
const (
	EnvRules          = "FRG_PROTECT_RULES"
	EnvAccess         = "FRG_PROTECT_ACCESS"
	EnvHint           = "FRG_PROTECT_HINT"     // how to open a pull request instead
	EnvDB             = "FRG_PROTECT_DB"       // SQLite DB path for live protection/authz & signature checks
	EnvRepoID         = "FRG_PROTECT_REPO_ID"  // target repository ID for live pre-receive checks
	EnvActorID        = "FRG_PROTECT_ACTOR_ID" // pushing actor ID for live suspension/access checks
	EnvTokenHash      = "FRG_PROTECT_TOKEN_HASH"
	EnvKeyFingerprint = "FRG_PROTECT_KEY_FINGERPRINT"
	EnvWiki           = "FRG_PROTECT_WIKI"
	EnvGrantSite      = "FRG_PROTECT_GRANT_SITE"
	EnvGrantAdmin     = "FRG_PROTECT_GRANT_ADMIN" // "1" if credential may exercise admin access, "0" otherwise
)

// EnvUpdates names the file the post-receive hook writes a push's ref updates
// to, for the server to read. Before anything moves, the pre-receive hook
// writes the ones that the push wants to the same name with ".pre" added. If
// the server stops meanwhile, it finds both at the next start.
const EnvUpdates = "FRG_PUSH_UPDATES"

// HookEnv is the environment that makes the pre-receive hook enforce rules.
func HookEnv(rules []Rule, access, hint string) []string {
	b, _ := json.Marshal(rules)
	return []string{EnvRules + "=" + string(b), EnvAccess + "=" + access, EnvHint + "=" + hint}
}

// HookScript is the pre-receive hook: it runs the frg binary at exe for
// FRG pushes (enforcing disallowed refs, live access/suspension, and
// branch/tag protection). A repository's own pre-receive hook runs after it.
func HookScript(exe string) string {
	return `#!/bin/sh
# installed by frg: notes what a push wants to change, enforces protection rules
if [ -n "${` + EnvUpdates + `}" ]; then
	cat > "$` + EnvUpdates + `.pre" || exit 1
	exec < "$` + EnvUpdates + `.pre"
fi
if [ -z "$` + EnvUpdates + `" ] && [ -z "${` + EnvRules + `+x}" ] && [ -z "${` + EnvDB + `+x}" ]; then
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
upd="$` + EnvUpdates + `"
cat > "$upd" || exit 1
own="${GIT_DIR:-.}/hooks/post-receive"
if [ -x "$own" ]; then
	unset ` + EnvUpdates + `
	exec "$own" < "$upd"
fi
exit 0
`

// RunHook is `frg hook pre-receive`: it reads "<old> <new> <ref>" lines and
// rejects the whole push if any change breaks a rule. Git runs it inside the
// repository with the pushed objects visible (quarantine environment).
func RunHook(stdin io.Reader, stderr io.Writer) int {
	var rules []Rule
	access := os.Getenv(EnvAccess)
	dbPath := os.Getenv(EnvDB)
	repoIDStr := os.Getenv(EnvRepoID)

	if dbPath != "" || repoIDStr != "" || os.Getenv(EnvUpdates) != "" {
		repoID, err := strconv.ParseInt(repoIDStr, 10, 64)
		if err != nil || repoID <= 0 {
			fmt.Fprintf(stderr, "frg: invalid repository id\n")
			return 1
		}
		actorID, err := strconv.ParseInt(os.Getenv(EnvActorID), 10, 64)
		if err != nil || actorID <= 0 || dbPath == "" {
			fmt.Fprintln(stderr, "frg: missing push identity or database")
			return 1
		}
		cred := pushCredential{siteAdmin: os.Getenv(EnvGrantSite) == "true", tokenHash: os.Getenv(EnvTokenHash), fingerprint: os.Getenv(EnvKeyFingerprint), wiki: os.Getenv(EnvWiki) == "true"}
		liveRules, liveAccess, err := loadLivePushState(dbPath, repoID, actorID, os.Getenv(EnvGrantAdmin) == "1", cred)
		if err != nil {
			fmt.Fprintf(stderr, "frg: ✗ %v\n", err)
			return 1
		}
		rules = liveRules
		access = liveAccess
	} else {
		raw, ok := os.LookupEnv(EnvRules)
		if !ok {
			return 0 // not a protected repository
		}
		if err := json.Unmarshal([]byte(raw), &rules); err != nil {
			fmt.Fprintf(stderr, "frg: invalid protection rules: %v\n", err)
			return 1
		}
	}
	caseFold := IsCaseInsensitiveDir(os.Getenv("GIT_DIR"))
	isAncestor := func(old, new string) bool {
		c := exec.Command("git", "merge-base", "--is-ancestor", old, new)
		c.Env = append(os.Environ(), "GIT_NO_REPLACE_OBJECTS=1")
		return c.Run() == nil
	}
	var kr *sigverify.Keyring
	krLoaded := false
	var krErr error
	loadKeyring := func() (*sigverify.Keyring, error) {
		if !krLoaded {
			krLoaded = true
			kr, krErr = loadKeyringFromDB(dbPath)
		}
		return kr, krErr
	}
	const maxUpdates = 4 << 20
	in, err := io.ReadAll(io.LimitReader(stdin, maxUpdates+1))
	if len(in) > maxUpdates {
		fmt.Fprintln(stderr, "frg: too many ref updates")
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "frg: reading the pushed changes: %v\n", err)
		return 1
	}
	var problems []string
	branches := false // whether a pull request would help
	sc := bufio.NewScanner(bytes.NewReader(in))
	for n := 0; sc.Scan(); n++ {
		// Git separates fields with ASCII spaces. Unicode whitespace may
		// be part of a ref name and must not hide an update from policy.
		f := strings.SplitN(sc.Text(), " ", 3)
		if n >= 4096 || len(f) != 3 || f[0] == "" || f[1] == "" || f[2] == "" || strings.ContainsAny(f[2], " \t\r\x00") {
			fmt.Fprintln(stderr, "frg: invalid or excessive ref updates")
			return 1
		}
		u := Update{Old: f[0], New: f[1], Ref: f[2]}
		err := CheckPushFold(rules, access, u, isAncestor, caseFold)
		if err == nil {
			err = CheckSignedFold(rules, access, u, hookGit, loadKeyring, caseFold)
		}
		if err != nil {
			problems = append(problems, err.Error())
			branches = branches || !strings.HasPrefix(u.Ref, TagPrefix)
		}
	}
	if sc.Err() != nil {
		fmt.Fprintln(stderr, "frg: could not read all ref updates")
		return 1
	}
	if len(problems) == 0 {
		return ownHook(in, stderr)
	}
	fmt.Fprintln(stderr, "")
	for _, p := range problems {
		fmt.Fprintf(stderr, "frg: ✗ %s\n", p)
	}
	if h := os.Getenv(EnvHint); h != "" && branches {
		fmt.Fprintf(stderr, "frg:   push to another branch and open a pull request: %s\n", h)
	}
	fmt.Fprintln(stderr, "")
	return 1
}

// ownHook runs the repository's own pre-receive hook, if it has one.
func ownHook(stdin []byte, stderr io.Writer) int {
	dir := os.Getenv("GIT_DIR")
	if dir == "" {
		dir = "."
	}
	own, err := filepath.Abs(filepath.Join(dir, "hooks", "pre-receive"))
	if err != nil {
		fmt.Fprintf(stderr, "frg: %v\n", err)
		return 1
	}
	if fi, err := os.Stat(own); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return 0
	}
	c := exec.Command(own)
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(stdin), stderr, stderr
	err = c.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit) && exit.ExitCode() > 0:
		return exit.ExitCode()
	}
	fmt.Fprintf(stderr, "frg: the repository's own pre-receive hook: %v\n", err)
	return 1
}
