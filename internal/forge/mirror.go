package forge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/frg/internal/logging"
	"github.com/cooperspencer/frg/internal/store"
	gossh "golang.org/x/crypto/ssh"
)

// Mirrors. A pull mirror keeps a repository as a read-only copy of a remote
// (fetched every Interval); push mirrors send a repository's branches and
// tags to remotes after every push (and every Interval, if set). Both copy
// refs/heads and refs/tags exactly, deleting what the source doesn't have.
//
// Remotes are https/http (with an optional username and password or token)
// or ssh (with a deploy key forge generates). Local paths, file:// and
// git's command transports are refused, and so are loopback, private and
// link-local addresses unless explicitly allowed in config, so a mirror
// can't be used to read the server's own files, internal services or cloud
// metadata.

const (
	MirrorPull = "pull"
	MirrorPush = "push"

	MinMirrorInterval     = 10 * time.Minute
	DefaultMirrorInterval = 8 * time.Hour
	mirrorTimeout         = 15 * time.Minute
)

var ErrReadOnlyMirror = errors.New("this repository is a read-only mirror")

// ReadOnlyError explains why a pull mirror can't be changed directly.
func (f *Forge) ReadOnlyError(ctx context.Context, r *store.Repo) error {
	if m, err := f.Store.PullMirror(ctx, r.ID); err == nil {
		return fmt.Errorf("%w of %s: change the original, frg syncs it (or stop mirroring in Settings)", ErrReadOnlyMirror, logging.RedactURL(m.URL))
	}
	return ErrReadOnlyMirror
}

var scpLike = regexp.MustCompile(`^([A-Za-z0-9._-]+@)?([A-Za-z0-9.-]+):([^/].*)$`)

// MirrorRemote is a checked remote URL.
type MirrorRemote struct {
	URL      string // without password
	Scheme   string // https, http, ssh or git
	Host     string // hostname or IP literal (without brackets)
	Port     string // explicit port, if any
	SSH      bool
	Username string // from the URL, if it had one
	Password string // from the URL, if it had one
}

// ParseMirrorURL validates a remote and splits off credentials.
func (f *Forge) ParseMirrorURL(ctx context.Context, raw string) (MirrorRemote, error) {
	raw = strings.TrimSpace(raw)
	var rem MirrorRemote
	var host string
	if raw == "" || strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, " \t\n\r\x00") {
		return rem, fmt.Errorf("invalid remote URL")
	}
	if m := scpLike.FindStringSubmatch(raw); m != nil && !strings.Contains(raw, "://") {
		// git@github.com:owner/repo.git
		rem.URL, rem.Scheme, rem.SSH, host = raw, "ssh", true, m[2]
	} else {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return rem, fmt.Errorf("invalid remote URL %q: use https://host/owner/repo.git or git@host:owner/repo.git", raw)
		}
		switch u.Scheme {
		case "https", "http", "git":
		case "ssh":
			rem.SSH = true
		default:
			return rem, fmt.Errorf("unsupported remote %q: use https, http, ssh or git", u.Scheme)
		}
		if u.User != nil && !rem.SSH {
			rem.Username = u.User.Username()
			rem.Password, _ = u.User.Password()
			u.User = nil
		} else if u.User != nil {
			u.User = url.User(u.User.Username()) // never keep an SSH password
		}
		if strings.Trim(u.Path, "/") == "" {
			return rem, fmt.Errorf("the remote URL needs a repository path")
		}
		rem.URL, rem.Scheme, host, rem.Port = u.String(), u.Scheme, u.Hostname(), u.Port()
	}
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\n\r'\"=\\") {
		return rem, fmt.Errorf("invalid host in remote URL")
	}
	rem.Host = host
	if _, err := f.resolveMirrorIPs(ctx, host); err != nil {
		return rem, err
	}
	return rem, nil
}

var (
	cgnatPrefix    = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix  = netip.MustParsePrefix("0.0.0.0/8")
	reservedV4     = netip.MustParsePrefix("240.0.0.0/4")
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	discardV6      = netip.MustParsePrefix("100::/64")
	sixToFour      = netip.MustParsePrefix("2002::/16") // these two can carry
	teredo         = netip.MustParsePrefix("2001::/32") // any IPv4 address
	ietfV4         = netip.MustParsePrefix("192.0.0.0/24")
	benchmarkV4    = netip.MustParsePrefix("198.18.0.0/15")
)

