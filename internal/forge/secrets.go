package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/config"
	"github.com/cooperspencer/frg/internal/protect"
	"github.com/cooperspencer/frg/internal/secretbox"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/rs/zerolog"
)

// CI secrets exist at two levels:
//
//   - repository secrets, managed by repository admins;
//   - owner secrets, belonging to a user or organization and inherited by all
//     of its repositories, managed by that user or the organization's owners.
//
// A repository secret overrides an inherited one with the same name. Values
// are encrypted with AES-256-GCM (see package secretbox) and can never be read
// back through the TUI, CLI or API — only jobs receive them, and only the ones
// they list under `secrets:`.
//
// Anyone with write access can push a branch whose pipeline prints a secret.
// A protected secret is therefore only for runs on branches and tags that a
// writer can't change alone (protect.Rule.Reviewed); JobSecrets decides that
// when a runner takes the job.

const maxSecretSize = 64 << 10

// SecretInfo describes a secret without its value.
type SecretInfo struct {
	Name      string
	UpdatedAt time.Time
	// Owner is set for a secret inherited from the repository's owner.
	Owner string
	// Overridden: an inherited secret shadowed by a repository secret.
	Overridden bool
	// Protected: only for runs on protected branches and tags.
	Protected bool
}

// loadSecretBox picks the secret-encryption key: FRG_SECRET_KEY, then
// secret_key_file, then the data directory's secret.key.
func loadSecretBox(cfg *config.Config, fallback []byte, log zerolog.Logger) (*secretbox.Box, error) {
	keyFile := cfg.SecretKeyFile
	switch {
	case cfg.SecretKey != "":
		return secretbox.New([]byte(cfg.SecretKey))
	case keyFile != "":
		st, err := os.Stat(keyFile)
		if err != nil {
			return nil, fmt.Errorf("secret_key_file: %w (create one with: openssl rand -base64 32 > %s && chmod 600 %s)", err, keyFile, keyFile)
		}
		if st.Mode().Perm()&0o077 != 0 {
			log.Warn().Str("path", keyFile).Str("mode", st.Mode().Perm().String()).Msg("secret key file is readable by other users; chmod 600 it")
		}
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("secret_key_file: %w", err)
		}
		return secretbox.New(b)
	default:
		return secretbox.New(fallback)
	}
}

// migrateSecrets encrypts any plaintext values (from before encryption
// existed) and reports values written with a different key.
func (f *Forge) migrateSecrets(ctx context.Context) error {
	all, err := f.Store.AllSecrets(ctx)
	if err != nil {
		return err
	}
	encrypted, foreign := 0, map[string]int{}
	for _, s := range all {
		if !s.Encrypted {
			if err := f.Store.UpdateSecretValue(ctx, s.Scope, s.Name, f.box.Seal(s.Value, s.Scope.Binding(s.Name)), true); err != nil {
				return err
			}
			encrypted++
			continue
		}
		if kid, _ := secretbox.KeyID(s.Value); kid != f.box.ID() {
			foreign[kid]++
		}
	}
	if encrypted > 0 {
		if err := f.Store.Compact(ctx); err != nil {
			f.Log.Warn().Err(err).Msg("could not compact database after encrypting secrets")
		}
		f.Log.Info().Int("count", encrypted).Str("key", f.box.ID()).Msg("encrypted plaintext CI secrets")
	}
	for kid, n := range foreign {
		f.Log.Error().Int("count", n).Str("their_key", kid).Str("configured_key", f.box.ID()).
			Msg("CI secrets were encrypted with a different key; jobs using them will fail until you restore that key or run `frg admin rekey --old-key-file <path>`")
	}
	return nil
}

