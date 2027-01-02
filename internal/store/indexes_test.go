package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite "modernc.org/sqlite"
)

// recorder is the SQLite driver, but it remembers the statements it runs.
type recorder struct {
	driver.Driver
	mu      sync.Mutex
	queries []string
}

type recordingConn struct {
	driver.Conn
	r *recorder
}

func (r *recorder) Open(name string) (driver.Conn, error) {
	c, err := r.Driver.Open(name)
	return recordingConn{c, r}, err
}

func (r *recorder) add(q string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, q)
}

func (r *recorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := r.queries
	r.queries = nil
	return q
}

func (c recordingConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.r.add(q)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c recordingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.r.add(q)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c recordingConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
}

var statement = &recorder{Driver: &sqlite.Driver{}}

func init() { sql.Register("sqlite-recorder", statement) }

// recordingStore is an empty store that remembers its statements.
func recordingStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "frg.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite-recorder", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return &Store{db: &writer{DB: db}, read: db}
}

var wholeTable = regexp.MustCompile(`^SCAN (\w+)`)

// TestNoTableScans: what frg looks up all the time doesn't get slower with
// everything else that is in the database.
func TestNoTableScans(t *testing.T) {
	// Not parallel: shares package-level SQL driver statement recorder.
	s := recordingStore(t)
	ctx := context.Background()
	lookups := map[string]func(){
		"new event":             func() { s.RecordEvent(ctx, 1, 1, "push", "x") },
		"events":                func() { s.RepoEvents(ctx, 1, 10) },
		"feed":                  func() { s.FeedIn(ctx, []*Repo{{ID: 1}}, 10) }, // finding a user's repositories reads them all
		"notifications":         func() { s.Notifications(ctx, 1, 10) },
		"issue":                 func() { s.IssueByNumber(ctx, 1, 1) },
		"issues":                func() { s.ListIssues(ctx, 1, IssueFilter{State: "open"}) },
		"comments":              func() { s.Comments(ctx, 1) },
		"PRs of a head branch":  func() { s.OpenPRsForHead(ctx, 1, "x") },
		"PRs of a base branch":  func() { s.OpenPRsForBase(ctx, 1, "x") },
		"recent base PRs":       func() { s.OpenPRsForBaseRecent(ctx, 1, "x", 10) },
		"PR revisions":          func() { s.PRRevisions(ctx, 1) },
		"comment":               func() { s.Comment(ctx, 1, 1) },
		"attachment":            func() { s.Attachment(ctx, "x") },
		"attachments of a repo": func() { s.RepoAttachments(ctx, 1) },
		"attachment space":      func() { s.CheckAttachmentSpace(ctx, 1, 1, 1, AttachmentLimits{RepoBytes: 1}) },
		"unused attachments":    func() { s.UnusedAttachments(ctx, time.Now(), 10) },
		"edit comment": func() {
			s.UpdateComment(ctx, &Comment{ID: 1, IssueID: 1, Body: "x"}, 1)
		},
		"new issue event": func() {
			s.RecordIssueEvent(ctx, IssueEvent{RepoID: 1, ActorID: 1, IssueID: 1, Kind: "comment", Summary: "x", Mentioned: []string{"a", "b"}})
		},
		"newly mentioned":       func() { s.NewlyMentioned(ctx, 1, 1, 1, []string{"a", "b"}) },
		"names of users":        func() { s.UserNames(ctx, []string{"a", "b"}) },
		"watches issue":         func() { s.WatchesIssue(ctx, 1, &Issue{ID: 1, RepoID: 1}) },
		"watch issue":           func() { s.WatchIssue(ctx, 1, 1, true) },
		"issues of an assignee": func() { s.ListIssues(ctx, 1, IssueFilter{Assignee: "a"}) },
		"unassigned issues":     func() { s.ListIssues(ctx, 1, IssueFilter{Unassigned: true, Labels: []string{"x"}}) },
		"assign": func() {
			s.Assign(ctx, &Issue{ID: 1, RepoID: 1}, 1, nil, []*User{{ID: 1}}, func(_, _ []string) string { return "x" })
		},
		"takes part":              func() { s.TakesPart(ctx, 1, 1) },
		"assignees":               func() { s.Assignees(ctx, 1, false) },
		"labels":                  func() { s.IssueLabels(ctx, 1, false) },
		"resolve thread":          func() { s.ResolveThread(ctx, 1, 1, true) },
		"set draft":               func() { s.SetDraft(ctx, 1, true) },
		"auto merge":              func() { s.AutoMerge(ctx, 1) },
		"set auto merge":          func() { s.SetAutoMerge(ctx, &AutoMerge{IssueID: 1, UserID: 1}) },
		"auto merges of a commit": func() { s.AutoMerges(ctx, "a") },
		"auto merge user":         func() { s.AutoMergeUser(ctx, 1, "a") },
		"delete auto merge":       func() { s.DeleteAutoMerge(ctx, 1) },
		"review requests":         func() { s.ReviewRequests(ctx, 1) },
		"reviews wanted":          func() { s.ReviewsWanted(ctx, 1, 10) },
		"withdraw a request":      func() { s.WithdrawReviewRequest(ctx, 1, 1) },
		"suggested reviewers":     func() { s.SuggestedReviewers(ctx, &Repo{ID: 1, OwnerID: 1}, 1, 10) },
		"runs":                    func() { s.Runs(ctx, 1, 10) },
		"runs of a commit":        func() { s.RunsForSHA(ctx, 1, "x") },
		"merge-result runs":       func() { s.RunsForPRMerge(ctx, 1, 1, "x", "y") },
		"merge-result PR head":    func() { s.RunsForPRMergeHead(ctx, 1, 1, "x") },
		"stale merge-result":      func() { s.StaleMergeRuns(ctx, 1, 1, "x", "y") },
		"run of a change":         func() { s.RunByChange(ctx, 1, 1, "push", 0, "x") },
		"active runs":             func() { s.ActiveRunIDs(ctx) },
		"child runs by parent":    func() { s.ChildRunsByParentRun(ctx, 1) },
		"child runs by job":       func() { s.ChildRunsByParentJob(ctx, 1) },
		"active depend childs":    func() { s.ActiveDependChildRunIDs(ctx, 1) },
		"stale trigger jobs":      func() { s.StaleUnlinkedTriggerJobs(ctx, time.Minute) },
		"queued jobs":             func() { s.QueuedJobs(ctx, 10, func(*QueuedJob) bool { return true }) },
		"stale jobs":              func() { s.StaleJobs(ctx, time.Minute) },
		"next delayed job":        func() { s.NextDelayed(ctx) },
		"next pipeline timeout":   func() { s.NextPipelineTimeout(ctx) },
		"resource group busy":     func() { s.ResourceGroupBusy(ctx, 1, "prod", 0) },
		"non-interruptible":       func() { s.RunHasNonInterruptibleRunning(ctx, 1) },
		"concurrency busy":        func() { s.ConcurrencyGroupBusy(ctx, &Run{ID: 2, RepoID: 1, Ref: "refs/heads/main", Group: "g"}) },
		"delay job":               func() { s.DelayJob(ctx, 1, time.Now()) },
		"delay env job":           func() { s.DelayEnvJob(ctx, 1, time.Now()) },
		"release job":             func() { s.ReleaseJob(ctx, 1, 1, "u") },
		"environments":            func() { s.Environments(ctx, 1) },
		"environment":             func() { s.Environment(ctx, 1, "prod") },
		"env busy":                func() { s.EnvironmentBusy(ctx, 1, 2) },
		"env deployments":         func() { s.Deployments(ctx, 1, 1, 50, 100) },
		"repo deployments":        func() { s.Deployments(ctx, 1, 0, 50, 100) },
		"deployment by id":        func() { s.DeploymentByID(ctx, 1) },
		"deployment by job":       func() { s.DeploymentByJob(ctx, 1) },
		"approve deployment": func() {
			s.ApproveDeployment(ctx, &Run{ID: 1, RepoID: 1, SHA: "a"}, 1, Environment{ID: 1, Revision: 1}, &User{ID: 1, Name: "u"})
		},
		"reject deployment": func() { s.RejectDeployment(ctx, 1, 1, &User{ID: 1, Name: "u"}, "no") },
		"deployment approver": func() {
			s.DeploymentApprover(ctx, &Job{ID: 1, Attempt: 1}, &Run{ID: 1, RepoID: 1, SHA: "a"}, Environment{ID: 1, Revision: 1})
		},
		"verify env grant": func() {
			s.VerifyEnvironmentGrant(ctx, &Job{ID: 1, Attempt: 1}, &Run{ID: 1, RepoID: 1, SHA: "a"}, Environment{ID: 1, Revision: 1})
		},
		"jobs":                  func() { s.Jobs(ctx, 1) },
		"job history":           func() { s.JobHistory(ctx, 1) },
		"artifacts":             func() { s.RunArtifacts(ctx, 1) },
		"artifact space":        func() { s.ArtifactUse(ctx, 1, 1) },
		"artifact total":        func() { s.TotalArtifactBytes(ctx) },
		"expired artifacts":     func() { s.ExpiredArtifacts(ctx, time.Now(), 50) },
		"latest successful run": func() { s.LatestSuccessfulRun(ctx, 1, "refs/heads/main", "ci") },
		"latest artifacts":      func() { s.LatestArtifacts(ctx, 1) },
		"deleting artifacts":    func() { s.DeleteJobArtifacts(ctx, 1) },
		"lookup cache": func() {
			s.LookupCache(ctx, 1, []string{"s:protected"}, "linux/amd64", "ph", "k", []string{"k-"}, time.Now())
		},
		"repo caches":                 func() { s.RepoCaches(ctx, 1) },
		"cache usage":                 func() { s.CacheUsage(ctx, 1) },
		"cache total":                 func() { s.TotalCacheBytes(ctx) },
		"expire caches":               func() { s.ExpireCaches(ctx, time.Now(), 50) },
		"runners by owner":            func() { s.RunnersByOwner(ctx, 1) },
		"runners by repo":             func() { s.RunnersByRepo(ctx, 1) },
		"runner by token":             func() { s.RunnerByToken(ctx, "fgr_x") },
		"run reports":                 func() { s.RunReports(ctx, []int64{1, 2}) },
		"base report run":             func() { s.BaseReportRun(ctx, 1, "refs/heads/main", ".frg.yml") },
		"report job ids":              func() { s.ReportJobIDsAfter(ctx, 0, 100) },
		"latest report":               func() { s.LatestReport(ctx, 1) },
		"deleting report":             func() { s.DeleteJobReport(ctx, 1) },
		"rerun":                       func() { s.ResetJobsForRetry(ctx, 1, true) },
		"retry jobs":                  func() { s.RetryJobs(ctx, 1, []int64{1}, RetryManual) },
		"mirrors":                     func() { s.RepoMirrors(ctx, 1) },
		"scheduling mirrors":          func() { s.ScheduleMirrors(ctx, 1, "push", time.Now()) },
		"due mirrors":                 func() { s.DueMirrors(ctx, time.Now()) },
		"next mirror":                 func() { s.NextMirrorAt(ctx) },
		"account by email":            func() { s.AccountByEmail(ctx, "a@example.com") },
		"open counts":                 func() { s.CountOpen(ctx, 1) },
		"enqueue deliveries":          func() { s.EnqueueDeliveries(ctx, 1, 1, "push", "k", "{}") },
		"organizations":               func() { s.UserOrgs(ctx, 1) },
		"SSH keys":                    func() { s.SSHKeys(ctx, 1) },
		"signing in by key":           func() { s.UserAndKeyByFingerprint(ctx, "x") },
		"tokens":                      func() { s.AccessTokens(ctx, 1) },
		"signing in by token":         func() { s.UserByToken(ctx, "x") },
		"oci referrers":               func() { s.Referrers(ctx, 1, "sha256:0", "") },
		"oci referrers type":          func() { s.Referrers(ctx, 1, "sha256:0", "application/vnd.example") },
		"pkg referrers":               func() { s.PackageReferrers(ctx, 1) },
		"owner pkg settings":          func() { s.OwnerPackageSettings(ctx, 1) },
		"total pkg bytes":             func() { s.TotalPackageBytes(ctx) },
		"owner pkg bytes":             func() { s.OwnerPackageBytes(ctx, 1) },
		"owner has blob":              func() { s.OwnerHasBlob(ctx, 1, "sha256:0") },
		"owner blob refcount":         func() { s.OwnerBlobRefCount(ctx, 1, "sha256:0") },
		"lfs locks list":              func() { s.ListLFSLocks(ctx, 1, "", 0, 0, 50) },
		"lfs lock by path":            func() { s.LFSLockByPath(ctx, 1, "a.bin") },
		"lfs lock by id":              func() { s.LFSLockByID(ctx, 1, 1) },
		"lfs lock delete":             func() { s.DeleteLFSLock(ctx, 1, 1) },
		"notif email rcpts":           func() { s.notificationEmailData(ctx, 1) },
		"pkgs by owner type":          func() { s.PackagesByOwnerType(ctx, 1, PkgPyPI) },
		"pkg file by name":            func() { s.FileByFilename(ctx, 1, "a.tgz") },
		"pkg files by ver":            func() { s.FilesByVersion(ctx, 1, "1.0.0") },
		"pkg dist tags":               func() { s.DistTags(ctx, 1) },
		"del dist tag":                func() { s.DeleteDistTag(ctx, 1, "latest") },
		"del dist tags ver":           func() { s.DeleteDistTagsForVersion(ctx, 1, "1.0.0") },
		"external identity":           func() { s.UserByExternalIdentity(ctx, "oidc:sso", "sub-1") },
		"external identities":         func() { s.ExternalIdentities(ctx, 1) },
		"other login method":          func() { s.HasOtherLoginMethod(ctx, 1, 1) },
		"runs of a pull request":      func() { s.RunsForPR(ctx, &Issue{ID: 1, RepoID: 1, Number: 1}, 10) },
		"active runs of a repository": func() { s.ActiveRuns(ctx, 1) },
		"run timings":                 func() { s.RunTimings(ctx, RunFilter{RepoID: 1, Since: time.Now(), Limit: 10}) },
		"run timings of a branch": func() {
			s.RunTimings(ctx, RunFilter{RepoID: 1, Since: time.Now(), Ref: "refs/heads/main", Pipeline: "ci", Limit: 10})
		},
		"job timings":             func() { s.EachJobTiming(ctx, RunFilter{RepoID: 1, Since: time.Now(), Limit: 10}, func(JobTiming) {}) },
		"recent pushes":           func() { s.RecentPushes(ctx, 1, 1, 3) },
		"add recent push":         func() { s.AddRecentPush(ctx, 1, 1, "x") },
		"issues a PR closes":      func() { s.ClosedByPR(ctx, 1) },
		"PRs that close an issue": func() { s.PRsClosing(ctx, 1, 1) },
		"closing by PR":           func() { s.CloseByPR(ctx, 1, IssueLink{ID: 1, Number: 1}) },
		"titles of issues":        func() { s.IssueTitles(ctx, 1, []int64{1, 2}) },
		"runs by number":          func() { s.RunsExist(ctx, 1, []int64{1, 2}) },
		"had a pull request":      func() { s.HadPR(ctx, 1, "x", "y") },
		"consume oidc state":      func() { s.ConsumeOIDCState(ctx, "state-1") },
		"create oidc state": func() {
			s.CreateOIDCState(ctx, "state-2", OIDCState{Provider: "sso", Nonce: "n", CodeVerifier: "v", NextURL: "/", ExpiresAt: time.Now().Add(time.Minute)})
		},
	}
	// a repository to have an event in, or that stops half way
	if _, err := s.db.Exec(`INSERT INTO users(id,name,created_at) VALUES (1,'u',0); INSERT INTO repos(id,owner_id,name,created_at,updated_at) VALUES (1,1,'r',0,0)`); err != nil {
		t.Fatal(err)
	}
	statement.take()
	for name, lookup := range lookups {
		lookup()
		qs := statement.take()
		if len(qs) == 0 {
			t.Errorf("%s: no statement", name)
		}
		for _, q := range qs {
			for _, step := range plan(t, s, q) {
				if wholeTable.MatchString(step) && !strings.Contains(step, "CONSTANT ROW") {
					t.Errorf("%s: %s in\n%s", name, step, q)
				}
			}
		}
	}
}