func (f *Forge) checkMirrorIP(host string, raw net.IP) (netip.Addr, error) {
	addr, ok := netip.AddrFromSlice(raw)
	if !ok {
		return netip.Addr{}, fmt.Errorf("%s resolved to an invalid address", host)
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		thisNetPrefix.Contains(addr) ||
		reservedV4.Contains(addr) ||
		nat64WellKnown.Contains(addr) ||
		nat64Local.Contains(addr) ||
		discardV6.Contains(addr) ||
		sixToFour.Contains(addr) ||
		teredo.Contains(addr) {
		return netip.Addr{}, fmt.Errorf("%s resolves to %s, which mirrors may not use", host, addr)
	}
	if addr.IsLoopback() {
		if !f.Cfg.Mirror.AllowLoopback {
			return netip.Addr{}, fmt.Errorf("%s is this machine (%s); set mirror.allow_loopback to mirror from it", host, addr)
		}
		return addr, nil
	}
	if addr.IsPrivate() || cgnatPrefix.Contains(addr) || ietfV4.Contains(addr) || benchmarkV4.Contains(addr) {
		if !f.Cfg.Mirror.AllowPrivate {
			return netip.Addr{}, fmt.Errorf("%s resolves to a private address (%s); set mirror.allow_private to mirror from it", host, addr)
		}
		return addr, nil
	}
	return addr, nil
}

func (f *Forge) resolveMirrorIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lookup := f.mirrors.lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("can't resolve %s: %v", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("can't resolve %s: no addresses", host)
	}
	addrs := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		addr, err := f.checkMirrorIP(host, ip.IP)
		if err != nil {
			return nil, err
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

func (f *Forge) dialMirror(ctx context.Context, allowedHost, allowedPort, network, target string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, fmt.Errorf("invalid mirror address %q", target)
	}
	if allowedHost != "" && !strings.EqualFold(host, allowedHost) {
		return nil, fmt.Errorf("mirror blocked connection to unexpected host %q", host)
	}
	if allowedPort != "" && port != allowedPort {
		return nil, fmt.Errorf("mirror blocked connection to unexpected port %q", port)
	}
	addrs, err := f.resolveMirrorIPs(ctx, host)
	if err != nil {
		return nil, err
	}
	d := &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range addrs {
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// MirrorOptions are the settings of a new or changed mirror.
type MirrorOptions struct {
	URL      string
	Username string
	Password string // "" keeps the current one when editing
	Interval time.Duration
	RunCI    bool // pull mirrors: run pipelines for synced commits
}

func parseInterval(d time.Duration, direction string) (time.Duration, error) {
	if direction == MirrorPush && d == 0 {
		return 0, nil // only after pushes
	}
	if d == 0 {
		return DefaultMirrorInterval, nil
	}
	if d < MinMirrorInterval || d > 30*24*time.Hour {
		return 0, fmt.Errorf("sync interval must be between 10m and 30d")
	}
	return d, nil
}

// ParseInterval reads "30m", "8h", "1d" (and "" or "0").
func ParseInterval(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil {
			return 0, fmt.Errorf("invalid interval %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid interval %q (e.g. 30m, 8h, 1d)", s)
	}
	return d, nil
}

// FormatInterval writes an interval the way ParseInterval reads it.
func FormatInterval(d time.Duration) string {
	switch {
	case d == 0:
		return "0"
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return fmt.Sprintf("%dm", d/time.Minute)
}

func secretAD(m *store.Mirror, what string) string { return fmt.Sprintf("mirror:%d:%s", m.ID, what) }

// fill applies options to m: URL, credentials, deploy key, interval.
func (f *Forge) fillMirror(ctx context.Context, m *store.Mirror, o MirrorOptions) error {
	rem, err := f.ParseMirrorURL(ctx, o.URL)
	if err != nil {
		return err
	}
	iv, err := parseInterval(o.Interval, m.Direction)
	if err != nil {
		return err
	}
	user, pass := strings.TrimSpace(o.Username), o.Password
	if rem.Username != "" {
		user = rem.Username
	}
	if rem.Password != "" {
		pass = rem.Password
	}
	m.URL, m.Username, m.Interval, m.RunCI = rem.URL, user, iv, o.RunCI && m.Direction == MirrorPull
	if pass != "" {
		m.Secret = f.box.Seal(pass, secretAD(m, "secret"))
	}
	if rem.SSH {
		m.Secret = ""
		if m.SSHKey == "" {
			if err := f.newDeployKey(m); err != nil {
				return err
			}
		}
	} else {
		m.SSHKey, m.SSHPub = "", ""
	}
	return nil
}

func (f *Forge) newDeployKey(m *store.Mirror) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	block, err := gossh.MarshalPrivateKey(priv, "frg mirror")
	if err != nil {
		return err
	}
	sp, err := gossh.NewPublicKey(pub)
	if err != nil {
		return err
	}
	m.SSHKey = f.box.Seal(string(pem.EncodeToMemory(block)), secretAD(m, "ssh"))
	m.SSHPub = strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sp))) + " frg-mirror"
	return nil
}