// Rekey re-encrypts every secret written with the old key material under the
// configured key. Values already under the configured key are left alone.
func (f *Forge) Rekey(ctx context.Context, oldMaterial []byte) (int, error) {
	old, err := secretbox.New(oldMaterial)
	if err != nil {
		return 0, err
	}
	all, err := f.Store.AllSecrets(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range all {
		if kid, _ := secretbox.KeyID(s.Value); !s.Encrypted || kid != old.ID() || kid == f.box.ID() {
			continue
		}
		pt, err := old.Open(s.Value, s.Scope.Binding(s.Name))
		if err != nil {
			return n, fmt.Errorf("%s: %w", s.Name, err)
		}
		if err := f.Store.UpdateSecretValue(ctx, s.Scope, s.Name, f.box.Seal(pt, s.Scope.Binding(s.Name)), true); err != nil {
			return n, err
		}
		n++
	}
	m, err := f.rekeyMirrors(ctx, old.Open, func(ct string) bool {
		kid, _ := secretbox.KeyID(ct)
		return kid == old.ID() && kid != f.box.ID()
	})
	n += m
	if err != nil {
		return n, err
	}
	k, err := f.rekeySigningKeys(ctx, old.Open, func(ct string) bool {
		kid, _ := secretbox.KeyID(ct)
		return kid == old.ID() && kid != f.box.ID()
	})
	n += k
	if err != nil {
		return n, err
	}
	w, err := f.rekeyWebhooks(ctx, old.Open, func(ct string) bool {
		kid, _ := secretbox.KeyID(ct)
		return kid == old.ID() && kid != f.box.ID()
	})
	n += w
	if err != nil {
		return n, err
	}
	t, err := f.rekeyTOTP(ctx, old)
	n += t
	if err != nil {
		return n, err
	}
	if n > 0 {
		f.Store.Compact(ctx)
	}
	return n, nil
}

// SecretKeyID is the fingerprint of the configured encryption key.
func (f *Forge) SecretKeyID() string { return f.box.ID() }

// ------------------------------------------------------------- permissions

func (f *Forge) canManageRepoSecrets(ctx context.Context, actor *store.User, r *store.Repo) bool {
	return actor.CanWriteScope(store.ScopeAdmin) && f.AccessLevel(ctx, actor, r) >= store.AccessAdmin
}

// CanManageOwnerSecrets: site admins, the user themself, or an org's owners.
func (f *Forge) CanManageOwnerSecrets(ctx context.Context, actor, owner *store.User) bool {
	if !actor.CanWriteScope(store.ScopeAdmin) || owner == nil || !actor.Grant.CoversOwner(owner.Name) {
		return false
	}
	if owner.IsOrg {
		return f.CanManageOrg(ctx, actor, owner)
	}
	return actor.SiteAdmin() || actor.ID == owner.ID
}

func (f *Forge) setSecret(ctx context.Context, sc store.SecretScope, name, value string, protected *bool) error {
	n, err := ci.NormalizeSecretName(name)
	if err != nil {
		return err
	}
	if value == "" {
		return fmt.Errorf("secret value is empty")
	}
	if len(value) > maxSecretSize {
		return fmt.Errorf("secret value too large (max %d KiB)", maxSecretSize>>10)
	}
	return f.Store.SetSecret(ctx, sc, n, f.box.Seal(value, sc.Binding(n)), true, protected)
}

func (f *Forge) protectSecret(ctx context.Context, sc store.SecretScope, name string, on bool) error {
	return noSecret(name, f.Store.ProtectSecret(ctx, sc, secretName(name), on))
}

func secretName(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func noSecret(name string, err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: no secret named %q", ErrNotFound, name)
	}
	return err
}

func (f *Forge) deleteSecret(ctx context.Context, sc store.SecretScope, name string) error {
	return noSecret(name, f.Store.DeleteSecret(ctx, sc, secretName(name)))
}

// ---------------------------------------------------------- repository level

// SetRepoSecret saves a value. protected nil keeps the protection of a secret
// that exists already.
func (f *Forge) SetRepoSecret(ctx context.Context, actor *store.User, r *store.Repo, name, value string, protected *bool) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	if err := f.setSecret(ctx, store.SecretScope{RepoID: r.ID}, name, value, protected); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "secret.repo.set", r.FullName(), "ok", "", "name="+secretName(name)+protection(protected))
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s set secret %s%s", actor.Name, secretName(name), protection(protected)))
	return nil
}

// protection is what an event adds about a secret whose protection was given.
func protection(on *bool) string {
	switch {
	case on == nil:
		return ""
	case *on:
		return " (protected)"
	}
	return " (not protected)"
}

// ProtectRepoSecret changes who gets a secret, but not its value.
func (f *Forge) ProtectRepoSecret(ctx context.Context, actor *store.User, r *store.Repo, name string, on bool) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	if err := f.protectSecret(ctx, store.SecretScope{RepoID: r.ID}, name, on); err != nil {
		return err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s changed secret %s%s", actor.Name, secretName(name), protection(&on)))
	f.audited(ctx, actor, "secret.repo.protect", r.FullName(), "name=%s protected=%v", secretName(name), on)
	return nil
}