func plan(t *testing.T, s *Store, q string) []string {
	t.Helper()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+q, make([]any, strings.Count(q, "?"))...)
	if err != nil {
		t.Fatalf("%v in\n%s", err, q)
	}
	defer rows.Close()
	defer statement.take()
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return steps
}

// TestDeletingIsIndexed: with a repository, thousands of these are deleted. For
// each, SQLite looks for rows that refer to it, which mustn't mean reading a
// whole table. Query plans don't show that.
func TestDeletingIsIndexed(t *testing.T) {
	t.Parallel()

	s := recordingStore(t)
	many := []string{"events", "issues", "pipeline_runs", "jobs"}
	list := func(q string, n int) [][]string {
		t.Helper()
		rows, err := s.db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out [][]string
		for rows.Next() {
			vals, ptrs := make([]sql.NullString, n), make([]any, n)
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			row := make([]string, n)
			for i, v := range vals {
				row[i] = v.String
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// the first column of each key and index that covers all rows
	leading := map[string]bool{}
	for _, r := range list(`SELECT m.name, i.name FROM sqlite_master m, pragma_table_info(m.name) i WHERE m.type='table' AND i.pk=1`, 2) {
		leading[r[0]+"."+r[1]] = true
	}
	for _, r := range list(`SELECT m.name, c.name FROM sqlite_master m, pragma_index_list(m.name) i, pragma_index_info(i.name) c
		WHERE m.type='table' AND i.partial=0 AND c.seqno=0`, 2) {
		leading[r[0]+"."+r[1]] = true
	}
	checked := 0
	for _, r := range list(`SELECT m.name, f."from", f."table" FROM sqlite_master m, pragma_foreign_key_list(m.name) f WHERE m.type='table'`, 3) {
		table, column, parent := r[0], r[1], r[2]
		if !slices.Contains(many, parent) || table == "ref_changes" { // that one is almost always empty
			continue
		}
		checked++
		if !leading[table+"."+column] {
			t.Errorf("%s has no index on %s, which refers to %s", table, column, parent)
		}
	}
	if checked < 5 {
		t.Errorf("only %d references found", checked)
	}
}