func (f *Forge) mirrorAdmin(ctx context.Context, actor *store.User, r *store.Repo) error {
	if !f.CanManageRepo(ctx, actor, r) {
		return ErrForbidden
	}
	return nil
}

// CreatePullMirror creates a repository that mirrors a remote. The first
// sync runs in the background right away.
func (f *Forge) CreatePullMirror(ctx context.Context, actor *store.User, owner, name, desc string, private bool, o MirrorOptions) (*store.Repo, error) {
	if actor == nil {
		return nil, ErrForbidden
	}
	if name == "" {
		name = repoNameFromURL(o.URL)
	}
	// check the remote before creating anything
	if _, err := f.ParseMirrorURL(ctx, o.URL); err != nil {
		return nil, err
	}
	if _, err := parseInterval(o.Interval, MirrorPull); err != nil {
		return nil, err
	}
	r, err := f.CreateRepoWith(ctx, actor, owner, name, desc, RepoOptions{Private: private})
	if err != nil {
		return nil, err
	}
	m := &store.Mirror{RepoID: r.ID, Direction: MirrorPull, NextSync: time.Now()}
	if err := f.Store.CreateMirror(ctx, m); err != nil { // the id binds the encrypted values
		f.DeleteRepo(ctx, actor, r)
		return nil, err
	}
	err = f.fillMirror(ctx, m, o)
	if err == nil {
		err = f.Store.UpdateMirror(ctx, m)
	}
	if err != nil {
		f.DeleteRepo(ctx, actor, r)
		return nil, err
	}
	r.Mirror = true
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "repo", fmt.Sprintf("%s created %s as a mirror of %s", actor.Name, r.FullName(), logging.RedactURL(m.URL)))
	f.audited(ctx, actor, "mirror.add", r.FullName(), "direction=%s url=%s", m.Direction, logging.RedactURL(m.URL))
	f.wakeMirrors()
	return r, nil
}

func repoNameFromURL(u string) string {
	u = strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(u), "/"), ".git")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	return u
}