func (f *Forge) DeleteRepoSecret(ctx context.Context, actor *store.User, r *store.Repo, name string) error {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return ErrForbidden
	}
	if err := f.deleteSecret(ctx, store.SecretScope{RepoID: r.ID}, name); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "secret.repo.delete", r.FullName(), "ok", "", "name="+secretName(name))
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s removed secret %s", actor.Name, secretName(name)))
	return nil
}

// RepoSecrets lists the repository's own secrets followed by those it
// inherits from its owner.
func (f *Forge) RepoSecrets(ctx context.Context, actor *store.User, r *store.Repo) ([]SecretInfo, error) {
	if !f.canManageRepoSecrets(ctx, actor, r) {
		return nil, ErrForbidden
	}
	own, err := f.Store.Secrets(ctx, store.SecretScope{RepoID: r.ID})
	if err != nil {
		return nil, err
	}
	inherited, err := f.Store.Secrets(ctx, store.SecretScope{OwnerID: r.OwnerID})
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	var out []SecretInfo
	for _, s := range own {
		have[s.Name] = true
		out = append(out, SecretInfo{Name: s.Name, UpdatedAt: s.CreatedAt, Protected: s.Protected})
	}
	for _, s := range inherited {
		out = append(out, SecretInfo{Name: s.Name, UpdatedAt: s.CreatedAt, Owner: r.Owner, Overridden: have[s.Name], Protected: s.Protected})
	}
	return out, nil
}

// --------------------------------------------------------------- owner level

// SetOwnerSecret is SetRepoSecret for a user or organization.
func (f *Forge) SetOwnerSecret(ctx context.Context, actor, owner *store.User, name, value string, protected *bool) error {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return ErrForbidden
	}
	if err := f.setSecret(ctx, store.SecretScope{OwnerID: owner.ID}, name, value, protected); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "secret.owner.set", owner.Name, "ok", "", "name="+secretName(name)+protection(protected))
	return nil
}

// ProtectOwnerSecret is ProtectRepoSecret for a user or organization.
func (f *Forge) ProtectOwnerSecret(ctx context.Context, actor, owner *store.User, name string, on bool) error {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return ErrForbidden
	}
	if err := f.protectSecret(ctx, store.SecretScope{OwnerID: owner.ID}, name, on); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "secret.owner.protect", owner.Name, "ok", "", fmt.Sprintf("name=%s protected=%v", secretName(name), on))
	return nil
}

func (f *Forge) DeleteOwnerSecret(ctx context.Context, actor, owner *store.User, name string) error {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return ErrForbidden
	}
	if err := f.deleteSecret(ctx, store.SecretScope{OwnerID: owner.ID}, name); err != nil {
		return err
	}
	f.AuditEvent(ctx, actor, "secret.owner.delete", owner.Name, "ok", "", "name="+secretName(name))
	return nil
}

func (f *Forge) OwnerSecrets(ctx context.Context, actor, owner *store.User) ([]SecretInfo, error) {
	if !f.CanManageOwnerSecrets(ctx, actor, owner) {
		return nil, ErrForbidden
	}
	ss, err := f.Store.Secrets(ctx, store.SecretScope{OwnerID: owner.ID})
	if err != nil {
		return nil, err
	}
	out := make([]SecretInfo, 0, len(ss))
	for _, s := range ss {
		out = append(out, SecretInfo{Name: s.Name, UpdatedAt: s.CreatedAt, Protected: s.Protected})
	}
	return out, nil
}

// ------------------------------------------------------------------- jobs

// JobSecrets are the secrets of one job.
type JobSecrets struct {
	Values  map[string]string
	Missing []string // listed, but not defined anywhere
	// Withheld are protected secrets the run may not have, and Reason why.
	Withheld []string
	Reason   string
}

// JobSecrets decrypts the named secrets for a job of run in repository r:
// repository secrets first, then the owner's. A secret that exists but cannot
// be decrypted is an error, so the job fails loudly instead of running with an
// empty value. A withheld secret is never replaced by the owner's of the same
// name, which would be a different value.
func (f *Forge) JobSecrets(ctx context.Context, r *store.Repo, run *store.Run, names []string) (*JobSecrets, error) {
	return f.jobSecrets(ctx, r, run, names, 0)
}

