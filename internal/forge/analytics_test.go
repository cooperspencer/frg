package forge

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

// analyticsDB writes runs and jobs of the past, which the store can't.
func analyticsDB(t testing.TB, f *Forge) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Cfg.DataDir, "frg.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestPipelineAnalytics(t *testing.T) {
	t.Parallel()

	f := newEnvTestForge(t)
	ctx := context.Background()
	admin, _ := f.Store.UserByName(ctx, "admin")
	bob, err := f.Store.CreateUser(ctx, "bob", false, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.CreateRepo(ctx, admin, "admin", "app", "", true)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.CreateRepo(ctx, admin, "admin", "other", "", true)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)
	db := analyticsDB(t, f)
	exec := func(q string, args ...any) int64 {
		t.Helper()
		res, err := db.Exec(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	number := 0
	// a run that was created ago, waited and took so many seconds
	run := func(repo *store.Repo, pipeline, ref string, pr int, status string, ago time.Duration, wait, took int64) int64 {
		t.Helper()
		number++
		at := now.Add(-ago).Unix()
		started, finished := at+wait, at+wait+took
		if took < 0 {
			started, finished = 0, at
		}
		return exec(`INSERT INTO pipeline_runs(repo_id,number,pipeline,file,trigger,ref,sha,pr_number,status,created_at,started_at,finished_at)
			VALUES (?,?,?,'.frg.yml','push',?,'x',?,?,?,?,?)`, repo.ID, number, pipeline, ref, pr, status, at, started, finished)
	}
	job := func(run int64, name, status string, took int64, more string) int64 {
		t.Helper()
		id := exec(`INSERT INTO jobs(run_id,key,name,spec,status,started_at,finished_at) VALUES (?,?,?,'{}',?,1000,?)`, run, name, name, status, 1000+took)
		if more != "" {
			exec(`UPDATE jobs SET `+more+` WHERE id=?`, id)
		}
		return id
	}
	const day, main = 24 * time.Hour, "refs/heads/main"

	a := run(r, "ci", main, 0, "success", time.Hour, 5, 100)
	job(a, "test", "success", 90, "")
	job(a, "lint", "success", 10, "")
	job(a, "skipped", "skipped", 0, "started_at=0, finished_at=0")
	job(a, "deploy", "success", 5000, `trigger_json='{}'`) // waits for another pipeline, without a runner
	// failed, and passed when it was retried automatically: flaky
	b := run(r, "ci", main, 0, "success", 2*time.Hour, 15, 200)
	first := job(b, "test", "failure", 60, "archived=1")
	job(b, "test", "success", 110, "attempt=2, retry_reason='auto', original_id="+itoa(first))
	c := run(r, "ci", main, 0, "failure", day, 25, 30)
	job(c, "test", "failure", 30, "")
	// repeated by hand, passed in the end: its own times mean nothing
	d := run(r, "ci", main, 0, "success", day+time.Hour, 90000, 7)
	first = job(d, "lint", "error", 20, "archived=1")
	job(d, "lint", "success", 30, "attempt=2, retry_reason='retry', original_id="+itoa(first))
	// waited a day for somebody to start a job
	e := run(r, "release", main, 0, "success", 2*day, 1, 86400)
	job(e, "publish", "success", 40, "manual_by='admin'")
	job(run(r, "ci", main, 0, "cancelled", 3*day, 2, 50), "test", "cancelled", 50, "")
	run(r, "ci", main, 0, "error", 3*day, 0, -1) // the pipeline file is broken
	// of a pull request from a fork's main
	job(run(r, "ci", main, 7, "success", 4*day, 1, 300), "test", "success", 300, "")
	// these don't count: too old, still running, of another repository
	job(run(r, "ci", main, 0, "failure", 7*day, 1, 999), "test", "failure", 999, "")
	job(run(r, "ci", main, 0, "running", time.Hour, 1, 999), "test", "running", 999, "")
	job(run(other, "ci", main, 0, "failure", time.Hour, 1, 999), "test", "failure", 999, "")

	get := func(q AnalyticsQuery, limit int) *PipelineAnalytics {
		t.Helper()
		a, err := f.pipelineAnalytics(ctx, admin, r, q, now, limit)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	runText := func(s RunStats) string {
		return strings.Join([]string{itoa(int64(s.Runs)), itoa(int64(s.Passed)), itoa(int64(s.Failed)), itoa(int64(s.Cancelled)),
			s.SuccessRate(), SecondsText(s.Median), SecondsText(s.P95), SecondsText(s.Wait), itoa(s.RunnerSeconds)}, " ")
	}
	jobText := func(s JobStats) string {
		return strings.Join([]string{s.Pipeline, s.Name, itoa(int64(s.Attempts)), itoa(int64(s.Failed)), itoa(int64(s.Flaky)),
			s.FailureRate(), SecondsText(s.Median), SecondsText(s.P95), itoa(s.RunnerSeconds)}, " ")
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}

	x := get(AnalyticsQuery{Days: 7}, 100)
	check("total", runText(x.Total), "8 5 2 1 71% 3m20s 5m00s 5s 740")
	if len(x.Pipelines) != 2 || len(x.Jobs) != 3 || len(x.Daily) != 7 || x.Truncated {
		t.Fatalf("%+v", x)
	}
	check("ci", x.Pipelines[0].Name+" "+runText(x.Pipelines[0].RunStats), "ci 7 4 2 1 67% 3m20s 5m00s 5s 700")
	check("release", x.Pipelines[1].Name+" "+runText(x.Pipelines[1].RunStats), "release 1 1 0 0 100% — — — 40")
	check("most runner time", jobText(x.Jobs[0]), "ci test 5 2 1 40% 1m50s 5m00s 640")
	check("repeated by hand", jobText(x.Jobs[1]), "ci lint 3 1 1 33% 10s 30s 60")
	check("manual job", jobText(x.Jobs[2]), "release publish 1 0 0 0% 40s 40s 40")
	if got := x.Daily[6]; got.Date != "2026-11-26" || got.Passed != 2 || got.Failed != 0 || *got.Median != 100 {
		t.Errorf("today: %+v", got)
	}
	if got := x.Daily[3]; got.Date != "2026-11-23" || got.Passed != 0 || got.Failed != 1 || got.Cancelled != 1 || got.Median != nil {
		t.Errorf("three days ago: %+v", got)
	}
	if got := x.Daily[0]; got != (DayStats{Date: "2026-11-20"}) {
		t.Errorf("first day: %+v", got)
	}

	check("main without the pull request", runText(get(AnalyticsQuery{Days: 7, Ref: "main"}, 100).Total), "7 4 2 1 67% 1m40s 3m20s 5s 440")
	check("one pipeline", runText(get(AnalyticsQuery{Days: 7, Pipeline: "release"}, 100).Total), "1 1 0 0 100% — — — 40")
	check("today", runText(get(AnalyticsQuery{Days: 1}, 100).Total), "2 2 0 0 100% 1m40s 3m20s 5s 270")
	check("30 days", runText(get(AnalyticsQuery{}, 100).Total), "9 5 3 1 63% 3m20s 5m00s 2s 1739")

	x = get(AnalyticsQuery{Days: 7}, 2)
	check("the newest two", runText(x.Total), "2 2 0 0 100% 1m40s 3m20s 5s 270")
	if !x.Truncated || !x.Since.Equal(now.Add(-2*time.Hour)) {
		t.Errorf("limit: %+v", x)
	}
	if x := get(AnalyticsQuery{Days: 7, Pipeline: "nope"}, 100); x.Total.Runs != 0 || x.Pipelines == nil || x.Jobs == nil || x.Total.SuccessRate() != "—" {
		t.Errorf("nothing: %+v", x)
	}
	for _, days := range []int{-1, 366} {
		if _, err := f.PipelineAnalytics(ctx, admin, r, AnalyticsQuery{Days: days}); err == nil {
			t.Errorf("%d days were accepted", days)
		}
	}
	for _, who := range []*store.User{bob, nil} {
		if _, err := f.PipelineAnalytics(ctx, who, r, AnalyticsQuery{}); !errors.Is(err, ErrForbidden) {
			t.Errorf("private repository: %v, want ErrForbidden", err)
		}
	}
}

func TestRate(t *testing.T) {
	for _, c := range []struct {
		n, of int
		want  string
	}{{0, 0, "—"}, {0, 9, "0%"}, {9, 9, "100%"}, {1, 1000, "1%"}, {999, 1000, "99%"}, {2, 3, "67%"}} {
		if got := rate(c.n, c.of); got != c.want {
			t.Errorf("rate(%d, %d) = %s, want %s", c.n, c.of, got, c.want)
		}
	}
}

// BenchmarkPipelineAnalytics: as many runs as count, of ten jobs each, in a
// repository with four times as many older ones.
func BenchmarkPipelineAnalytics(b *testing.B) {
	f, u := benchForge(b)
	ctx := context.Background()
	r, err := f.CreateRepo(ctx, u, "admin", "app", "", false)
	if err != nil {
		b.Fatal(err)
	}
	db := analyticsDB(b, f)
	const all = 5 * maxAnalyticsRuns
	now := time.Now().Unix()
	for _, q := range []string{
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
		 INSERT INTO pipeline_runs(repo_id,number,pipeline,file,trigger,ref,sha,status,created_at,started_at,finished_at)
		 SELECT ?2, i, 'ci', '.frg.yml', 'push', 'refs/heads/main', 'x', iif(i%9=0,'failure','success'), t, t+3, t+200+i%90
		 FROM (SELECT i, ?3-(?1-i)*500 AS t FROM n)`,
		`INSERT INTO jobs(run_id,key,name,spec,status,started_at,finished_at)
		 SELECT r.id, 'job'||k.value, 'job'||k.value, printf('{"x":"%.*c"}',1500,'x'), r.status, r.started_at, r.finished_at-k.value
		 FROM pipeline_runs r, json_each('[0,1,2,3,4,5,6,7,8,9]') k WHERE ?1=?1 AND r.repo_id=?2 AND ?3=?3`,
	} {
		if _, err := db.Exec(q, all, r.ID, now); err != nil {
			b.Fatal(err)
		}
	}
	for _, days := range []int{7, 30, 90} {
		b.Run(itoa(int64(days))+"days", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				a, err := f.PipelineAnalytics(ctx, u, r, AnalyticsQuery{Days: days})
				if err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(a.Total.Runs), "runs")
			}
		})
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