// AddPushMirror makes r push to a remote after every push.
func (f *Forge) AddPushMirror(ctx context.Context, actor *store.User, r *store.Repo, o MirrorOptions) (*store.Mirror, error) {
	if err := f.mirrorAdmin(ctx, actor, r); err != nil {
		return nil, err
	}
	if _, err := f.ParseMirrorURL(ctx, o.URL); err != nil {
		return nil, err
	}
	m := &store.Mirror{RepoID: r.ID, Direction: MirrorPush}
	if err := f.Store.CreateMirror(ctx, m); err != nil {
		return nil, err
	}
	if err := f.fillMirror(ctx, m, o); err != nil {
		f.Store.DeleteMirror(ctx, m.ID)
		return nil, err
	}
	if !f.Git(r).IsEmpty(ctx) && m.SSHPub == "" {
		m.NextSync = time.Now() // push what's there now; SSH waits until the key is added
	}
	if err := f.Store.UpdateMirror(ctx, m); err != nil {
		return nil, err
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", fmt.Sprintf("%s added a push mirror to %s", actor.Name, logging.RedactURL(m.URL)))
	f.audited(ctx, actor, "mirror.add", r.FullName(), "direction=%s url=%s", m.Direction, logging.RedactURL(m.URL))
	f.wakeMirrors()
	return m, nil
}

// Mirrors lists r's mirrors (admins).
func (f *Forge) Mirrors(ctx context.Context, actor *store.User, r *store.Repo) ([]*store.Mirror, error) {
	if err := f.mirrorAdmin(ctx, actor, r); err != nil {
		return nil, err
	}
	return f.Store.RepoMirrors(ctx, r.ID)
}

func (f *Forge) repoMirror(ctx context.Context, actor *store.User, r *store.Repo, id int64) (*store.Mirror, error) {
	if err := f.mirrorAdmin(ctx, actor, r); err != nil {
		return nil, err
	}
	m, err := f.Store.MirrorByID(ctx, id)
	if err != nil || m.RepoID != r.ID {
		return nil, ErrNotFound
	}
	return m, nil
}

// UpdateMirror changes a mirror's remote, credentials or interval.
func (f *Forge) UpdateMirror(ctx context.Context, actor *store.User, r *store.Repo, id int64, o MirrorOptions) error {
	m, err := f.repoMirror(ctx, actor, r, id)
	if err != nil {
		return err
	}
	if o.URL != m.URL {
		m.SSHKey, m.SSHPub = "", "" // a new remote gets a new deploy key
		if o.Password == "" {
			m.Secret = "" // don't send the old token to a new host
		}
	}
	if err := f.fillMirror(ctx, m, o); err != nil {
		return err
	}
	if m.Direction == MirrorPull || !f.Git(r).IsEmpty(ctx) {
		m.NextSync = time.Now()
	}
	if err := f.Store.UpdateMirror(ctx, m); err != nil {
		return err
	}
	f.audited(ctx, actor, "mirror.update", r.FullName(), "id=%d direction=%s url=%s", m.ID, m.Direction, logging.RedactURL(m.URL))
	f.wakeMirrors()
	return nil
}

// RemoveMirror deletes a mirror; removing the pull mirror turns the
// repository into a normal, writable one.
func (f *Forge) RemoveMirror(ctx context.Context, actor *store.User, r *store.Repo, id int64) error {
	m, err := f.repoMirror(ctx, actor, r, id)
	if err != nil {
		return err
	}
	// Cancel and drain any in-flight sync for this mirror BEFORE deleting it /
	// making a pull mirror writable so an active git fetch --prune cannot race
	// and bypass branch protection on the newly writable repository.
	f.cancelMirrorSync(ctx, id)
	if err := f.Store.DeleteMirror(ctx, id); err != nil {
		return err
	}
	redactedURL := logging.RedactURL(m.URL)
	what := "removed the push mirror to " + redactedURL
	if m.Direction == MirrorPull {
		what = "stopped mirroring " + redactedURL + "; the repository is writable now"
	}
	f.Store.RecordEvent(ctx, r.ID, actor.ID, "settings", actor.Name+" "+what)
	f.audited(ctx, actor, "mirror.remove", r.FullName(), "id=%d direction=%s url=%s", id, m.Direction, redactedURL)
	f.Broker.Publish(fmt.Sprintf("repo:%d", r.ID))
	return nil
}

// SyncMirrorNow schedules a sync right away.
func (f *Forge) SyncMirrorNow(ctx context.Context, actor *store.User, r *store.Repo, id int64) error {
	m, err := f.repoMirror(ctx, actor, r, id)
	if err != nil {
		return err
	}
	if r.Archived {
		return errMirrorArchived
	}
	m.NextSync = time.Now()
	if err := f.Store.UpdateMirror(ctx, m); err != nil {
		return err
	}
	f.wakeMirrors()
	return nil
}

// queuePushMirrors runs r's push mirrors soon (after a push).
func (f *Forge) queuePushMirrors(ctx context.Context, r *store.Repo) {
	if n, _ := f.Store.ScheduleMirrors(ctx, r.ID, MirrorPush, time.Now()); n > 0 {
		f.wakeMirrors()
	}
}

// ------------------------------------------------------------------ syncing

type mirrorRunner struct {
	once    sync.Once
	wake    chan struct{}
	sem     chan struct{}
	mu      sync.Mutex
	running map[int64]context.CancelFunc
	done    map[int64]chan struct{}
	lookup  func(ctx context.Context, host string) ([]net.IPAddr, error) // nil = net.DefaultResolver.LookupIPAddr
}

func (f *Forge) mirrorState() *mirrorRunner {
	f.mirrors.once.Do(func() {
		f.mirrors.wake = make(chan struct{}, 1)
		f.mirrors.sem = make(chan struct{}, 2)
		f.mirrors.running = map[int64]context.CancelFunc{}
		f.mirrors.done = map[int64]chan struct{}{}
	})
	return &f.mirrors
}

// cancelMirrorSync cancels any in-flight sync for mirror id and waits briefly
// for it to finish so RemoveMirror cannot race an active pull fetch.
func (f *Forge) cancelMirrorSync(ctx context.Context, id int64) {
	st := f.mirrorState()
	st.mu.Lock()
	cancel := st.running[id]
	ch := st.done[id]
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
}

func (f *Forge) wakeMirrors() {
	select {
	case f.mirrorState().wake <- struct{}{}:
	default:
	}
}

// MirrorLoop syncs due mirrors until ctx ends (two at a time). It sleeps
// until the next scheduled mirror sync (or indefinitely until woken when no
// mirrors are configured) rather than polling on a fixed timer.
func (f *Forge) MirrorLoop(ctx context.Context) {
	st := f.mirrorState()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		due, err := f.Store.DueMirrors(ctx, time.Now())
		if err != nil {
			f.Log.Error().Err(err).Msg("mirrors")
		}
		for _, m := range due {
			st.mu.Lock()
			_, busy := st.running[m.ID]
			st.mu.Unlock()
			if busy {
				continue
			}
			wg.Add(1)
			go func(id int64) {
				defer wg.Done()
				_ = f.SyncMirror(ctx, id)
				f.wakeMirrors()
			}(m.ID)
		}
		var timer *time.Timer
		var timerCh <-chan time.Time
		if next, ok, nerr := f.Store.NextMirrorAt(ctx); nerr != nil {
			f.Log.Error().Err(nerr).Msg("mirrors next")
			timer = time.NewTimer(30 * time.Second)
			timerCh = timer.C
		} else if ok {
			wait := time.Until(next)
			if wait <= 0 {
				wait = time.Second // due mirror is currently running; re-check briefly
			}
			timer = time.NewTimer(wait)
			timerCh = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-st.wake:
			if timer != nil {
				timer.Stop()
			}
		case <-timerCh:
		}
	}
}