func (f *Forge) jobSecrets(ctx context.Context, r *store.Repo, run *store.Run, names []string, envID int64) (*JobSecrets, error) {
	out := &JobSecrets{Values: map[string]string{}}
	if run.IsFork || len(names) == 0 {
		return out, nil
	}
	byName := map[string]store.Secret{}
	scopes := []store.SecretScope{{OwnerID: r.OwnerID}, {RepoID: r.ID}}
	if envID != 0 {
		scopes = append(scopes, store.SecretScope{EnvironmentID: envID})
	}
	for _, sc := range scopes { // environment wins over repo, repo wins over owner
		ss, err := f.Store.Secrets(ctx, sc)
		if err != nil {
			return nil, err
		}
		for _, s := range ss {
			byName[s.Name] = s
		}
	}
	checked := false
	for _, name := range names {
		n := strings.ToUpper(name)
		s, ok := byName[n]
		if !ok {
			out.Missing = append(out.Missing, n)
			continue
		}
		if s.Protected {
			if !checked {
				var err error
				if out.Reason, err = f.notProtected(ctx, r, run); err != nil {
					return nil, err
				}
				checked = true
			}
			if out.Reason != "" {
				out.Withheld = append(out.Withheld, n)
				continue
			}
		}
		v := s.Value
		if s.Encrypted {
			var err error
			if v, err = f.box.Open(s.Value, s.Scope.Binding(s.Name)); err != nil {
				return nil, fmt.Errorf("secret %s: %w", n, err)
			}
		}
		out.Values[n] = v
	}
	sort.Strings(out.Missing)
	sort.Strings(out.Withheld)
	return out, nil
}

// notProtected says why run gets no protected secrets and runners, or nothing
// if it does. It must have started on a protected branch or tag, and still be on one: a
// rerun may come long after the run, and what was pushed before the branch was
// protected could be anyone's.
func (f *Forge) notProtected(ctx context.Context, r *store.Repo, run *store.Run) (string, error) {
	if run.PRNumber > 0 {
		return "pull requests never count as protected", nil
	}
	why, err := f.unprotected(ctx, r, run.Ref, run.SHA)
	if why == "" && err == nil && !run.Protected {
		why = refTitle(run.Ref) + " wasn't protected like this when the run started; start a new run"
	}
	return why, err
}

// onProtected decides it for a run that starts now.
func (f *Forge) onProtected(ctx context.Context, r *store.Repo, ref, sha string) bool {
	why, err := f.unprotected(ctx, r, ref, sha)
	if err != nil {
		f.Log.Error().Err(err).Str("repo", r.FullName()).Str("ref", ref).Msg("checking whether a run is on a protected branch or tag")
	}
	return err == nil && why == ""
}

// unprotected says why sha isn't on a protected branch or tag called ref, or
// nothing if it is.
func (f *Forge) unprotected(ctx context.Context, r *store.Repo, ref, sha string) (string, error) {
	if r.Mirror {
		return "a mirror takes its commits from another server, where the rules here don't apply", nil
	}
	rules, err := f.rules(ctx, r)
	if err != nil {
		return "", err
	}
	var rule protect.Rule
	if tag, ok := strings.CutPrefix(ref, protect.TagPrefix); ok {
		rule, _ = protect.EffectiveTag(rules, tag)
	} else if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		rule, _ = protect.Effective(rules, branch)
	} else {
		return "the run isn't on a branch or tag", nil
	}
	if !rule.Reviewed() {
		return "people with write access can change " + refTitle(ref) + " by themselves; protect it so that only admins push, or changes need an approval", nil
	}
	ok, err := f.Git(r).RefContains(ctx, ref, sha)
	if err != nil {
		return "", err
	}
	if !ok {
		return "commit " + shortSHA(sha) + " isn't on " + refTitle(ref), nil
	}
	return "", nil
}

func refTitle(ref string) string {
	if tag, ok := strings.CutPrefix(ref, protect.TagPrefix); ok {
		return "tag " + tag
	}
	return "branch " + strings.TrimPrefix(ref, "refs/heads/")
}

// NoSecretRefs is what to do if SecretRefs finds none.
const NoSecretRefs = "protect a branch or tags so that only admins push, or changes need an approval"

// SecretRefs names the branches and tags of r whose runs get protected
// secrets, by the patterns of their rules.
func (f *Forge) SecretRefs(ctx context.Context, actor *store.User, r *store.Repo) ([]string, error) {
	rules, err := f.Protections(ctx, actor, r)
	if err != nil || r.Mirror {
		return nil, err
	}
	var out []string
	for _, rule := range rules {
		same := protect.Effective
		if rule.IsTag() {
			same = protect.EffectiveTag
		}
		// other rules may cover the same names and make it stricter
		if all, ok := same(rules, rule.Name()); rule.Reviewed() || ok && all.Reviewed() {
			out = append(out, rule.Title())
		}
	}
	return out, nil
}