// SyncMirror runs one sync now and records the outcome. Concurrent syncs of
// the same mirror are deduplicated and global concurrency is bounded.
func (f *Forge) SyncMirror(ctx context.Context, id int64) error {
	st := f.mirrorState()
	syncCtx, cancel := context.WithTimeout(ctx, mirrorTimeout)
	doneCh := make(chan struct{})
	st.mu.Lock()
	if _, busy := st.running[id]; busy {
		st.mu.Unlock()
		cancel()
		return errors.New("mirror sync is already in progress")
	}
	st.running[id] = cancel
	st.done[id] = doneCh
	st.mu.Unlock()
	defer func() {
		cancel()
		st.mu.Lock()
		delete(st.running, id)
		delete(st.done, id)
		st.mu.Unlock()
		close(doneCh)
	}()

	select {
	case st.sem <- struct{}{}:
		defer func() { <-st.sem }()
	case <-syncCtx.Done():
		return syncCtx.Err()
	}

	m, err := f.Store.MirrorByID(syncCtx, id)
	if err != nil {
		return err
	}
	r, err := f.Store.RepoByID(syncCtx, m.RepoID)
	if err != nil {
		return err
	}
	if r.Archived {
		return errMirrorArchived
	}
	start := time.Now()
	if m.Direction == MirrorPull {
		err = f.pullMirror(syncCtx, r, m)
	} else {
		err = f.pushMirror(syncCtx, r, m)
	}
	var next time.Time
	if m.Interval > 0 {
		next = start.Add(m.Interval)
	}
	redactedURL := logging.RedactURL(m.URL)
	msg := ""
	if err != nil {
		msg = err.Error()
		f.Log.Warn().Str("repo", r.FullName()).Str("remote", redactedURL).Str("direction", m.Direction).Err(err).Msg("mirror sync failed")
		if m.Interval == 0 {
			next = start.Add(time.Hour) // push mirrors without interval: retry hourly
		}
	} else {
		f.Log.Info().Str("repo", r.FullName()).Str("remote", redactedURL).Str("direction", m.Direction).Dur("took", time.Since(start)).Msg("mirror synced")
	}
	// a push may have queued another sync while this one ran: keep it
	if cur, e := f.Store.MirrorByID(context.Background(), id); e == nil && !cur.NextSync.IsZero() && cur.NextSync.After(start) {
		next = cur.NextSync
	}
	f.Store.MirrorResult(context.Background(), id, time.Now(), msg, next)
	f.Broker.Publish(fmt.Sprintf("repo:%d", r.ID))
	return err
}

type gitConfigEntry struct {
	key, val string
}

// cleanMirrorEnv builds a minimal environment for mirror git subprocesses so
// server secrets (FRG_SECRET_KEY) and host proxy/git variables can't leak
// into or bypass mirror isolation.
func cleanMirrorEnv() []string {
	keep := map[string]bool{
		"PATH":          true,
		"HOME":          true,
		"USER":          true,
		"TMPDIR":        true,
		"TEMP":          true,
		"TMP":           true,
		"SSL_CERT_FILE": true,
		"SSL_CERT_DIR":  true,
		"SYSTEMROOT":    true,
		"LANG":          true,
		"TZ":            true,
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && keep[k] {
			env = append(env, kv)
		}
	}
	return env
}

// startMirrorProxy launches an ephemeral localhost HTTP/CONNECT proxy that
// re-validates DNS and enforces host/port/IP SSRF rules at dial time, closing
// the DNS rebinding (TOCTOU) window between Go and git/libcurl.
func (f *Forge) startMirrorProxy(allowedHost, allowedPort string) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", func() {}, err
	}
	var tokBytes [16]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		ln.Close()
		return "", func() {}, err
	}
	tok := hex.EncodeToString(tokBytes[:])
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("frg:"+tok))

	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return f.dialMirror(ctx, allowedHost, allowedPort, network, addr)
		},
		DisableCompression: true,
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := r.Header.Get("Proxy-Authorization")
			if subtle.ConstantTimeCompare([]byte(got), []byte(wantAuth)) != 1 {
				w.Header().Set("Proxy-Authenticate", `Basic realm="frg-mirror"`)
				http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
				return
			}
			if r.Method == http.MethodConnect {
				f.proxyConnect(w, r, allowedHost, allowedPort)
				return
			}
			f.proxyHTTP(w, r, tr)
		}),
	}
	go srv.Serve(ln)
	cleanup := func() {
		srv.Close()
		tr.CloseIdleConnections()
	}
	proxyURL := fmt.Sprintf("http://frg:%s@%s", tok, ln.Addr().String())
	return proxyURL, cleanup, nil
}

func (f *Forge) proxyConnect(w http.ResponseWriter, r *http.Request, allowedHost, allowedPort string) {
	upstream, err := f.dialMirror(r.Context(), allowedHost, allowedPort, "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, buf, err := hj.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		upstream.Close()
		clientConn.Close()
		return
	}
	var clientReader io.Reader = clientConn
	if buf.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(io.LimitReader(buf.Reader, int64(buf.Reader.Buffered())), clientConn)
	}
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(upstream, clientReader)
		if tc, ok := upstream.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		io.Copy(clientConn, upstream)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
	upstream.Close()
	clientConn.Close()
}

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Proxy-Connection":    true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

func stripHopHeaders(h http.Header) {
	for _, c := range h.Values("Connection") {
		for _, field := range strings.Split(c, ",") {
			if field = strings.TrimSpace(field); field != "" {
				h.Del(field)
			}
		}
	}
	for k := range hopByHopHeaders {
		h.Del(k)
	}
}

func (f *Forge) proxyHTTP(w http.ResponseWriter, r *http.Request, tr *http.Transport) {
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "unsupported proxy request", http.StatusBadRequest)
		return
	}
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	stripHopHeaders(outReq.Header)
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		http.Error(w, "mirror redirects are disabled", http.StatusForbidden)
		return
	}
	dst := w.Header()
	for k, vs := range resp.Header {
		if hopByHopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// mirrorGitEnv returns the command environment and effective remote URL for
// talking to m's remote, plus a cleanup function (which closes any temporary
// proxy listener and removes temporary key files).
func (f *Forge) mirrorGitEnv(ctx context.Context, m *store.Mirror, rem MirrorRemote) ([]string, string, func(), error) {
	var cleanups []func()
	cleanup := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	env := append(cleanMirrorEnv(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL="+rem.Scheme,
		"LC_ALL=C",
		"GIT_ASKPASS=true",
		"SSH_ASKPASS=true",
	)
	cfg := []gitConfigEntry{
		{key: "credential.helper", val: ""},      // never use the server's own credentials
		{key: "core.hooksPath", val: os.DevNull}, // never run repository hooks
		{key: "protocol.file.allow", val: "never"},
		{key: "http.followRedirects", val: "false"},
	}
	remoteURL := rem.URL

	switch rem.Scheme {
	case "http", "https":
		port := rem.Port
		if port == "" {
			if rem.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}
		proxyURL, closeProxy, err := f.startMirrorProxy(rem.Host, port)
		if err != nil {
			return nil, "", cleanup, err
		}
		cleanups = append(cleanups, closeProxy)
		cfg = append(cfg, gitConfigEntry{key: "http.proxy", val: proxyURL})
		if m.Secret != "" {
			pass, err := f.box.Open(m.Secret, secretAD(m, "secret"))
			if err != nil {
				cleanup()
				return nil, "", func() {}, fmt.Errorf("can't decrypt the mirror's password: %v", err)
			}
			user := m.Username
			if user == "" {
				user = "git"
			}
			// Scoped strictly to rem.URL and passed in env (not argv).
			cfg = append(cfg, gitConfigEntry{
				key: "http." + rem.URL + ".extraHeader",
				val: "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)),
			})
		}
	case "ssh":
		addrs, err := f.resolveMirrorIPs(ctx, rem.Host)
		if err != nil {
			return nil, "", cleanup, err
		}
		known := f.Cfg.Path("mirrors_known_hosts")
		sshArgs := []string{
			"ssh",
			"-F", "/dev/null",
		}
		if m.SSHKey != "" {
			key, err := f.box.Open(m.SSHKey, secretAD(m, "ssh"))
			if err != nil {
				return nil, "", cleanup, fmt.Errorf("can't decrypt the mirror's deploy key: %v", err)
			}
			dir, err := os.MkdirTemp("", "frg-mirror-")
			if err != nil {
				return nil, "", cleanup, err
			}
			cleanups = append(cleanups, func() { os.RemoveAll(dir) })
			keyFile := filepath.Join(dir, "key")
			if err := os.WriteFile(keyFile, []byte(key), 0o600); err != nil {
				cleanup()
				return nil, "", func() {}, err
			}
			sshArgs = append(sshArgs, "-i", shellQuote(keyFile))
		}
		sshArgs = append(sshArgs,
			"-o", "IdentitiesOnly=yes",
			"-o", "BatchMode=yes",
			"-o", "ConnectTimeout=20",
			"-o", "StrictHostKeyChecking=accept-new",
			"-o", "UserKnownHostsFile="+shellQuote(known),
			"-o", "ProxyCommand=none",
			"-o", "ClearAllForwardings=yes",
			"-o", "ForwardAgent=no",
			"-o", "ForwardX11=no",
			"-o", "HostName="+shellQuote(addrs[0].String()),
			"-o", "HostKeyAlias="+shellQuote(rem.Host),
		)
		env = append(env, "GIT_SSH_COMMAND="+strings.Join(sshArgs, " "))
	case "git":
		addrs, err := f.resolveMirrorIPs(ctx, rem.Host)
		if err != nil {
			return nil, "", cleanup, err
		}
		u, err := url.Parse(rem.URL)
		if err != nil {
			return nil, "", cleanup, err
		}
		if rem.Port != "" {
			u.Host = net.JoinHostPort(addrs[0].String(), rem.Port)
		} else if addrs[0].Is6() {
			u.Host = "[" + addrs[0].String() + "]"
		} else {
			u.Host = addrs[0].String()
		}
		remoteURL = u.String()
	}

	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(cfg)))
	for i, kv := range cfg {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv.key), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv.val))
	}
	return env, remoteURL, cleanup, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (f *Forge) runMirrorCmd(ctx context.Context, m *store.Mirror, r *store.Repo, beforeURL, afterURL []string) (string, error) {
	// re-check the host each time: DNS may have changed since the mirror was set up
	rem, err := f.ParseMirrorURL(ctx, m.URL)
	if err != nil {
		return "", err
	}
	env, remoteURL, cleanup, err := f.mirrorGitEnv(ctx, m, rem)
	defer cleanup()
	if err != nil {
		return "", err
	}
	args := make([]string, 0, 2+len(beforeURL)+2+len(afterURL))
	args = append(args, "--git-dir", f.RepoPath(r))
	args = append(args, beforeURL...)
	args = append(args, "--end-of-options", remoteURL)
	args = append(args, afterURL...)
	return runGit(ctx, env, args)
}

func (f *Forge) runMirrorGit(ctx context.Context, m *store.Mirror, r *store.Repo, args ...string) (string, error) {
	return f.runMirrorCmd(ctx, m, r, args, nil)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, " / ")
	if out == "" {
		return "git failed"
	}
	return out
}

var refspecs = []string{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"}

func (f *Forge) pullMirror(ctx context.Context, r *store.Repo, m *store.Mirror) error {
	g := f.Git(r)
	before, err := g.RefMap(ctx)
	if err != nil {
		return err
	}
	if g.IsEmpty(ctx) {
		// first sync: follow the remote's default branch
		if out, err := f.runMirrorGit(ctx, m, r, "ls-remote", "--symref"); err == nil {
			for _, l := range strings.Split(out, "\n") {
				if b, ok := strings.CutPrefix(l, "ref: refs/heads/"); ok {
					if br, _, ok := strings.Cut(b, "\tHEAD"); ok && br != "" {
						if err := g.SetHead(ctx, br); err == nil {
							r.DefaultBranch = br
							f.Store.SetDefaultBranch(ctx, r.ID, br)
						}
					}
				}
			}
		}
	}
	p, err := f.follow(r, pushInfo{Who: "mirror", NoCI: !m.RunCI, Before: before})
	if err != nil {
		return err
	}
	_, err = f.runMirrorGitFetch(ctx, m, r)
	p.Finish() // a fetch that fails can have changed some refs
	return err
}

// runMirrorGitFetch is `git fetch --prune <url> <refspecs>`.
func (f *Forge) runMirrorGitFetch(ctx context.Context, m *store.Mirror, r *store.Repo) (string, error) {
	return f.runMirrorCmd(ctx, m, r, []string{"fetch", "--prune", "--quiet", "--no-write-fetch-head"}, refspecs)
}

func (f *Forge) pushMirror(ctx context.Context, r *store.Repo, m *store.Mirror) error {
	if f.Git(r).IsEmpty(ctx) {
		return nil
	}
	_, err := f.runMirrorCmd(ctx, m, r, []string{"push", "--prune", "--force", "--quiet", "--no-verify"}, refspecs)
	return err
}

const maxMirrorGitOutput = 4 << 20 // 4 MiB cap on remote git stdout/stderr capture

type limitedMirrorBuf struct {
	buf      bytes.Buffer
	max      int
	exceeded bool
	cancel   context.CancelFunc
}

func (b *limitedMirrorBuf) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.exceeded = true
		if b.cancel != nil {
			b.cancel()
		}
		return 0, errors.New("remote git output exceeded size limit")
	}
	return b.buf.Write(p)
}

func runGit(ctx context.Context, env, args []string) (string, error) {
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := exec.CommandContext(cmdCtx, "git", args...)
	c.Env = env
	out := &limitedMirrorBuf{max: maxMirrorGitOutput, cancel: cancel}
	c.Stdout, c.Stderr = out, out
	err := c.Run()
	text := strings.TrimSpace(out.buf.String())
	if err != nil {
		if out.exceeded {
			return "", errors.New("remote git output exceeded size limit")
		}
		if ctx.Err() != nil {
			return text, fmt.Errorf("timed out after %s", mirrorTimeout)
		}
		return text, fmt.Errorf("%s", lastLines(text, 3))
	}
	return text, nil
}

// rekeyMirrors re-encrypts mirror credentials sealed with old.
func (f *Forge) rekeyMirrors(ctx context.Context, open func(ct, ad string) (string, error), isOld func(ct string) bool) (int, error) {
	ms, err := f.Store.AllMirrors(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range ms {
		changed := false
		for _, fld := range []struct {
			v  *string
			ad string
		}{{&m.Secret, secretAD(m, "secret")}, {&m.SSHKey, secretAD(m, "ssh")}} {
			if *fld.v == "" || !isOld(*fld.v) {
				continue
			}
			pt, err := open(*fld.v, fld.ad)
			if err != nil {
				return n, fmt.Errorf("mirror %d: %w", m.ID, err)
			}
			*fld.v = f.box.Seal(pt, fld.ad)
			changed = true
		}
		if changed {
			if err := f.Store.UpdateMirror(ctx, m); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}
