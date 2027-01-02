package web

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/heatmap"
	"github.com/cooperspencer/frg/internal/sigverify"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
	"github.com/cooperspencer/frg/internal/webui"
)

// ---------------------------------------------------------------- DTOs

type userDTO struct {
	Name               string    `json:"name"`
	FullName           string    `json:"full_name"`
	Email              string    `json:"email,omitempty"`
	EmailNotifications *bool     `json:"email_notifications,omitempty"`
	Admin              bool      `json:"admin"`
	Org                bool      `json:"org"`
	Created            time.Time `json:"created_at"`
}

func toUser(u *store.User, self bool) userDTO {
	d := userDTO{Name: u.Name, FullName: u.FullName, Admin: u.IsAdmin, Org: u.IsOrg, Created: u.CreatedAt}
	if self {
		d.Email = u.Email
		if !u.IsOrg {
			v := u.EmailNotifications
			d.EmailNotifications = &v
		}
	}
	return d
}

type repoDTO struct {
	FullName         string            `json:"full_name"`
	Owner            string            `json:"owner"`
	Name             string            `json:"name"`
	Description      string            `json:"description"`
	Private          bool              `json:"private"`
	DefaultBranch    string            `json:"default_branch"`
	ForkOf           string            `json:"fork_of,omitempty"`
	LFS              bool              `json:"lfs"`
	KeepLogDays      int               `json:"keep_log_days"`
	KeepArtifactDays int               `json:"keep_artifact_days"`
	Artifacts        *artifactUsageDTO `json:"artifacts,omitempty"` // only for a single repository
	Mirror           bool              `json:"mirror"`
	Archived         bool              `json:"archived"`
	OwnerOrg         bool              `json:"owner_org"`
	SSHURL           string            `json:"ssh_url,omitempty"`
	HTTPURL          string            `json:"http_url"`
	HasWiki          bool              `json:"has_wiki"`
	WikiSSHURL       string            `json:"wiki_ssh_url,omitempty"`
	WikiHTTPURL      string            `json:"wiki_http_url,omitempty"`
	Created          time.Time         `json:"created_at"`
	Updated          time.Time         `json:"updated_at"`
}

type artifactUsageDTO struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
	Limit int64 `json:"limit_bytes"` // 0 = no limit
}

// toRepo describes r to u. Only authenticated callers learn the SSH address.
func (s *Server) toRepo(r *store.Repo, u *store.User) repoDTO {
	d := repoDTO{FullName: r.FullName(), Owner: r.Owner, Name: r.Name, Description: r.Description, Private: r.Private,
		DefaultBranch: r.DefaultBranch, ForkOf: r.ForkOfName, LFS: r.LFS, KeepLogDays: r.KeepLogDays, KeepArtifactDays: r.KeepArtifactDays, Mirror: r.Mirror, Archived: r.Archived, OwnerOrg: r.OwnerIsOrg,
		HTTPURL: s.F.Cfg.HTTPCloneURL(r.FullName()), Created: r.CreatedAt, Updated: r.UpdatedAt}
	// Do not disclose a private parent repository's name on a public fork to callers without read access.
	if r.ForkOf != 0 && d.ForkOf != "" {
		if parent, err := s.F.Store.RepoByID(context.Background(), r.ForkOf); err == nil && parent.Private {
			if s.F.AccessLevel(context.Background(), u, parent) < store.AccessRead {
				d.ForkOf = ""
			}
		}
	}
	if s.F.HasWiki(r) {
		d.HasWiki, d.WikiHTTPURL = true, s.F.Cfg.HTTPCloneURL(r.FullName()+".wiki")
	}
	if u != nil {
		d.SSHURL = s.F.Cfg.SSHCloneURL(r.FullName())
		if d.HasWiki {
			d.WikiSSHURL = s.F.Cfg.SSHCloneURL(r.FullName() + ".wiki")
		}
	}
	return d
}

// pageBounds applies ?page= (from 1) and ?limit= to n items: it returns the
// slice bounds and sets X-Total-Count. Without limit everything is returned.
func pageBounds(w http.ResponseWriter, r *http.Request, n int) (from, to int, err error) {
	w.Header().Set("X-Total-Count", strconv.Itoa(n))
	q := r.URL.Query()
	if q.Get("limit") == "" && q.Get("page") == "" {
		return 0, n, nil
	}
	limit, page := 50, 1
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 1000 {
			return 0, 0, fmt.Errorf("limit must be 1…1000")
		}
	}
	if v := q.Get("page"); v != "" {
		if page, err = strconv.Atoi(v); err != nil || page < 1 {
			return 0, 0, fmt.Errorf("page must be 1 or more")
		}
	}
	if page-1 > n/limit {
		return n, n, nil
	}
	from = min((page-1)*limit, n)
	return from, min(from+limit, n), nil
}

type issueDTO struct {
	Number    int64     `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	Author    string    `json:"author"`
	Labels    []string  `json:"labels"`
	Assignees []string  `json:"assignees"`
	Comments  int       `json:"comments"`
	Created   time.Time `json:"created_at"`
	Updated   time.Time `json:"updated_at"`
	PR        *prDTO    `json:"pull_request,omitempty"`
}

type prDTO struct {
	HeadRepo   string `json:"head_repo"`
	HeadBranch string `json:"head_branch"`
	BaseBranch string `json:"base_branch"`
	HeadSHA    string `json:"head_sha"`
	MergeSHA   string `json:"merge_sha,omitempty"`
	MergedBy   string `json:"merged_by,omitempty"`
	Draft      bool   `json:"draft"` // open, but can't be merged
}

func toIssue(i *store.Issue) issueDTO {
	d := issueDTO{Number: i.Number, Title: i.Title, Body: i.Body, State: i.State, Author: i.Author, Labels: i.Labels,
		Comments: i.Comments, Created: i.CreatedAt, Updated: i.UpdatedAt}
	if d.Labels == nil {
		d.Labels = []string{}
	}
	if d.Assignees = i.Assignees; d.Assignees == nil {
		d.Assignees = []string{}
	}
	if i.PR != nil {
		d.PR = &prDTO{i.PR.HeadRepo, i.PR.HeadBranch, i.PR.BaseBranch, i.PR.HeadSHA, i.PR.MergeSHA, i.PR.MergedBy, i.PR.Draft}
	}
	return d
}

type runDTO struct {
	Number           int64                        `json:"number"`
	Pipeline         string                       `json:"pipeline"`
	File             string                       `json:"file"`
	Trigger          string                       `json:"trigger"`
	Ref              string                       `json:"ref"`
	SHA              string                       `json:"sha"`
	HeadSHA          string                       `json:"head_sha,omitempty"`
	BaseSHA          string                       `json:"base_sha,omitempty"`
	MergeResult      bool                         `json:"merge_result,omitempty"`
	PR               int64                        `json:"pr_number,omitempty"`
	Actor            string                       `json:"actor,omitempty"`
	Status           string                       `json:"status"`
	Error            string                       `json:"error,omitempty"`
	Warnings         []string                     `json:"warnings,omitempty"`
	ConcurrencyGroup string                       `json:"concurrency_group,omitempty"`
	Supersede        bool                         `json:"supersede,omitempty"`
	CancelReason     string                       `json:"cancel_reason,omitempty"`
	CancelledBy      string                       `json:"cancelled_by,omitempty"`
	TimeoutAt        *time.Time                   `json:"timeout_at,omitempty"`
	Depth            int                          `json:"depth,omitempty"`
	Inputs           map[string]string            `json:"inputs,omitempty"`
	ParentRunID      int64                        `json:"parent_run_id,omitempty"`
	ParentRepo       string                       `json:"parent_repo,omitempty"`
	ParentRunNumber  int64                        `json:"parent_run_number,omitempty"`
	Created          time.Time                    `json:"created_at"`
	Started          *time.Time                   `json:"started_at,omitempty"`
	Finished         *time.Time                   `json:"finished_at,omitempty"`
	History          []jobDTO                     `json:"previous_attempts,omitempty"`
	Jobs             []jobDTO                     `json:"jobs,omitempty"`
	ReportSummary    *forge.PipelineReportSummary `json:"report_summary,omitempty"`
	Reports          []jobReportDTO               `json:"reports,omitempty"`
}

type jobReportDTO struct {
	Run           int64                `json:"run"`
	Pipeline      string               `json:"pipeline"`
	JobID         int64                `json:"job_id"`
	Job           string               `json:"job"`
	HasTests      bool                 `json:"has_tests,omitempty"`
	Tests         int                  `json:"tests"`
	Passed        int                  `json:"passed"`
	Failed        int                  `json:"failed"`
	Skipped       int                  `json:"skipped"`
	TestDelta     *forge.TestDelta     `json:"test_delta,omitempty"`
	Coverage      *float64             `json:"coverage,omitempty"`
	CoverageDelta *float64             `json:"coverage_delta,omitempty"`
	Covered       int64                `json:"covered,omitempty"`
	Lines         int64                `json:"lines,omitempty"`
	BaseCovered   int64                `json:"base_covered,omitempty"`
	BaseLines     int64                `json:"base_lines,omitempty"`
	Failures      []ci.TestFailure     `json:"failures,omitempty"`
	Security      *ci.SecurityReport   `json:"security,omitempty"`
	SecurityDelta *forge.SecurityDelta `json:"security_delta,omitempty"`
	Secrets       *ci.SecretReport     `json:"secrets,omitempty"`
	SecretDelta   *forge.SecretDelta   `json:"secret_delta,omitempty"`
	SBOM          *ci.SBOMReport       `json:"sbom,omitempty"`
	SBOMDelta     *forge.SBOMDelta     `json:"sbom_delta,omitempty"`
	Problems      []string             `json:"problems,omitempty"`
	Summary       string               `json:"summary"`
}

func toJobReports(in []*forge.JobReport) []jobReportDTO {
	out := make([]jobReportDTO, 0, len(in))
	for _, r := range in {
		dto := jobReportDTO{
			JobID:         r.JobID,
			Job:           r.Job,
			HasTests:      r.HasTests,
			Tests:         r.Tests,
			Passed:        r.Passed(),
			Failed:        r.Failed,
			Skipped:       r.Skipped,
			TestDelta:     r.BaseTests,
			Covered:       r.Covered,
			Lines:         r.Lines,
			BaseCovered:   r.BaseCovered,
			BaseLines:     r.BaseLines,
			Failures:      r.Failures,
			Security:      r.Security,
			SecurityDelta: r.BaseSecurity,
			Secrets:       r.Secrets,
			SecretDelta:   r.BaseSecrets,
			SBOM:          r.SBOM,
			SBOMDelta:     r.BaseSBOM,
			Problems:      r.Problems,
			Summary:       r.Summary(),
		}
		if r.Run != nil {
			dto.Run = r.Run.Number
			dto.Pipeline = r.Run.Pipeline
		}
		if cov, ok := r.Coverage(); ok {
			dto.Coverage = &cov
		}
		if delta, ok := r.CoverageChange(); ok {
			dto.CoverageDelta = &delta
		}
		out = append(out, dto)
	}
	return out
}

type childRunDTO struct {
	RunID    int64  `json:"run_id"`
	Repo     string `json:"repo"`
	Number   int64  `json:"number"`
	Pipeline string `json:"pipeline"`
	Status   string `json:"status"`
}

type jobDTO struct {
	ID             int64             `json:"id"`
	Key            string            `json:"key"`
	Name           string            `json:"name"`
	Stage          string            `json:"stage,omitempty"`
	Status         string            `json:"status"`
	Runner         string            `json:"runner,omitempty"`
	Labels         []string          `json:"labels,omitempty"`
	ExitCode       int               `json:"exit_code"`
	FailureReason  string            `json:"failure_reason,omitempty"`
	AllowFailure   bool              `json:"allow_failure,omitempty"`
	CancelReq      bool              `json:"cancel_requested,omitempty"`
	Interruptible  bool              `json:"interruptible"`
	ResourceGroup  string            `json:"resource_group,omitempty"`
	Matrix         map[string]string `json:"matrix,omitempty"`
	ParallelIndex  int               `json:"parallel_index,omitempty"`
	ParallelTotal  int               `json:"parallel_total,omitempty"`
	Attempt        int               `json:"attempt"`
	RetryReason    string            `json:"retry_reason,omitempty"`
	ManualBy       string            `json:"manual_by,omitempty"`
	Environment    string            `json:"environment,omitempty"`
	EnvironmentURL string            `json:"environment_url,omitempty"`
	ApprovedBy     string            `json:"approved_by,omitempty"`
	ApprovedAt     *time.Time        `json:"approved_at,omitempty"`
	DueAt          *time.Time        `json:"due_at,omitempty"`
	Needs          []string          `json:"needs,omitempty"`
	ChildRunID     int64             `json:"child_run_id,omitempty"`
	ChildRepo      string            `json:"child_repo,omitempty"`
	ChildRunNumber int64             `json:"child_run_number,omitempty"`
	ChildStatus    string            `json:"child_status,omitempty"`
	ChildRuns      []childRunDTO     `json:"child_runs,omitempty"`
	Started        *time.Time        `json:"started_at,omitempty"`
	Finished       *time.Time        `json:"finished_at,omitempty"`
	Waiting        string            `json:"waiting,omitempty"` // queued, review, manual or delayed: what for
}

func optTime(t time.Time) *time.Time {
	if t.Unix() <= 0 {
		return nil
	}
	return &t
}

func toRun(r *store.Run) runDTO {
	var inputs map[string]string
	if r.InputsJSON != "" {
		_ = json.Unmarshal([]byte(r.InputsJSON), &inputs)
	}
	return runDTO{Number: r.Number, Pipeline: r.Pipeline, File: r.File, Trigger: r.Trigger, Ref: r.Ref, SHA: r.SHA,
		HeadSHA: r.HeadSHA, BaseSHA: r.BaseSHA, MergeResult: r.IsMergeResult(), PR: r.PRNumber,
		Actor: r.Actor, Status: r.Status, Error: r.Error, Warnings: r.Warnings,
		ConcurrencyGroup: r.Group, Supersede: r.Supersede, CancelReason: r.CancelReason, CancelledBy: r.CancelledBy,
		TimeoutAt: optTime(r.TimeoutAt), Depth: r.Depth, Inputs: inputs,
		Created: r.CreatedAt, Started: optTime(r.StartedAt), Finished: optTime(r.FinishedAt)}
}

func toJob(j *store.Job) jobDTO {
	dto := jobDTO{ID: j.ID, Key: j.Key, Name: j.Name, Stage: j.Stage, Status: j.Status, Runner: j.Runner, Labels: j.Labels,
		ExitCode: j.ExitCode, FailureReason: j.FailureReason, AllowFailure: j.AllowFailure, CancelReq: j.CancelReq,
		Interruptible: j.Interruptible, ResourceGroup: j.ResourceGroup, Attempt: j.Attempt,
		RetryReason: j.RetryReason, ManualBy: j.ManualBy, Environment: j.Environment, EnvironmentURL: j.EnvironmentURL,
		ApprovedBy: j.ApprovedBy, ApprovedAt: optTime(j.ApprovedAt), DueAt: optTime(j.DueAt), Needs: j.Needs,
		Started: optTime(j.StartedAt), Finished: optTime(j.FinishedAt)}
	if j.Spec != "" {
		var meta struct {
			Matrix        map[string]string `json:"matrix"`
			ParallelIndex int               `json:"parallel_index"`
			ParallelTotal int               `json:"parallel_total"`
		}
		if json.Unmarshal([]byte(j.Spec), &meta) == nil {
			dto.Matrix = meta.Matrix
			dto.ParallelIndex = meta.ParallelIndex
			dto.ParallelTotal = meta.ParallelTotal
		}
	}
	return dto
}

// ---------------------------------------------------------------- routes

func (s *Server) apiRoutes(mux *http.ServeMux) {
	h := func(pattern, scopes string, fn apiFunc) { mux.HandleFunc(pattern, s.api(scopes, fn)) }
	const R = "/api/v1/repos/{owner}/{repo}"

	h("DELETE "+R+"/branches/{name...}", "code:write", s.deleteNamed(s.F.DeleteBranch))
	h("DELETE "+R+"/tags/{name...}", "code:write", s.deleteNamed(s.F.DeleteTag))
	h("GET "+R+"/releases/{name...}", "code:read", s.getRelease)
	h("PATCH "+R+"/releases/{name...}", "code:write", s.updateRelease)
	h("DELETE "+R+"/releases/{name...}", "code:write", s.deleteRelease)
	h("GET "+R+"/ci/lint", "code:read ci:read", s.lintPipelines)
	h("POST "+R+"/ci/lint", "code:read ci:read", s.lintRawPipeline)
	h("POST "+R+"/ci/plan", "code:read ci:read", s.planPipelines)
	h("GET "+R+"/ci/schedules", "ci:read", s.repoSchedules)
	h("GET /api/v1/ci/queue", "ci:read", s.activeQueue)
	h("PUT "+R+"/issues/{n}/watch", "issues:write", s.watchIssue)
	h("DELETE "+R+"/issues/{n}/watch", "issues:write", s.watchIssue)
	h("PUT "+R+"/pulls/{n}/watch", "issues:write", s.watchIssue)
	h("DELETE "+R+"/pulls/{n}/watch", "issues:write", s.watchIssue)
	h("PUT "+R+"/watch", "issues:write", s.watchRepo)
	h("DELETE "+R+"/watch", "issues:write", s.watchRepo)
	h("POST /api/v1/notifications/read", "issues:write", s.readNotifications)
	h("POST /api/v1/users", "site-admin", s.manageSite)
	h("DELETE /api/v1/users/{name}", "site-admin", s.manageSite)
	h("POST /api/v1/users/{name}/suspend", "site-admin", s.suspendUserAPI(true))
	h("POST /api/v1/users/{name}/unsuspend", "site-admin", s.suspendUserAPI(false))
	h("POST /api/v1/users/{name}/revoke-sessions", "site-admin", s.revokeUserSessionsAPI)
	h("POST /api/v1/users/{name}/revoke-tokens", "site-admin", s.revokeUserTokensAPI)
	h("GET /api/v1/admin/audit-logs", "site-admin", s.listAuditLogsAPI)
	h("DELETE /api/v1/runners/{runner}", "site-admin", s.manageSite)
	h("GET /api/v1/orgs/{org}/members", "admin", s.members)
	h("PUT /api/v1/orgs/{org}/members/{user}", "admin", s.members)
	h("DELETE /api/v1/orgs/{org}/members/{user}", "admin", s.members)
	h("GET /api/v1/user/ssh-keys", "admin", s.sshKeys)
	h("POST /api/v1/user/ssh-keys", "admin", s.sshKeys)
	h("PATCH /api/v1/user/ssh-keys/{id}", "admin", s.sshKeys)
	h("DELETE /api/v1/user/ssh-keys/{id}", "admin", s.sshKeys)

	h("GET /api/v1/user", "", s.getSelf)
	h("PATCH /api/v1/user", "admin", s.patchSelf)
	h("GET /api/v1/user/gpg-keys", "", s.listSelfGPGKeys)
	h("POST /api/v1/user/gpg-keys", "admin", s.addSelfGPGKey)
	h("DELETE /api/v1/user/gpg-keys/{id}", "admin", s.deleteSelfGPGKey)
	h("GET /api/v1/users/{name}", "", s.getUser)
	h("GET /api/v1/users/{name}/gpg-keys", "", s.listUserGPGKeys)
	h("PATCH /api/v1/users/{name}", "admin", s.patchUser)
	h("GET /api/v1/users/{name}/heatmap", "code:read", s.getHeatmap)
	h("GET /api/v1/users/{name}/secrets", "admin", s.listOwnerSecrets)
	h("PUT /api/v1/users/{name}/secrets/{secret}", "admin", s.putOwnerSecret)
	h("DELETE /api/v1/users/{name}/secrets/{secret}", "admin", s.deleteOwnerSecret)
	h("GET /api/v1/users/{name}/variables", "admin", s.listOwnerVariables)
	h("PUT /api/v1/users/{name}/variables/{variable}", "admin", s.putOwnerVariable)
	h("DELETE /api/v1/users/{name}/variables/{variable}", "admin", s.deleteOwnerVariable)
	h("GET /api/v1/search/code", "code:read", s.searchCode)
	h("GET /api/v1/user/orgs", "", s.listOrgs)
	h("POST /api/v1/orgs", "admin", s.createOrg)
	h("GET /api/v1/repos", "", s.listRepos)
	h("POST /api/v1/repos", "admin", s.createRepo)
	h("GET "+R, "", s.getRepo)
	h("PATCH "+R, "admin", s.patchRepo)
	h("DELETE "+R, "admin", s.deleteRepo)
	h("POST "+R+"/forks", "admin code:read", s.forkRepo)
	h("POST "+R+"/transfer", "admin", s.transferRepo)
	h("GET "+R+"/branches", "code:read", s.listRefs(false))
	h("POST "+R+"/branches", "code:write", s.createRef(false))
	h("GET "+R+"/tags", "code:read", s.listRefs(true))
	h("POST "+R+"/tags", "code:write", s.createRef(true))
	h("GET "+R+"/commits", "code:read", s.listCommits)
	h("GET "+R+"/commits/{sha}", "code:read", s.getCommit)
	h("POST "+R+"/commits/{sha}/revert", "code:write", s.applyChange(false, false))
	h("POST "+R+"/commits/{sha}/cherry-pick", "code:write", s.applyChange(false, true))
	h("GET "+R+"/tree", "code:read", s.getTree)
	h("GET "+R+"/raw", "code:read", s.getRaw)
	h("GET "+R+"/blame", "code:read", s.getBlame)
	h("GET "+R+"/archive", "code:read", s.getArchive)
	h("PUT "+R+"/contents/{path...}", "code:write", s.putFile)
	h("DELETE "+R+"/contents/{path...}", "code:write", s.deleteFileAPI)
	h("GET "+R+"/languages", "code:read", s.getLanguages)
	h("GET "+R+"/collaborators", "admin", s.listCollabs)
	h("PUT "+R+"/collaborators/{user}", "admin", s.putCollab)
	h("DELETE "+R+"/collaborators/{user}", "admin", s.deleteCollab)
	h("GET "+R+"/events", "code:read", s.listEvents)

	h("GET "+R+"/issues", "issues:read", s.listIssues(false))
	h("POST "+R+"/issues", "issues:write", s.createIssue)
	h("GET "+R+"/issue-templates", "issues:read", s.issueTemplates)
	h("GET "+R+"/issues/{n}", "issues:read", s.getIssue)
	h("PATCH "+R+"/issues/{n}", "issues:write", s.patchIssue)
	h("GET "+R+"/issues/{n}/comments", "issues:read", s.listComments)
	h("POST "+R+"/issues/{n}/comments", "issues:write", s.createComment)
	h("PATCH "+R+"/issues/{n}/comments/{id}", "issues:write", s.patchComment)
	h("PUT "+R+"/issues/{n}/assignees/{user}", "issues:write", s.assign)
	h("DELETE "+R+"/issues/{n}/assignees/{user}", "issues:write", s.assign)
	h("POST "+R+"/issues/{n}/move", "issues:write", s.moveIssue)
	h("POST "+R+"/attachments", "issues:write", s.createAttachment)
	h("GET "+R+"/attachments/{uid}", "issues:read", s.getAttachment)

	h("GET "+R+"/wiki", "code:read", s.listWiki)
	h("GET "+R+"/wiki/{page...}", "code:read", s.getWikiPage)
	h("PUT "+R+"/wiki/{page...}", "code:write", s.putWikiPage)
	h("DELETE "+R+"/wiki/{page...}", "code:write", s.deleteWikiPage)

	h("GET "+R+"/board", "issues:read", s.getBoard)
	h("POST "+R+"/board/columns", "issues:write", s.createBoardColumn)
	h("PATCH "+R+"/board/columns/{id}", "issues:write", s.patchBoardColumn)
	h("DELETE "+R+"/board/columns/{id}", "issues:write", s.deleteBoardColumn)

	h("GET "+R+"/pulls", "issues:read", s.listIssues(true))
	h("POST "+R+"/pulls", "issues:write", s.createPR)
	h("GET "+R+"/pulls/{n}", "issues:read", s.getPR)
	h("GET "+R+"/pulls/{n}/reports", "issues:read", s.listPRReports)
	h("GET "+R+"/pulls/{n}/annotations", "issues:read", s.listPRAnnotations)
	h("PATCH "+R+"/pulls/{n}", "issues:write", s.patchIssue)
	h("GET "+R+"/pulls/{n}/comments", "issues:read", s.listComments)
	h("POST "+R+"/pulls/{n}/comments", "issues:write", s.createComment)
	h("PATCH "+R+"/pulls/{n}/comments/{id}", "issues:write", s.patchComment)
	h("PUT "+R+"/pulls/{n}/assignees/{user}", "issues:write", s.assign)
	h("DELETE "+R+"/pulls/{n}/assignees/{user}", "issues:write", s.assign)
	h("POST "+R+"/pulls/{n}/comments/{id}/apply", "issues:write code:write", s.applySuggestion)
	h("PUT "+R+"/pulls/{n}/comments/{id}/resolved", "issues:write", s.resolveThread)
	h("DELETE "+R+"/pulls/{n}/comments/{id}/resolved", "issues:write", s.resolveThread)
	h("POST "+R+"/pulls/{n}/reviews", "issues:write", s.createReview)
	h("POST "+R+"/pulls/{n}/review-requests", "issues:write", s.requestReviews)
	h("DELETE "+R+"/pulls/{n}/review-requests/{user}", "issues:write", s.withdrawReviewRequest)
	h("GET /api/v1/user/review-requests", "issues:read", s.reviewsWanted)
	h("POST "+R+"/pulls/{n}/merge", "issues:write code:write", s.mergePR)
	h("PUT "+R+"/pulls/{n}/auto-merge", "issues:write code:write", s.autoMergePR)
	h("DELETE "+R+"/pulls/{n}/auto-merge", "issues:write", s.cancelAutoMerge)
	h("GET "+R+"/pulls/{n}/conflicts", "issues:read code:read", s.getConflicts)
	h("POST "+R+"/pulls/{n}/conflicts", "code:write", s.resolveConflicts)
	h("GET "+R+"/pulls/{n}/revisions", "issues:read code:read", s.listRevisions)
	h("GET "+R+"/pulls/{n}/interdiff", "issues:read code:read", s.getInterdiff)
	h("POST "+R+"/pulls/{n}/revert", "issues:read code:write", s.applyChange(true, false))
	h("POST "+R+"/pulls/{n}/cherry-pick", "issues:read code:write", s.applyChange(true, true))

	h("GET "+R+"/releases", "code:read", s.listReleases)
	h("POST "+R+"/releases", "code:write", s.createRelease)

	h("GET "+R+"/lfs/locks", "code:read", s.listLFSLocksAPI)
	h("POST "+R+"/lfs/locks", "code:write", s.createLFSLockAPI)
	h("DELETE "+R+"/lfs/locks/{id}", "code:write", s.deleteLFSLockAPI)

	h("GET "+R+"/runs", "ci:read", s.listRuns)
	h("POST "+R+"/runs", "ci:write", s.triggerRun)
	h("GET "+R+"/runs/{n}", "ci:read", s.getRun)
	h("POST "+R+"/runs/{n}/cancel", "ci:write", s.cancelRun)
	h("POST "+R+"/runs/{n}/approve", "ci:write", s.approveRun)
	h("POST "+R+"/runs/{n}/rerun", "ci:write", s.rerunRun)
	h("POST "+R+"/runs/{n}/jobs/{id}/start", "ci:write", s.startJob)
	h("POST "+R+"/runs/{n}/jobs/{id}/retry", "ci:write", s.retryJob)
	h("POST "+R+"/runs/{n}/jobs/{id}/cancel", "ci:write", s.cancelJob)
	h("POST "+R+"/runs/{n}/jobs/{id}/debug", "ci:write", s.debugJob)
	h("POST "+R+"/runs/{n}/jobs/{id}/approve", "ci:write", s.approveDeployment)
	h("POST "+R+"/runs/{n}/jobs/{id}/reject", "ci:write", s.rejectDeployment)
	h("GET "+R+"/jobs/{id}/log", "ci:read", s.getJobLog)
	h("GET "+R+"/runs/{n}/artifacts", "ci:read", s.listArtifacts)
	h("GET "+R+"/runs/{n}/reports", "ci:read", s.listRunReports)
	h("GET "+R+"/reports/trends", "ci:read", s.listReportTrends)
	h("GET "+R+"/runs/analytics", "ci:read", s.pipelineAnalytics)
	h("GET "+R+"/artifacts/{id}", "ci:read", s.getArtifact)
	h("DELETE "+R+"/artifacts/{id}", "ci:write", s.deleteArtifact)
	h("POST "+R+"/artifacts/{id}/keep", "ci:write", s.keepArtifact)
	h("GET "+R+"/artifacts/{id}/files", "ci:read", s.browseArtifact)
	h("GET "+R+"/artifacts/{id}/files/{path...}", "ci:read", s.getArtifactEntry)
	h("GET "+R+"/ci/artifacts/latest/{job}/{name}", "ci:read", s.getLatestArtifact)
	h("GET "+R+"/caches", "ci:read", s.listCaches)
	h("DELETE "+R+"/caches", "ci:write", s.purgeCaches)
	h("DELETE "+R+"/caches/{id}", "ci:write", s.deleteCache)

	h("GET "+R+"/environments", "ci:read", s.listEnvironments)
	h("GET "+R+"/environments/{env}", "ci:read", s.getEnvironment)
	h("PUT "+R+"/environments/{env}", "admin", s.putEnvironment)
	h("DELETE "+R+"/environments/{env}", "admin", s.deleteEnvironment)
	h("GET "+R+"/environments/{env}/secrets", "admin", s.listEnvironmentSecrets)
	h("PUT "+R+"/environments/{env}/secrets/{name}", "admin", s.putEnvironmentSecret)
	h("DELETE "+R+"/environments/{env}/secrets/{name}", "admin", s.deleteEnvironmentSecret)
	h("GET "+R+"/environments/{env}/variables", "ci:read", s.listEnvironmentVariables)
	h("PUT "+R+"/environments/{env}/variables/{name}", "admin", s.putEnvironmentVariable)
	h("DELETE "+R+"/environments/{env}/variables/{name}", "admin", s.deleteEnvironmentVariable)
	h("POST "+R+"/environments/{env}/stop", "ci:write", s.stopEnvironment)
	h("POST "+R+"/environments/{env}/lock", "admin", s.lockEnvironment)
	h("GET "+R+"/environments/{env}/audit", "ci:read", s.listDeploymentAudit)
	h("GET "+R+"/environments/{env}/deployments", "ci:read", s.listDeployments)
	h("POST "+R+"/environments/{env}/deployments/{id}/rollback", "ci:write", s.rollbackDeployment)
	h("GET "+R+"/deployments", "ci:read", s.listDeployments)
	h("GET "+R+"/deployments/audit", "ci:read", s.listDeploymentAudit)

	h("GET "+R+"/mirrors", "admin", s.listMirrors)
	h("POST "+R+"/mirrors", "admin", s.createMirror)
	h("PATCH "+R+"/mirrors/{id}", "admin", s.patchMirror)
	h("DELETE "+R+"/mirrors/{id}", "admin", s.deleteMirror)
	h("POST "+R+"/mirrors/{id}/sync", "admin", s.syncMirror)

	for _, at := range []string{R, "/api/v1/users/{name}"} {
		h("GET "+at+"/hooks", "admin", s.listWebhooks)
		h("POST "+at+"/hooks", "admin", s.createWebhook)
		h("PATCH "+at+"/hooks/{id}", "admin", s.patchWebhook)
		h("DELETE "+at+"/hooks/{id}", "admin", s.deleteWebhook)
		h("POST "+at+"/hooks/{id}/ping", "admin", s.pingWebhook)
		h("GET "+at+"/hooks/{id}/deliveries", "admin", s.listDeliveries)
		h("GET "+at+"/hooks/{id}/deliveries/{delivery}", "admin", s.getDelivery)
		h("POST "+at+"/hooks/{id}/deliveries/{delivery}/redeliver", "admin", s.redeliver)
	}

	h("GET "+R+"/protections", "admin", s.listProtections)
	h("PUT "+R+"/protections/{pattern...}", "admin", s.putProtection)
	h("DELETE "+R+"/protections/{pattern...}", "admin", s.deleteProtection)

	h("GET "+R+"/secrets", "admin", s.listSecrets)
	h("PUT "+R+"/secrets/{name}", "admin", s.putSecret)
	h("DELETE "+R+"/secrets/{name}", "admin", s.deleteSecret)
	h("GET "+R+"/variables", "ci:read", s.listVariables)
	h("PUT "+R+"/variables/{name}", "admin", s.putVariable)
	h("DELETE "+R+"/variables/{name}", "admin", s.deleteVariable)

	h("GET /api/v1/runners", "site-admin", s.listRunners)
	h("POST /api/v1/runners", "site-admin", s.createRunner)
	h("POST /api/v1/runners/registration-token", "site-admin", s.createInstanceRegToken)
	h("PATCH /api/v1/runners/{name}", "site-admin", s.editRunner)
	h("POST /api/v1/runners/{name}/drain", "", s.drainRunner)
	h("POST /api/v1/runners/{name}/rotate", "", s.rotateRunnerToken)
	h("GET /api/v1/orgs/{org}/runners", "admin", s.listOrgRunners)
	h("POST /api/v1/orgs/{org}/runners", "admin", s.createOrgRunner)
	h("POST /api/v1/orgs/{org}/runners/registration-token", "admin", s.createOrgRegToken)
	h("GET "+R+"/runners", "admin", s.listRepoRunners)
	h("POST "+R+"/runners", "admin", s.createRepoRunner)
	h("POST "+R+"/runners/registration-token", "admin", s.createRepoRegToken)
	h("GET /api/v1/notifications", "issues:read", s.listNotifications)
}

func (s *Server) repo(r *http.Request, u *store.User, need store.Access) (*store.Repo, error) {
	rp, _, err := s.F.ResolveRepo(r.Context(), u, r.PathValue("owner")+"/"+r.PathValue("repo"), need)
	return rp, err
}

func needUser(u *store.User) error {
	if u == nil {
		return errUnauthorized
	}
	return nil
}

func pathInt(r *http.Request, k string) (int64, error) {
	n, err := strconv.ParseInt(r.PathValue(k), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s", k)
	}
	return n, nil
}

// ---------------------------------------------------------------- users & repos

func (s *Server) getSelf(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	writeJSON(w, 200, toUser(u, true))
	return nil
}

func (s *Server) patchSelf(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	return s.patchAccount(w, r, u, u)
}

// patchUser updates a user or organization's profile, email notifications, or name.
func (s *Server) patchUser(w http.ResponseWriter, r *http.Request, u *store.User) error {
	o, err := s.secretOwner(r, u)
	if err != nil {
		return err
	}
	return s.patchAccount(w, r, u, o)
}

func (s *Server) patchAccount(w http.ResponseWriter, r *http.Request, actor, target *store.User) error {
	var req struct {
		Name               *string `json:"name"`
		FullName           *string `json:"full_name"`
		Email              *string `json:"email"`
		EmailNotifications *bool   `json:"email_notifications"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.FullName != nil || req.Email != nil || req.EmailNotifications != nil {
		fullName := target.FullName
		if req.FullName != nil {
			fullName = *req.FullName
		}
		email := target.Email
		if req.Email != nil {
			email = *req.Email
		}
		if err := s.F.UpdateAccount(r.Context(), actor, target, fullName, email, req.EmailNotifications); err != nil {
			return err
		}
	}
	if req.Name != nil {
		if err := s.F.RenameUser(r.Context(), actor, target, *req.Name); err != nil {
			return err
		}
	}
	writeJSON(w, 200, toUser(target, target.ID == actor.ID || actor.SiteAdmin()))
	return nil
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request, u *store.User) error {
	x, err := s.F.Store.UserByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(w, 200, toUser(x, u != nil && (u.ID == x.ID || u.SiteAdmin())))
	return nil
}

// getHeatmap returns a user's contributions of the last year in 15-minute
// buckets, as Gitea does: [{"timestamp": unix, "contributions": n}].
// Only repositories the caller can read count.
func (s *Server) getHeatmap(w http.ResponseWriter, r *http.Request, u *store.User) error {
	x, err := s.F.Store.UserByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	now := time.Now()
	cs, err := s.F.Contributions(r.Context(), u, x.ID, heatmap.Since(now, time.UTC, heatmap.MaxWeeks))
	if err != nil {
		return err
	}
	type bucket struct {
		Timestamp     int64 `json:"timestamp"`
		Contributions int   `json:"contributions"`
	}
	out := []bucket{}
	for _, c := range cs {
		out = append(out, bucket{c.Timestamp, c.Count})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil && !s.F.Cfg.AnonymousRead {
		return errUnauthorized
	}
	rs, err := s.F.VisibleRepos(r.Context(), u)
	if err != nil {
		return err
	}
	// filters: ?owner=name (a user or organization), ?q= (name or description)
	owner, query := r.URL.Query().Get("owner"), strings.ToLower(r.URL.Query().Get("q"))
	if owner != "" {
		if _, err := s.F.Store.UserByName(r.Context(), owner); err != nil {
			return fmt.Errorf("owner %q: %w", owner, err)
		}
	}
	var keep []*store.Repo
	for _, rp := range rs {
		if owner != "" && !strings.EqualFold(rp.Owner, owner) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(rp.Name), query) && !strings.Contains(strings.ToLower(rp.Description), query) {
			continue
		}
		keep = append(keep, rp)
	}
	from, to, err := pageBounds(w, r, len(keep))
	if err != nil {
		return err
	}
	out := []repoDTO{}
	for _, rp := range keep[from:to] {
		out = append(out, s.toRepo(rp, u))
	}
	writeJSON(w, 200, out)
	return nil
}

// listOrgs: the organizations the caller belongs to (site admins: all with ?all=true).
func (s *Server) listOrgs(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	type orgDTO struct {
		userDTO
		Role string `json:"role,omitempty"`
	}
	out := []orgDTO{}
	if r.URL.Query().Get("all") == "true" && u.SiteAdmin() && (u.Grant == nil || len(u.Grant.Repos) == 0) {
		users, err := s.F.Store.ListUsers(r.Context())
		if err != nil {
			return err
		}
		for _, x := range users {
			if x.IsOrg {
				role, _ := s.F.Store.OrgRole(r.Context(), x.ID, u.ID)
				out = append(out, orgDTO{toUser(x, false), role})
			}
		}
	} else {
		ms, err := s.F.Store.UserOrgs(r.Context(), u.ID)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if u.Grant != nil && len(u.Grant.Repos) > 0 && !u.Grant.CoversOwner(m.Org.Name) {
				continue
			}
			out = append(out, orgDTO{toUser(m.Org, false), m.Role})
		}
	}
	writeJSON(w, 200, out)
	return nil
}

// createOrg: POST /api/v1/orgs {name, full_name?}; the caller becomes its owner.
func (s *Server) createOrg(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	var req struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	org, err := s.F.CreateOrg(r.Context(), u, req.Name)
	if err != nil {
		return err
	}
	if req.FullName != "" {
		if err := s.F.UpdateProfile(r.Context(), u, org, req.FullName, org.Email); err != nil {
			return err
		}
	}
	writeJSON(w, 201, toUser(org, false))
	return nil
}

func (s *Server) createRepo(w http.ResponseWriter, r *http.Request, u *store.User) error {
	var req struct {
		Owner, Name, Description string
		Private, LFS             bool
		Mirror                   *mirrorReq // create a pull mirror of this remote
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Mirror != nil {
		o, err := req.Mirror.options()
		if err != nil {
			return err
		}
		rp, err := s.F.CreatePullMirror(r.Context(), u, req.Owner, req.Name, req.Description, req.Private, o)
		if err != nil {
			return err
		}
		writeJSON(w, 201, s.toRepo(rp, u))
		return nil
	}
	rp, err := s.F.CreateRepoWith(r.Context(), u, req.Owner, req.Name, req.Description, forge.RepoOptions{Private: req.Private, LFS: req.LFS})
	if err != nil {
		return err
	}
	writeJSON(w, 201, s.toRepo(rp, u))
	return nil
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	use, err := s.F.ArtifactUsage(r.Context(), rp)
	if err != nil {
		return err
	}
	d := s.toRepo(rp, u)
	d.Artifacts = &artifactUsageDTO{use.Count, use.Bytes, use.Limit}
	writeJSON(w, 200, d)
	return nil
}

func (s *Server) getLanguages(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	langs, err := s.F.RepoLanguages(r.Context(), u, rp, r.URL.Query().Get("ref"))
	if err != nil {
		return err
	}
	if langs == nil {
		langs = []forge.LanguageStat{}
	}
	writeJSON(w, 200, langs)
	return nil
}

func (s *Server) patchRepo(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	var req struct {
		Description      *string `json:"description"`
		Private          *bool   `json:"private"`
		DefaultBranch    *string `json:"default_branch"`
		Name             *string `json:"name"`
		LFS              *bool   `json:"lfs"`
		KeepLogDays      *int    `json:"keep_log_days"`
		KeepArtifactDays *int    `json:"keep_artifact_days"`
		MaxArtifactBytes *int64  `json:"max_artifact_bytes"`
		MaxCacheBytes    *int64  `json:"max_cache_bytes"`
		Archived         *bool   `json:"archived"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Description != nil {
		rp.Description = *req.Description
	}
	if req.Private != nil {
		rp.Private = *req.Private
	}
	if req.DefaultBranch != nil {
		rp.DefaultBranch = *req.DefaultBranch
	}
	if req.LFS != nil {
		rp.LFS = *req.LFS
	}
	if req.KeepLogDays != nil {
		rp.KeepLogDays = *req.KeepLogDays
	}
	if req.KeepArtifactDays != nil {
		rp.KeepArtifactDays = *req.KeepArtifactDays
	}
	if req.MaxArtifactBytes != nil {
		if *req.MaxArtifactBytes < 0 {
			return fmt.Errorf("max_artifact_bytes can't be negative")
		}
		rp.MaxArtifactBytes = *req.MaxArtifactBytes
	}
	if req.MaxCacheBytes != nil {
		if *req.MaxCacheBytes < 0 {
			return fmt.Errorf("max_cache_bytes can't be negative")
		}
		rp.MaxCacheBytes = *req.MaxCacheBytes
	}
	if err := s.F.UpdateRepo(r.Context(), u, rp); err != nil {
		return err
	}
	if req.Archived != nil {
		if err := s.F.SetArchived(r.Context(), u, rp, *req.Archived); err != nil {
			return err
		}
	}
	if req.Name != nil && *req.Name != rp.Name {
		if err := s.F.RenameRepo(r.Context(), u, rp, *req.Name); err != nil {
			return err
		}
	}
	writeJSON(w, 200, s.toRepo(rp, u))
	return nil
}

func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := s.F.DeleteRepo(r.Context(), u, rp); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) transferRepo(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	var req struct {
		Owner string `json:"owner"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if err := s.F.TransferRepo(r.Context(), u, rp, req.Owner); err != nil {
		return err
	}
	writeJSON(w, 200, s.toRepo(rp, u))
	return nil
}

func (s *Server) forkRepo(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	var req struct{ Owner string }
	decode(r, &req)
	f, err := s.F.Fork(r.Context(), u, rp, req.Owner)
	if err != nil {
		return err
	}
	writeJSON(w, 201, s.toRepo(f, u))
	return nil
}

func (s *Server) listRefs(tags bool) apiFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) error {
		rp, err := s.repo(r, u, store.AccessRead)
		if err != nil {
			return err
		}
		g := s.F.Git(rp)
		refs, err := g.Branches(r.Context())
		if tags {
			refs, err = g.Tags(r.Context())
		}
		if err != nil {
			return err
		}
		type refDTO struct {
			Name    string    `json:"name"`
			SHA     string    `json:"sha"`
			Subject string    `json:"subject"`
			Date    time.Time `json:"date"`
		}
		out := []refDTO{}
		for _, rf := range refs {
			out = append(out, refDTO{rf.Name, rf.SHA, rf.Subject, rf.When})
		}
		writeJSON(w, 200, out)
		return nil
	}
}

// createRef: POST /branches {name, from?}, POST /tags {name, target?, message?}.
func (s *Server) createRef(tag bool) apiFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) error {
		if err := needUser(u); err != nil {
			return err
		}
		rp, err := s.repo(r, u, store.AccessWrite)
		if err != nil {
			return err
		}
		var req struct {
			Name    string `json:"name"`
			From    string `json:"from"`
			Target  string `json:"target"`
			Message string `json:"message"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		full := "refs/heads/" + req.Name
		if tag {
			full = "refs/tags/" + req.Name
			err = s.F.CreateTag(r.Context(), u, rp, req.Name, cmp.Or(req.Target, req.From), req.Message)
		} else {
			err = s.F.CreateBranch(r.Context(), u, rp, req.Name, cmp.Or(req.From, req.Target))
		}
		if err != nil {
			return err
		}
		sha, _ := s.F.Git(rp).ResolveRef(r.Context(), full)
		writeJSON(w, 201, map[string]string{"name": req.Name, "sha": sha})
		return nil
	}
}

type commitDTO struct {
	SHA          string                  `json:"sha"`
	Parents      []string                `json:"parents"`
	Author       string                  `json:"author"`
	Email        string                  `json:"email"`
	Account      string                  `json:"account,omitempty"` // the author's account here
	Date         time.Time               `json:"date"`
	Subject      string                  `json:"subject"`
	Body         string                  `json:"body"`
	ChangeID     string                  `json:"change_id,omitempty"` // jj change ID
	Verification *sigverify.Verification `json:"verification,omitempty"`
}

func toCommit(c *gitx.Commit) commitDTO {
	return commitDTO{c.SHA, c.Parents, c.Author, c.AuthorEmail, c.Account, c.When, c.Subject, c.Body, c.ChangeID, c.Verification}
}

func (s *Server) listCommits(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	_, sha, err := s.F.FindRef(r.Context(), rp, q.Get("ref"))
	if err != nil {
		return err
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	skip, _ := strconv.Atoi(q.Get("skip"))
	if skip < 0 {
		skip = 0
	}
	cs, err := s.F.Git(rp).Log(r.Context(), sha, skip, limit, q.Get("path"))
	if err != nil {
		return err
	}
	s.F.VerifyCommits(r.Context(), cs)
	out := []commitDTO{}
	for _, c := range cs {
		out = append(out, toCommit(&c))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) getCommit(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	g := s.F.Git(rp)
	c, err := g.Commit(r.Context(), r.PathValue("sha"))
	if err != nil {
		return err
	}
	s.F.VerifyCommit(r.Context(), c)
	diffs, err := g.Diff(r.Context(), "", c.SHA)
	if err != nil {
		return err
	}
	type fileDTO struct {
		OldPath   string `json:"old_path"`
		Path      string `json:"path"`
		Status    string `json:"status"`
		Additions int    `json:"additions"`
		Deletions int    `json:"deletions"`
		Patch     string `json:"patch"`
		Truncated bool   `json:"truncated,omitempty"` // the patch isn't the whole change
	}
	files := []fileDTO{}
	for _, d := range diffs {
		files = append(files, fileDTO{d.OldPath, d.NewPath, d.Status, d.Additions, d.Deletions, d.Patch, d.Truncated})
	}
	writeJSON(w, 200, map[string]any{"commit": toCommit(c), "files": files})
	return nil
}

func (s *Server) getTree(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	_, sha, err := s.F.FindRef(r.Context(), rp, r.URL.Query().Get("ref"))
	if err != nil {
		return err
	}
	es, err := s.F.Git(rp).Tree(r.Context(), sha, r.URL.Query().Get("path"))
	if err != nil {
		return err
	}
	type entry struct {
		Name string `json:"name"`
		Type string `json:"type"`
		Mode string `json:"mode"`
		SHA  string `json:"sha"`
		Size int64  `json:"size"`
	}
	out := []entry{}
	for _, e := range es {
		out = append(out, entry{e.Name, e.Type, e.Mode, e.SHA, e.Size})
	}
	writeJSON(w, 200, out)
	return nil
}

type writerFunc func([]byte) (int, error)

func (fn writerFunc) Write(p []byte) (int, error) { return fn(p) }

func (s *Server) getRaw(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	_, sha, err := s.F.FindRef(r.Context(), rp, r.URL.Query().Get("ref"))
	if err != nil {
		return err
	}
	var wroteHeader bool
	err = s.F.Git(rp).StreamBlob(r.Context(), sha, r.URL.Query().Get("path"), writerFunc(func(p []byte) (int, error) {
		if !wroteHeader {
			w.Header().Set("Content-Type", "application/octet-stream")
			wroteHeader = true
		}
		return w.Write(p)
	}))
	if err != nil {
		if wroteHeader {
			return nil
		}
		return err
	}
	if !wroteHeader {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
	}
	return nil
}

func (s *Server) getBlame(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	from, to, err := forge.ParseLines(q.Get("lines"))
	if err != nil {
		return err
	}
	b, err := s.F.Blame(r.Context(), u, rp, q.Get("ref"), q.Get("path"), from, to)
	if err != nil {
		return err
	}
	type commit struct {
		SHA     string    `json:"sha"`
		Author  string    `json:"author"`
		Email   string    `json:"email"`
		Account string    `json:"account,omitempty"`
		Date    time.Time `json:"date"`
		Subject string    `json:"subject"`
	}
	type before struct {
		SHA  string `json:"sha"`
		Path string `json:"path"`
	}
	type hunk struct {
		SHA      string   `json:"sha"`
		Line     int      `json:"line"`
		Lines    []string `json:"lines"`
		Path     string   `json:"path"`
		OrigLine int      `json:"original_line"`
		Before   *before  `json:"before"`
	}
	out := struct {
		SHA     string   `json:"sha"`
		Commits []commit `json:"commits"`
		Hunks   []hunk   `json:"hunks"`
	}{b.SHA, []commit{}, []hunk{}}
	for _, c := range b.Commits {
		out.Commits = append(out.Commits, commit{c.SHA, c.Author, c.AuthorEmail, c.Account, c.When, c.Subject})
	}
	for _, x := range b.Hunks {
		h := hunk{SHA: x.Commit.SHA, Line: x.Line, Lines: x.Text, Path: x.Path, OrigLine: x.Orig}
		if x.Before != "" {
			h.Before = &before{x.Before, x.BeforePath}
		}
		out.Hunks = append(out.Hunks, h)
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) getArchive(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	return webui.SendArchive(w, r, s.F, u, rp, q.Get("ref"), cmp.Or(q.Get("format"), "zip"))
}

func (s *Server) listCollabs(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	cs, err := s.F.Store.Collaborators(r.Context(), rp.ID)
	if err != nil {
		return err
	}
	out := []map[string]string{}
	for _, c := range cs {
		out = append(out, map[string]string{"user": c.User.Name, "role": c.Role})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) putCollab(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	var req struct{ Role string }
	if err := decode(r, &req); err != nil {
		return err
	}
	x, err := s.F.Store.UserByName(r.Context(), r.PathValue("user"))
	if err != nil {
		return err
	}
	if err := s.F.SetCollaborator(r.Context(), u, rp, x.Name, req.Role); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) deleteCollab(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	x, err := s.F.Store.UserByName(r.Context(), r.PathValue("user"))
	if err != nil {
		return err
	}
	if err := s.F.RemoveCollaborator(r.Context(), u, rp, x.ID); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

type eventDTO struct {
	Repo    string    `json:"repo"`
	Actor   string    `json:"actor"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary"`
	Created time.Time `json:"created_at"`
	Read    *bool     `json:"read,omitempty"`
	Reason  string    `json:"reason,omitempty"` // of a notification: watching | takes_part | mentioned | review | assigned | auto_merge
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	evs, err := s.F.Store.RepoEvents(r.Context(), rp.ID, 100)
	if err != nil {
		return err
	}
	out := []eventDTO{}
	for _, e := range evs {
		out = append(out, eventDTO{e.Repo, e.Actor, e.Kind, e.Summary, e.CreatedAt, nil, ""})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	evs, err := s.F.Notifications(r.Context(), u, 100)
	if err != nil {
		return err
	}
	out := []eventDTO{}
	for _, e := range evs {
		read := e.Read
		out = append(out, eventDTO{e.Repo, e.Actor, e.Kind, e.Summary, e.CreatedAt, &read, cmp.Or(e.Reason, "watching")})
	}
	writeJSON(w, 200, out)
	return nil
}

// ---------------------------------------------------------------- issues & PRs

func (s *Server) listIssues(prs bool) apiFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) error {
		rp, err := s.repo(r, u, store.AccessRead)
		if err != nil {
			return err
		}
		st := r.URL.Query().Get("state")
		if st == "" {
			st = "open"
		}
		if st == "all" {
			st = ""
		}
		q := r.URL.Query()
		filter := store.IssueFilter{PRs: prs, State: st, Query: q.Get("q")}
		if err := forge.FilterIssues(u, &filter, q["label"], q.Get("assignee")); err != nil {
			return err
		}
		if q.Get("limit") != "" || q.Get("page") != "" {
			n, err := s.F.Store.CountIssues(r.Context(), rp.ID, filter)
			if err != nil {
				return err
			}
			from, to, err := pageBounds(w, r, n)
			if err != nil {
				return err
			}
			if from == to {
				writeJSON(w, 200, []issueDTO{})
				return nil
			}
			filter.Offset, filter.Limit = from, to-from
		} else {
			// Cap unpaginated responses so large repositories cannot OOM the server.
			filter.Limit = 500
		}
		is, err := s.F.Store.ListIssues(r.Context(), rp.ID, filter)
		if err != nil {
			return err
		}
		if q.Get("limit") == "" && q.Get("page") == "" {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(is)))
		}
		out := []issueDTO{}
		for _, i := range is {
			out = append(out, toIssue(i))
		}
		writeJSON(w, 200, out)
		return nil
	}
}

func (s *Server) issue(r *http.Request, u *store.User) (*store.Repo, *store.Issue, error) {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return nil, nil, err
	}
	n, err := pathInt(r, "n")
	if err != nil {
		return nil, nil, err
	}
	i, err := s.F.Store.IssueByNumber(r.Context(), rp.ID, n)
	if err != nil {
		return nil, nil, err
	}
	wantPR := strings.Contains(r.URL.Path, "/pulls/")
	if wantPR && !i.IsPR {
		return nil, nil, store.ErrNotFound
	}
	return rp, i, nil
}

func (s *Server) createIssue(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	var req struct {
		Title, Body string
		Assignees   []string
		Template    string
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	i, err := s.F.OpenIssue(r.Context(), u, rp, forge.NewIssue{Title: req.Title, Body: req.Body, Assignees: req.Assignees, Template: req.Template, TemplateBody: true})
	if err != nil {
		return err
	}
	writeJSON(w, 201, toIssue(i))
	return nil
}

type issueTemplateDTO struct {
	ID        string   `json:"id"`
	Path      string   `json:"path"`
	Name      string   `json:"name"`
	About     string   `json:"about"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Labels    []string `json:"labels"`
	Assignees []string `json:"assignees"`
	Problem   string   `json:"problem,omitempty"`
}

func (s *Server) issueTemplates(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	ts, err := s.F.IssueTemplates(r.Context(), u, rp)
	if err != nil {
		return err
	}
	out := make([]issueTemplateDTO, 0, len(ts))
	for _, t := range ts {
		out = append(out, issueTemplateDTO{ID: t.ID, Path: t.Path, Name: t.Name, About: t.About, Title: t.Title, Body: t.Body,
			Labels: append([]string{}, t.Labels...), Assignees: append([]string{}, t.Assignees...), Problem: t.Problem})
	}
	writeJSON(w, 200, out)
	return nil
}

// assign adds or removes an assignee, and returns who is assigned then.
func (s *Server) assign(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	add, remove := []string{r.PathValue("user")}, []string(nil)
	if r.Method == http.MethodDelete {
		add, remove = nil, add
	}
	if _, err := s.F.Assign(r.Context(), u, rp, i, add, remove); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"assignees": append([]string{}, i.Assignees...)})
	return nil
}

func (s *Server) getIssue(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	links, err := s.closingLinks(r, rp, i)
	if err != nil {
		return err
	}
	d := struct {
		issueDTO
		ClosedBy []closingDTO `json:"closing_pull_requests,omitempty"`
		Closes   []closingDTO `json:"closes_issues,omitempty"`
		Watching bool         `json:"watching"`
	}{issueDTO: toIssue(i)}
	if d.Watching, err = s.F.WatchesIssue(r.Context(), u, i); err != nil {
		return err
	}
	if i.IsPR {
		d.Closes = links
	} else {
		d.ClosedBy = links
	}
	writeJSON(w, 200, d)
	return nil
}

type closingDTO struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Closed bool   `json:"closed_by_merge"` // merging the pull request closed the issue
}

func (s *Server) closingLinks(r *http.Request, rp *store.Repo, i *store.Issue) ([]closingDTO, error) {
	links, err := s.F.ClosingLinks(r.Context(), rp, i)
	if err != nil {
		return nil, err
	}
	out := []closingDTO{}
	for _, l := range links {
		out = append(out, closingDTO{l.Number, l.Title, l.State, l.Closed})
	}
	return out, nil
}

func (s *Server) patchIssue(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	var req struct {
		Title  *string   `json:"title"`
		Body   *string   `json:"body"`
		State  *string   `json:"state"`
		Labels *[]string `json:"labels"`
		Draft  *bool     `json:"draft"` // pull requests
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Title != nil || req.Body != nil || req.Labels != nil {
		if req.Title != nil {
			i.Title = *req.Title
		}
		if req.Body != nil {
			i.Body = *req.Body
		}
		if req.Labels != nil {
			i.Labels = *req.Labels
		}
		if err := s.F.EditIssue(r.Context(), u, rp, i); err != nil {
			return err
		}
	}
	if req.State != nil && *req.State != i.State {
		if *req.State != "open" && *req.State != "closed" {
			return fmt.Errorf("state must be open or closed")
		}
		if err := s.F.SetIssueState(r.Context(), u, rp, i, *req.State); err != nil {
			return err
		}
	}
	if req.Draft != nil && (i.PR == nil || *req.Draft != i.PR.Draft) {
		if err := s.F.SetDraft(r.Context(), u, rp, i, *req.Draft); err != nil {
			return err
		}
	}
	i, _ = s.F.Store.IssueByNumber(r.Context(), rp.ID, i.Number)
	writeJSON(w, 200, toIssue(i))
	return nil
}

type commentDTO struct {
	ID      int64     `json:"id"`
	Author  string    `json:"author"`
	Body    string    `json:"body"`
	Review  string    `json:"review,omitempty"`
	Path    string    `json:"path,omitempty"`
	Line    int       `json:"line,omitempty"`
	Created time.Time `json:"created_at"`

	Edited   *time.Time `json:"edited_at,omitempty"`
	EditedBy string     `json:"edited_by,omitempty"`

	ReplyTo    int64      `json:"reply_to,omitempty"` // the comment that starts the thread
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy string     `json:"resolved_by,omitempty"`
}

func toComment(c *store.Comment) commentDTO {
	d := commentDTO{ID: c.ID, Author: c.Author, Body: c.Body, Review: c.Review, Path: c.Path, Line: c.Line, Created: c.CreatedAt, EditedBy: c.EditedBy, ReplyTo: c.ReplyTo, ResolvedBy: c.ResolvedBy}
	if !c.EditedAt.IsZero() {
		d.Edited = &c.EditedAt
	}
	if !c.ResolvedAt.IsZero() {
		d.ResolvedAt = &c.ResolvedAt
	}
	return d
}

func (s *Server) listComments(w http.ResponseWriter, r *http.Request, u *store.User) error {
	_, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	cs, err := s.F.Store.Comments(r.Context(), i.ID)
	if err != nil {
		return err
	}
	out := []commentDTO{}
	for _, c := range cs {
		out = append(out, toComment(&c))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) patchComment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	var req struct {
		Body *string `json:"body"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Body == nil {
		return errors.New("body is required")
	}
	if err := s.F.EditComment(r.Context(), u, rp, i, id, *req.Body); err != nil {
		return err
	}
	c, err := s.F.Store.Comment(r.Context(), i.ID, id)
	if err != nil {
		return err
	}
	writeJSON(w, 200, toComment(c))
	return nil
}

func (s *Server) applySuggestion(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	sha, err := s.F.ApplySuggestion(r.Context(), u, rp, i, id, strings.ToLower(r.URL.Query().Get("body_sha256")))
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]string{"sha": sha})
	return nil
}

func (s *Server) resolveThread(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.ErrNotFound
	}
	return noContent(w, s.F.ResolveThread(r.Context(), u, rp, i, id, r.Method == http.MethodPut))
}

// createAttachment stores the body of the request as a file.
func (s *Server) createAttachment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		return errors.New("name is required: .../attachments?name=screenshot.png")
	}
	a, err := s.F.AddAttachment(r.Context(), u, rp, name, r.Body)
	if err != nil {
		return err
	}
	writeJSON(w, 201, map[string]any{"uid": a.UID, "name": a.Name, "type": a.Type, "size": a.Size, "sha256": a.SHA256,
		"path": store.AttachmentPath + a.UID, "markdown": forge.AttachmentMarkdown(a)})
	return nil
}

func (s *Server) getAttachment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	a, rc, err := s.F.OpenAttachment(r.Context(), u, rp, r.PathValue("uid"))
	if err != nil {
		return err
	}
	defer rc.Close()
	webui.ServeAttachment(w, r, a, rc)
	return nil
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	var req struct {
		Body    string
		Path    string
		Line    int
		ReplyTo int64  `json:"reply_to"`
		HeadSHA string `json:"head_sha"` // the version that the line is in
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	c := &store.Comment{Body: req.Body, Path: req.Path, Line: req.Line, ReplyTo: req.ReplyTo, CommitSHA: strings.ToLower(req.HeadSHA)}
	if req.Path != "" {
		c.Review = "comment"
	}
	if err := s.F.Comment(r.Context(), u, rp, i, c); err != nil {
		return err
	}
	writeJSON(w, 201, map[string]int64{"id": c.ID})
	return nil
}

func (s *Server) createReview(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	var req struct {
		Event   string `json:"event"` // approve | changes | comment
		Body    string `json:"body"`
		HeadSHA string `json:"head_sha"` // approve only this commit: 409 if there is a newer one
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Event != "approve" && req.Event != "changes" && req.Event != "comment" {
		return fmt.Errorf("event must be approve, changes or comment")
	}
	c := &store.Comment{Body: req.Body, Review: req.Event, CommitSHA: strings.ToLower(req.HeadSHA)}
	if err := s.F.Comment(r.Context(), u, rp, i, c); err != nil {
		return err
	}
	writeJSON(w, 201, map[string]int64{"id": c.ID})
	return nil
}

func (s *Server) createPR(w http.ResponseWriter, r *http.Request, u *store.User) error {
	base, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	var req struct {
		Title, Body string
		Head        string `json:"head"` // branch, or owner/repo:branch for forks
		Base        string `json:"base"` // base branch
		Draft       bool   `json:"draft"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	head, branch := base, req.Head
	if hr, hb, ok := strings.Cut(req.Head, ":"); ok {
		if head, _, err = s.F.ResolveRepo(r.Context(), u, hr, store.AccessRead); err != nil {
			return err
		}
		branch = hb
	}
	i, err := s.F.CreatePR(r.Context(), u, base, req.Base, head, branch, req.Title, req.Body, req.Draft)
	if err != nil {
		return err
	}
	writeJSON(w, 201, toIssue(i))
	return nil
}

func (s *Server) getPR(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	st, err := s.F.PRStatus(r.Context(), rp, i)
	if err != nil {
		return err
	}
	checks := []runDTO{}
	for _, c := range st.Checks {
		checks = append(checks, toRun(c))
	}
	files := []map[string]any{}
	for _, f := range st.Files {
		files = append(files, map[string]any{"path": f.NewPath, "status": f.Status, "additions": f.Additions, "deletions": f.Deletions, "truncated": f.Truncated})
	}
	closes, err := s.closingLinks(r, rp, i)
	if err != nil {
		return err
	}
	watching, err := s.F.WatchesIssue(r.Context(), u, i)
	if err != nil {
		return err
	}
	below, above := s.F.PRStack(r.Context(), rp, i)
	nums := func(is []*store.Issue) []int64 {
		out := []int64{}
		for _, x := range is {
			out = append(out, x.Number)
		}
		return out
	}
	resp := map[string]any{
		"pull": toIssue(i), "mergeable": st.Mergeable, "conflicts": st.Conflicts, "commits": len(st.Commits), "files": files,
		"approvals": st.Approvals, "changes_requested": st.Changes, "review_requests": toReviewRequests(st.Requests), "checks": checks, "checks_passed": st.ChecksOK && st.ChecksDone,
		"reports":        toJobReports(st.Reports),
		"merge_blockers": append([]string{}, s.F.MergeBlockers(r.Context(), u, rp, i, st)...), "stacked_on": nums(below), "stacked_below": nums(above),
		"merge_result_pipelines": st.MergeResult, "closes_issues": closes, "watching": watching, "unresolved_threads": st.Unresolved,
	}
	if a, err := s.F.AutoMergeState(r.Context(), u, rp, i, st); err != nil {
		return err
	} else if a.Set != nil {
		resp["auto_merge"] = map[string]any{"user": a.Set.User, "method": a.Set.Method, "head_sha": a.Set.HeadSHA, "delete_branch": a.Set.DeleteBranch,
			"created_at": a.Set.CreatedAt, "waiting_for": append([]string{}, a.Waits...)}
	}
	if len(st.Reports) > 0 {
		sum := forge.SummarizeReports(st.Reports)
		resp["report_summary"] = sum
		resp["annotations"] = forge.AnnotationsFromReports(st.Reports)
	}
	if st.BaseSHA != "" {
		resp["base_sha"] = st.BaseSHA
	}
	if st.MergeSHA != "" {
		resp["merge_result_sha"] = st.MergeSHA
	}
	if st.MergeResultStale {
		resp["merge_result_stale"] = true
	}
	writeJSON(w, 200, resp)
	return nil
}

func (s *Server) listPRReports(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	reps, err := s.F.PRReports(r.Context(), u, rp, i)
	if err != nil {
		return err
	}
	writeJSON(w, 200, toJobReports(reps))
	return nil
}

func (s *Server) listPRAnnotations(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	anns, err := s.F.PRAnnotations(r.Context(), u, rp, i)
	if err != nil {
		return err
	}
	if anns == nil {
		anns = []forge.PRAnnotation{}
	}
	writeJSON(w, 200, anns)
	return nil
}

type revisionDTO struct {
	N       int       `json:"n"`
	Head    string    `json:"head"`
	Base    string    `json:"base"`
	Pusher  string    `json:"pusher,omitempty"`
	Created time.Time `json:"created_at"`
}

func toRevision(v store.PRRevision) revisionDTO {
	return revisionDTO{v.N, v.HeadSHA, v.BaseSHA, v.Pusher, v.CreatedAt}
}

func (s *Server) listRevisions(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	revs, err := s.F.PRRevisions(r.Context(), u, rp, i)
	if err != nil {
		return err
	}
	out := []revisionDTO{}
	for _, v := range revs {
		out = append(out, toRevision(v))
	}
	writeJSON(w, 200, out)
	return nil
}

// getInterdiff: GET .../pulls/{n}/interdiff?from=&to= (default: the last push).
func (s *Server) getInterdiff(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	to, _ := strconv.Atoi(r.URL.Query().Get("to"))
	d, err := s.F.PRInterdiff(r.Context(), u, rp, i, from, to)
	if err != nil {
		return err
	}
	files := func(fs []gitx.FileDiff) []map[string]any {
		out := []map[string]any{}
		for _, f := range fs {
			out = append(out, map[string]any{"path": f.NewPath, "old_path": f.OldPath, "status": f.Status, "additions": f.Additions, "deletions": f.Deletions, "patch": f.Patch, "truncated": f.Truncated})
		}
		return out
	}
	changes := []map[string]any{}
	for _, c := range d.Changes {
		m := map[string]any{"status": c.Status, "change_id": c.ChangeID}
		if c.Old != nil {
			m["old"] = toCommit(c.Old)
		}
		if c.New != nil {
			m["new"] = toCommit(c.New)
		}
		if c.Status == forge.ChangeRewritten {
			m["files"] = files(c.Files)
		}
		if c.Note != "" {
			m["note"] = c.Note
		}
		changes = append(changes, m)
	}
	writeJSON(w, 200, map[string]any{"from": toRevision(d.From), "to": toRevision(d.To), "rebased": d.Rebased,
		"changes": changes, "files": files(d.Files), "note": d.Note})
	return nil
}

func (s *Server) mergePR(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	o, err := mergeOptions(r)
	if err != nil {
		return err
	}
	sha, err := s.F.Merge(r.Context(), u, rp, i, o)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]string{"sha": sha})
	return nil
}

func mergeOptions(r *http.Request) (forge.MergeOptions, error) {
	var req struct {
		Method       string
		HeadSHA      string `json:"head_sha"` // merge only this commit: 409 if there is a newer one
		DeleteBranch bool   `json:"delete_branch"`
	}
	err := decode(r, &req)
	return forge.MergeOptions{Method: req.Method, Head: req.HeadSHA, DeleteBranch: req.DeleteBranch}, err
}

func (s *Server) autoMergePR(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	o, err := mergeOptions(r)
	if err != nil {
		return err
	}
	sha, waits, err := s.F.MergeWhenReady(r.Context(), u, rp, i, o)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"merged": sha != "", "sha": sha, "waiting_for": append([]string{}, waits...)})
	return nil
}

func (s *Server) cancelAutoMerge(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	return noContent(w, s.F.CancelAutoMerge(r.Context(), u, rp, i))
}

func (s *Server) getConflicts(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	cs, err := s.F.PRConflicts(r.Context(), u, rp, i, "")
	if err != nil {
		return err
	}
	type conflict struct {
		Line int    `json:"line"`
		Head string `json:"head"`
		Base string `json:"base"`
	}
	type file struct {
		*forge.ConflictFile
		Conflicts []conflict `json:"conflicts"`
		Text      string     `json:"text,omitempty"`
	}
	out := struct {
		*forge.PRConflicts
		Files []file `json:"files"`
	}{cs, []file{}}
	for n := range cs.Files {
		c := &cs.Files[n]
		x := file{ConflictFile: c, Conflicts: []conflict{}}
		for _, p := range c.Parts {
			if p.Conflict {
				x.Conflicts = append(x.Conflicts, conflict{p.Line, p.Ours, p.Theirs})
			}
		}
		if c.Parts != nil {
			x.Text = c.Marked(cs.HeadName, cs.BaseName)
		}
		out.Files = append(out.Files, x)
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) resolveConflicts(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	var req forge.Resolution
	if err := decode(r, &req); err != nil {
		return err
	}
	sha, err := s.F.ResolveConflicts(r.Context(), u, rp, i, req)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]string{"sha": sha})
	return nil
}

// applyChange: POST .../commits/{sha}/revert|cherry-pick and
// .../pulls/{n}/revert|cherry-pick {branch?, pull_request?} (cherry-picks
// need a branch). Opening a pull request needs issues:write.
func (s *Server) applyChange(pr, pick bool) apiFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) error {
		if err := needUser(u); err != nil {
			return err
		}
		var req struct {
			Branch      string `json:"branch"`
			PullRequest bool   `json:"pull_request"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.PullRequest {
			if err := u.Grant.Require(store.ScopeIssues, store.AccessWrite); err != nil {
				return err
			}
		}
		opt := forge.RevertOptions{Branch: req.Branch, PullRequest: req.PullRequest}
		var res *forge.RevertResult
		if pr {
			rp, i, err := s.issue(r, u)
			if err != nil {
				return err
			}
			if pick {
				res, err = s.F.CherryPickPR(r.Context(), u, rp, i, opt)
			} else {
				res, err = s.F.RevertPR(r.Context(), u, rp, i, opt)
			}
			if err != nil {
				return err
			}
		} else {
			rp, err := s.repo(r, u, store.AccessWrite)
			if err != nil {
				return err
			}
			if pick {
				res, err = s.F.CherryPick(r.Context(), u, rp, r.PathValue("sha"), opt)
			} else {
				res, err = s.F.RevertCommit(r.Context(), u, rp, r.PathValue("sha"), opt)
			}
			if err != nil {
				return err
			}
		}
		out := map[string]any{"sha": res.SHA, "branch": res.Branch}
		if res.PR != nil {
			out["pull_request"] = res.PR.Number
		}
		writeJSON(w, 201, out)
		return nil
	}
}

// ---------------------------------------------------------------- releases

func (s *Server) listReleases(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	rs, err := s.F.Store.Releases(r.Context(), rp.ID)
	if err != nil {
		return err
	}
	files, err := s.F.ReleaseFiles(r.Context(), u, rp, "")
	if err != nil {
		return err
	}
	out := []map[string]any{}
	for _, rel := range rs {
		out = append(out, s.releaseJSON(rel, files[rel.ID]))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) releaseJSON(rel *store.Release, files []*store.ReleaseFile) map[string]any {
	fs := []map[string]any{}
	for _, x := range files {
		fs = append(fs, map[string]any{"name": x.Filename, "size": x.Size, "sha256": strings.TrimPrefix(x.Digest, "sha256:"),
			"package": x.Package.FullName(), "version": x.Version, "created_at": x.CreatedAt, "url": s.F.GenericURL(x.Package, x.Version, x.Filename)})
	}
	return map[string]any{"tag": rel.Tag, "title": rel.Title, "notes": rel.Notes, "author": rel.Author, "created_at": rel.CreatedAt, "files": fs}
}

func (s *Server) getRelease(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	return s.writeRelease(w, r, u, rp)
}

// writeRelease answers with the release that the URL names.
func (s *Server) writeRelease(w http.ResponseWriter, r *http.Request, u *store.User, rp *store.Repo) error {
	rel, err := s.F.Store.Release(r.Context(), rp.ID, r.PathValue("name"))
	if err != nil {
		return err
	}
	files, err := s.F.ReleaseFiles(r.Context(), u, rp, rel.Tag)
	if err != nil {
		return err
	}
	writeJSON(w, 200, s.releaseJSON(rel, files[rel.ID]))
	return nil
}

func (s *Server) updateRelease(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	var req struct{ Title, Notes *string }
	if err := decode(r, &req); err != nil {
		return err
	}
	rel, err := s.F.Store.Release(r.Context(), rp.ID, r.PathValue("name"))
	if err != nil {
		return err
	}
	if req.Title != nil {
		rel.Title = *req.Title
	}
	if req.Notes != nil {
		rel.Notes = *req.Notes
	}
	if err := s.F.UpdateRelease(r.Context(), u, rp, rel.Tag, rel.Title, rel.Notes); err != nil {
		return err
	}
	return s.writeRelease(w, r, u, rp)
}

func (s *Server) deleteRelease(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	return noContent(w, s.F.DeleteRelease(r.Context(), u, rp, r.PathValue("name"), queryBool(r, "files")))
}

func (s *Server) createRelease(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	var req struct{ Tag, Target, Title, Notes string }
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Tag == "" {
		return fmt.Errorf("tag is required")
	}
	rel, err := s.F.CreateRelease(r.Context(), u, rp, req.Tag, req.Target, req.Title, req.Notes)
	if err != nil {
		return err
	}
	writeJSON(w, 201, map[string]any{"tag": rel.Tag, "title": rel.Title})
	return nil
}

// ---------------------------------------------------------------- CI

func (s *Server) run(r *http.Request, u *store.User) (*store.Repo, *store.Run, error) {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return nil, nil, err
	}
	n, err := pathInt(r, "n")
	if err != nil {
		return nil, nil, err
	}
	run, err := s.F.Store.RunByNumber(r.Context(), rp.ID, n)
	return rp, run, err
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var runs []*store.Run
	if v := r.URL.Query().Get("pr"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("pr must be the number of a pull request")
		}
		if runs, err = s.F.PRRunList(r.Context(), u, rp, n, limit); err != nil {
			return err
		}
	} else if runs, err = s.F.Store.Runs(r.Context(), rp.ID, limit); err != nil {
		return err
	}
	out := []runDTO{}
	for _, run := range runs {
		d := toRun(run)
		if p := s.F.ParentRunLink(r.Context(), u, run); p != nil {
			d.ParentRunID, d.ParentRepo, d.ParentRunNumber = p.RunID, p.Repo, p.Number
		}
		out = append(out, d)
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) triggerRun(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	var req struct {
		Ref      string            `json:"ref"`
		Pipeline string            `json:"pipeline"`
		Inputs   map[string]string `json:"inputs"`
		Env      map[string]string `json:"env"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	runs, err := s.F.TriggerManualWithOptions(r.Context(), u, rp, req.Ref, req.Pipeline, req.Inputs, req.Env)
	if err != nil {
		return err
	}
	out := []runDTO{}
	for _, run := range runs {
		out = append(out, toRun(run))
	}
	writeJSON(w, 201, out)
	return nil
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	jobs, err := s.F.Store.JobHistory(r.Context(), run.ID)
	if err != nil {
		return err
	}
	d := toRun(run)
	if p := s.F.ParentRunLink(r.Context(), u, run); p != nil {
		d.ParentRunID, d.ParentRepo, d.ParentRunNumber = p.RunID, p.Repo, p.Number
	}
	waiting := s.F.WaitingFor(r.Context(), rp, run, jobs)
	children := s.F.ChildRunLinks(r.Context(), u, jobs)
	for _, j := range jobs {
		x := toJob(j)
		if links := children[j.ID]; len(links) > 0 {
			x.ChildRunID, x.ChildRepo, x.ChildRunNumber, x.ChildStatus = links[0].RunID, links[0].Repo, links[0].Number, links[0].Status
			for _, ln := range links {
				x.ChildRuns = append(x.ChildRuns, childRunDTO{
					RunID: ln.RunID, Repo: ln.Repo, Number: ln.Number, Pipeline: ln.Pipeline, Status: ln.Status,
				})
			}
		}
		if j.Archived {
			d.History = append(d.History, x)
			continue
		}
		x.Waiting = waiting[j.ID]
		d.Jobs = append(d.Jobs, x)
	}
	if reps, err := s.F.RunReports(r.Context(), u, rp, run); err == nil && len(reps) > 0 {
		sum := forge.SummarizeReports(reps)
		d.ReportSummary = &sum
		d.Reports = toJobReports(reps)
	}
	writeJSON(w, 200, d)
	return nil
}

func (s *Server) listRunReports(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	reps, err := s.F.RunReports(r.Context(), u, rp, run)
	if err != nil {
		return err
	}
	writeJSON(w, 200, toJobReports(reps))
	return nil
}

func (s *Server) listReportTrends(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	trends, err := s.F.ReportTrends(r.Context(), u, rp, q.Get("ref"), q.Get("pipeline"), limit)
	if err != nil {
		return err
	}
	writeJSON(w, 200, trends)
	return nil
}

func (s *Server) pipelineAnalytics(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	days := forge.DefaultAnalyticsDays
	if v := q.Get("days"); v != "" {
		if days, err = strconv.Atoi(v); err != nil || days == 0 {
			return fmt.Errorf("days must be 1 to %d", forge.MaxAnalyticsDays)
		}
	}
	a, err := s.F.PipelineAnalytics(r.Context(), u, rp, forge.AnalyticsQuery{Days: days, Ref: q.Get("ref"), Pipeline: q.Get("pipeline")})
	if err != nil {
		return err
	}
	writeJSON(w, 200, a)
	return nil
}

func (s *Server) approveRun(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	if err := s.F.ApproveRun(r.Context(), u, rp, run); err != nil {
		return err
	}
	w.WriteHeader(202)
	return nil
}

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	if err := s.F.CancelRun(r.Context(), u, rp, run); err != nil {
		return err
	}
	w.WriteHeader(202)
	return nil
}

func (s *Server) rerunRun(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	failed := r.URL.Query().Get("failed") == "true"
	if err := s.F.RerunRun(r.Context(), u, rp, run, failed); err != nil {
		return err
	}
	w.WriteHeader(202)
	return nil
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	if err := s.F.CancelJob(r.Context(), u, rp, run, id); err != nil {
		return err
	}
	w.WriteHeader(202)
	return nil
}

func (s *Server) startJob(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	j, err := s.F.StartJob(r.Context(), u, rp, run, id)
	if err != nil {
		return err
	}
	writeJSON(w, 202, toJob(j))
	return nil
}

func (s *Server) retryJob(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	nj, err := s.F.RetryJob(r.Context(), u, rp, run, id)
	if err != nil {
		return err
	}
	writeJSON(w, 202, toJob(nj))
	return nil
}

func (s *Server) debugJob(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	if _, err := s.F.AuthorizeJobDebug(r.Context(), u, rp, run, id); err != nil {
		return err
	}
	if !isDebugUpgrade(r) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", ci.DebugUpgradeProtocol)
		writeJSON(w, http.StatusUpgradeRequired, map[string]string{
			"error": fmt.Sprintf("HTTP upgrade required (Upgrade: %s), or attach over SSH with: %s", ci.DebugUpgradeProtocol, s.F.DebugCommand(rp, run.Number, id)),
		})
		return nil
	}
	q := r.URL.Query()
	cols, _ := strconv.Atoi(q.Get("cols"))
	rows, _ := strconv.Atoi(q.Get("rows"))
	ptyReq := q.Get("pty") == "1" || strings.EqualFold(q.Get("pty"), "true")
	sess, err := s.F.StartJobDebug(r.Context(), u, rp, run, id, forge.DebugOptions{
		PTY:  ptyReq,
		Term: q.Get("term"),
		Cols: cols,
		Rows: rows,
	})
	if err != nil {
		return err
	}
	defer sess.Close()
	clientConn, err := upgradeDebugConn(w)
	if err != nil {
		return err
	}
	defer clientConn.Close()
	_ = sess.Bridge(r.Context(), clientConn)
	return nil
}

// jobInRepo checks the job belongs to the repo in the URL.
func (s *Server) jobInRepo(r *http.Request, u *store.User) (*store.Job, error) {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return nil, err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	j, err := s.F.Store.JobByID(r.Context(), id)
	if err != nil {
		return nil, err
	}
	run, err := s.F.Store.RunByID(r.Context(), j.RunID)
	if err != nil || run.RepoID != rp.ID {
		return nil, store.ErrNotFound
	}
	return j, nil
}

// getJobLog returns the log; with ?follow=true it streams until the job ends.
func (s *Server) getJobLog(w http.ResponseWriter, r *http.Request, u *store.User) error {
	j, err := s.jobInRepo(r, u)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.URL.Query().Get("follow") != "true" {
		b, err := s.F.Logs.Read(j.ID)
		if err != nil {
			return err
		}
		w.Write(b)
		return nil
	}
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	st, err := s.F.FollowLog(r.Context(), rp, j, forge.LogOptions{User: func(context.Context) (*store.User, error) {
		pr, err := s.authenticate(r)
		if err != nil || pr.user == nil {
			return nil, err
		}
		return pr.user, pr.user.Grant.Require("ci", store.AccessRead)
	}})
	if err != nil {
		return err
	}
	defer st.Close()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		if fl != nil {
			fl.Flush() // the first time only the headers
		}
		n, err := st.Read(buf)
		if err == io.EOF || r.Context().Err() != nil {
			return nil
		}
		if err != nil {
			// Break the connection: a proper end would look like all of the log.
			panic(http.ErrAbortHandler)
		}
		if _, err := w.Write(buf[:n]); err != nil {
			return nil
		}
	}
}

func artifactDTO(a store.Artifact) map[string]any {
	m := map[string]any{
		"id":         a.ID,
		"job_id":     a.JobID,
		"attempt":    a.Attempt,
		"name":       a.Name,
		"size":       a.Size,
		"archive":    a.Archive,
		"kept":       a.Kept,
		"protected":  a.Protected,
		"created_at": a.CreatedAt,
	}
	if a.SHA256 != "" {
		m["sha256"] = a.SHA256
	}
	if a.Compression != "" {
		m["compression"] = a.Compression
	}
	if !a.ExpiresAt.IsZero() {
		m["expires_at"] = a.ExpiresAt
	}
	if a.MetaJSON != "" && a.MetaJSON != "{}" {
		var meta any
		if json.Unmarshal([]byte(a.MetaJSON), &meta) == nil {
			m["meta"] = meta
		}
	}
	return m
}

func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request, u *store.User) error {
	_, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	as, err := s.F.Store.RunArtifacts(r.Context(), run.ID)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(as))
	for _, a := range as {
		out = append(out, artifactDTO(a))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) deleteArtifact(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	return noContent(w, s.F.DeleteArtifact(r.Context(), u, rp, id))
}

func (s *Server) keepArtifact(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	var req struct {
		Kept *bool `json:"kept"`
	}
	if r.ContentLength > 0 {
		if err := decode(r, &req); err != nil {
			return err
		}
	}
	kept := true
	if req.Kept != nil {
		kept = *req.Kept
	}
	a, err := s.F.SetArtifactKept(r.Context(), u, rp, id, kept)
	if err != nil {
		return err
	}
	writeJSON(w, 200, artifactDTO(*a))
	return nil
}

func (s *Server) browseArtifact(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	a, entries, err := s.F.BrowseArtifact(r.Context(), u, rp, id)
	if err != nil {
		return err
	}
	if entries == nil {
		entries = []forge.ArtifactEntry{}
	}
	writeJSON(w, 200, map[string]any{"artifact": artifactDTO(*a), "files": entries})
	return nil
}

func (s *Server) getArtifactEntry(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	entryPath := r.PathValue("path")
	a, rc, size, err := s.F.OpenArtifactEntry(r.Context(), u, rp, id, entryPath)
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", strings.TrimLeft(entryPath[strings.LastIndex(entryPath, "/")+1:], "/")))
	storage.Serve(w, r, rc, entryPath, a.CreatedAt, size)
	return nil
}

func (s *Server) getLatestArtifact(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	a, _, err := s.F.LatestArtifact(r.Context(), u, rp, q.Get("ref"), q.Get("pipeline"), r.PathValue("job"), r.PathValue("name"))
	if err != nil {
		return err
	}
	rc, size, err := s.F.OpenArtifact(r.Context(), a)
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", a.Name))
	if a.SHA256 != "" {
		w.Header().Set("X-FRG-SHA256", a.SHA256)
		w.Header().Set("ETag", `"`+a.SHA256+`"`)
	}
	storage.Serve(w, r, rc, a.Name, a.CreatedAt, size)
	return nil
}

func (s *Server) listCaches(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	entries, err := s.F.ListCaches(r.Context(), u, rp)
	if err != nil {
		return err
	}
	usage, err := s.F.CacheUsage(r.Context(), rp)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(entries))
	for _, c := range entries {
		m := map[string]any{
			"id":           c.ID,
			"key":          c.CacheKey,
			"os_arch":      c.OSArch,
			"size":         c.Size,
			"compression":  c.Compression,
			"sha256":       c.SHA256,
			"created_at":   c.CreatedAt,
			"last_used_at": c.LastUsedAt,
		}
		if !c.ExpiresAt.IsZero() {
			m["expires_at"] = c.ExpiresAt
		}
		out = append(out, m)
	}
	writeJSON(w, 200, map[string]any{"usage": usage, "caches": out})
	return nil
}

func (s *Server) deleteCache(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	return noContent(w, s.F.DeleteCache(r.Context(), u, rp, id))
}

func (s *Server) purgeCaches(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	n, err := s.F.PurgeRepoCaches(r.Context(), u, rp)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]int{"deleted": n})
	return nil
}

func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	a, err := s.F.Store.ArtifactByID(r.Context(), id)
	if err != nil {
		return err
	}
	j, err := s.F.Store.JobByID(r.Context(), a.JobID)
	if err != nil {
		return err
	}
	run, err := s.F.Store.RunByID(r.Context(), j.RunID)
	if err != nil || run.RepoID != rp.ID {
		return store.ErrNotFound
	}
	rc, size, err := s.F.OpenArtifact(r.Context(), a)
	if err != nil {
		return err
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", a.Name))
	if a.SHA256 != "" {
		w.Header().Set("X-FRG-SHA256", a.SHA256)
		w.Header().Set("ETag", `"`+a.SHA256+`"`)
	}
	storage.Serve(w, r, rc, a.Name, a.CreatedAt, size)
	return nil
}

func secretsJSON(ss []forge.SecretInfo) []map[string]any {
	out := []map[string]any{}
	for _, sc := range ss {
		m := map[string]any{"name": sc.Name, "updated_at": sc.UpdatedAt, "scope": "repo", "protected": sc.Protected}
		if sc.Owner != "" {
			m["scope"], m["owner"], m["overridden"] = "owner", sc.Owner, sc.Overridden
		}
		out = append(out, m)
	}
	return out
}

func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	ss, err := s.F.RepoSecrets(r.Context(), u, rp)
	if err != nil {
		return err
	}
	writeJSON(w, 200, secretsJSON(ss))
	return nil
}

// secretReq: without a value, only the protection changes; without protected,
// an existing secret keeps what it has.
type secretReq struct {
	Value     *string `json:"value"`
	Protected *bool   `json:"protected"`
}

func (q secretReq) value() string {
	if q.Value == nil {
		return ""
	}
	return *q.Value
}

func (s *Server) putSecret(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	var req secretReq
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Value == nil && req.Protected != nil {
		err = s.F.ProtectRepoSecret(r.Context(), u, rp, r.PathValue("name"), *req.Protected)
	} else {
		err = s.F.SetRepoSecret(r.Context(), u, rp, r.PathValue("name"), req.value(), req.Protected)
	}
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := s.F.DeleteRepoSecret(r.Context(), u, rp, r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

// secretOwner resolves {name} for user/org-level secrets, which only that
// user, the org's owners and site admins may manage.
func (s *Server) secretOwner(r *http.Request, u *store.User) (*store.User, error) {
	if u == nil {
		return nil, errUnauthorized
	}
	o, err := s.F.Store.UserByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	if !s.F.CanManageOwnerSecrets(r.Context(), u, o) {
		return nil, forge.ErrForbidden
	}
	return o, nil
}

func (s *Server) listOwnerSecrets(w http.ResponseWriter, r *http.Request, u *store.User) error {
	o, err := s.secretOwner(r, u)
	if err != nil {
		return err
	}
	ss, err := s.F.OwnerSecrets(r.Context(), u, o)
	if err != nil {
		return err
	}
	writeJSON(w, 200, secretsJSON(ss))
	return nil
}

func (s *Server) putOwnerSecret(w http.ResponseWriter, r *http.Request, u *store.User) error {
	o, err := s.secretOwner(r, u)
	if err != nil {
		return err
	}
	var req secretReq
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Value == nil && req.Protected != nil {
		err = s.F.ProtectOwnerSecret(r.Context(), u, o, r.PathValue("secret"), *req.Protected)
	} else {
		err = s.F.SetOwnerSecret(r.Context(), u, o, r.PathValue("secret"), req.value(), req.Protected)
	}
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) deleteOwnerSecret(w http.ResponseWriter, r *http.Request, u *store.User) error {
	o, err := s.secretOwner(r, u)
	if err != nil {
		return err
	}
	if err := s.F.DeleteOwnerSecret(r.Context(), u, o, r.PathValue("secret")); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) listRunners(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil || !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return forge.ErrForbidden
	}
	rs, err := s.F.Store.Runners(r.Context())
	if err != nil {
		return err
	}
	out := []map[string]any{}
	for _, rn := range rs {
		out = append(out, s.runnerJSON(rn))
	}
	writeJSON(w, 200, out)
	return nil
}

// runnerJSON: repos is null if no list is set; config_repos is the one in
// ci.runner_repos, which applies as well.
func (s *Server) runnerJSON(rn *store.Runner) map[string]any {
	nz := func(l []string) []string {
		if l == nil {
			return []string{}
		}
		return l
	}
	scope := rn.Scope
	if scope == "" {
		scope = store.RunnerScopeInstance
	}
	out := map[string]any{
		"name":            rn.Name,
		"scope":           scope,
		"labels":          nz(rn.Labels),
		"reported_labels": nz(rn.Reported),
		"extra_labels":    nz(rn.Extra),
		"features":        nz(rn.Features),
		"os":              rn.OS,
		"arch":            rn.Arch,
		"executor":        rn.Executor,
		"concurrency":     rn.Concurrency,
		"max_memory":      rn.MaxMemory,
		"max_cpus":        rn.MaxCPUs,
		"active_jobs":     rn.ActiveJobs,
		"enabled":         rn.Enabled,
		"draining":        rn.Draining,
		"online":          rn.Online(),
		"version":         rn.Version,
		"last_seen":       optTime(rn.LastSeen),
		"protected":       rn.Protected,
		"repos":           rn.Repos,
		"config_repos":    s.F.Cfg.CI.RunnerRepos[rn.Name],
	}
	if rn.OwnerName != "" {
		out["owner"] = rn.OwnerName
	}
	if rn.RepoName != "" {
		out["repo"] = rn.RepoName
	}
	return out
}

// editRunner changes the labels an admin gives a runner (extra_labels) and
// which jobs it gets.
func (s *Server) editRunner(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil || !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return forge.ErrForbidden
	}
	var req struct {
		Labels    *[]string `json:"labels"`
		Enabled   *bool     `json:"enabled"`
		Draining  *bool     `json:"draining"`
		Repos     *[]string `json:"repos"` // empty: remove the list
		Protected *bool     `json:"protected"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	rn, err := s.F.Store.RunnerByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if req.Labels != nil {
		if err := s.F.SetRunnerLabels(r.Context(), u, rn.ID, *req.Labels); err != nil {
			return err
		}
	}
	if req.Repos != nil {
		if err := s.F.SetRunnerRepos(r.Context(), u, rn.ID, *req.Repos); err != nil {
			return err
		}
	}
	if req.Protected != nil {
		if err := s.F.SetRunnerProtected(r.Context(), u, rn.ID, *req.Protected); err != nil {
			return err
		}
	}
	if req.Enabled != nil {
		if err := s.F.SetRunnerEnabled(r.Context(), u, rn.ID, *req.Enabled); err != nil {
			return err
		}
	}
	if req.Draining != nil {
		if err := s.F.SetRunnerDraining(r.Context(), u, rn.ID, *req.Draining); err != nil {
			return err
		}
	}
	if rn, err = s.F.Store.RunnerByName(r.Context(), rn.Name); err != nil {
		return err
	}
	writeJSON(w, 200, s.runnerJSON(rn))
	return nil
}

func (s *Server) checkRunnerManageScope(u *store.User, rn *store.Runner) error {
	if u == nil {
		return errUnauthorized
	}
	if rn.Scope == "" || rn.Scope == store.RunnerScopeInstance {
		return u.Grant.Require("site-admin", store.AccessAdmin)
	}
	return u.Grant.Require("admin", store.AccessAdmin)
}

func (s *Server) drainRunner(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil {
		return errUnauthorized
	}
	rn, err := s.F.Store.RunnerByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return store.ErrNotFound
	}
	if !s.F.CanManageRunner(r.Context(), u, rn) {
		return store.ErrNotFound
	}
	if err := s.checkRunnerManageScope(u, rn); err != nil {
		return err
	}
	draining := true
	if r.ContentLength != 0 {
		var req struct {
			Draining *bool `json:"draining"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Draining != nil {
			draining = *req.Draining
		}
	}
	if err := s.F.SetRunnerDraining(r.Context(), u, rn.ID, draining); err != nil {
		return err
	}
	rn, err = s.F.Store.RunnerByName(r.Context(), rn.Name)
	if err != nil {
		return err
	}
	writeJSON(w, 200, s.runnerJSON(rn))
	return nil
}

func (s *Server) rotateRunnerToken(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil {
		return errUnauthorized
	}
	rn, err := s.F.Store.RunnerByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return store.ErrNotFound
	}
	if !s.F.CanManageRunner(r.Context(), u, rn) {
		return store.ErrNotFound
	}
	if err := s.checkRunnerManageScope(u, rn); err != nil {
		return err
	}
	tok, err := s.F.RotateRunnerToken(r.Context(), u, rn.ID)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]string{"name": rn.Name, "token": tok})
	return nil
}

func (s *Server) createRunner(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil || !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return forge.ErrForbidden
	}
	var req struct {
		Name      string
		Labels    []string
		Repos     []string
		Protected bool
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	tok, err := s.F.CreateRunner(r.Context(), u, req.Name, req.Labels, forge.RunnerAccess{Repos: req.Repos, Protected: req.Protected})
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]string{"name": req.Name, "scope": store.RunnerScopeInstance, "token": tok})
	return nil
}

func parseRegTokenReq(r *http.Request) (labels []string, protected bool, ttl time.Duration, err error) {
	if r.ContentLength == 0 {
		return nil, false, time.Hour, nil
	}
	var req struct {
		Labels    []string `json:"labels"`
		Protected bool     `json:"protected"`
		TTL       string   `json:"ttl"`
	}
	if err := decode(r, &req); err != nil {
		return nil, false, 0, err
	}
	ttl = time.Hour
	if strings.TrimSpace(req.TTL) != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil || d <= 0 {
			return nil, false, 0, fmt.Errorf("invalid ttl %q", req.TTL)
		}
		ttl = d
	}
	return req.Labels, req.Protected, ttl, nil
}

func (s *Server) createInstanceRegToken(w http.ResponseWriter, r *http.Request, u *store.User) error {
	labels, protected, ttl, err := parseRegTokenReq(r)
	if err != nil {
		return err
	}
	tok, rt, err := s.F.CreateRunnerRegToken(r.Context(), u, store.RunnerScopeInstance, nil, nil, labels, protected, ttl)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]any{"token": tok, "scope": rt.Scope, "expires_at": rt.ExpiresAt})
	return nil
}

func (s *Server) listOrgRunners(w http.ResponseWriter, r *http.Request, u *store.User) error {
	org, err := s.F.Store.UserByName(r.Context(), r.PathValue("org"))
	if err != nil {
		return err
	}
	rs, err := s.F.OrgRunners(r.Context(), u, org)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(rs))
	for _, rn := range rs {
		out = append(out, s.runnerJSON(rn))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) createOrgRunner(w http.ResponseWriter, r *http.Request, u *store.User) error {
	org, err := s.F.Store.UserByName(r.Context(), r.PathValue("org"))
	if err != nil {
		return err
	}
	var req struct {
		Name      string   `json:"name"`
		Labels    []string `json:"labels"`
		Protected bool     `json:"protected"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	tok, err := s.F.CreateOrgRunner(r.Context(), u, org, req.Name, req.Labels, req.Protected)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]string{"name": req.Name, "scope": store.RunnerScopeOrg, "owner": org.Name, "token": tok})
	return nil
}

func (s *Server) createOrgRegToken(w http.ResponseWriter, r *http.Request, u *store.User) error {
	org, err := s.F.Store.UserByName(r.Context(), r.PathValue("org"))
	if err != nil {
		return err
	}
	labels, protected, ttl, err := parseRegTokenReq(r)
	if err != nil {
		return err
	}
	tok, rt, err := s.F.CreateRunnerRegToken(r.Context(), u, store.RunnerScopeOrg, org, nil, labels, protected, ttl)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]any{"token": tok, "scope": rt.Scope, "owner": org.Name, "expires_at": rt.ExpiresAt})
	return nil
}

func (s *Server) listRepoRunners(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	rs, err := s.F.RepoRunners(r.Context(), u, rp)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(rs))
	for _, rn := range rs {
		out = append(out, s.runnerJSON(rn))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) createRepoRunner(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	var req struct {
		Name      string   `json:"name"`
		Labels    []string `json:"labels"`
		Protected bool     `json:"protected"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	tok, err := s.F.CreateRepoRunner(r.Context(), u, rp, req.Name, req.Labels, req.Protected)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]string{"name": req.Name, "scope": store.RunnerScopeRepo, "repo": rp.FullName(), "token": tok})
	return nil
}

func (s *Server) createRepoRegToken(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	labels, protected, ttl, err := parseRegTokenReq(r)
	if err != nil {
		return err
	}
	tok, rt, err := s.F.CreateRunnerRegToken(r.Context(), u, store.RunnerScopeRepo, nil, rp, labels, protected, ttl)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 201, map[string]any{"token": tok, "scope": rt.Scope, "repo": rp.FullName(), "expires_at": rt.ExpiresAt})
	return nil
}

func (s *Server) putFile(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	var req struct {
		Branch      string `json:"branch"`
		OldPath     string `json:"old_path"`
		Content     string `json:"content"`
		Encoding    string `json:"encoding"` // "" / "utf-8" (default) or "base64"
		Message     string `json:"message"`
		Expect      string `json:"expect"`
		NewBranch   string `json:"new_branch"`
		PullRequest bool   `json:"pull_request"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.PullRequest {
		if err := u.Grant.Require(store.ScopeIssues, store.AccessWrite); err != nil {
			return err
		}
	}
	var data []byte
	switch strings.ToLower(strings.TrimSpace(req.Encoding)) {
	case "", "utf-8", "utf8", "text":
		data = []byte(req.Content)
	case "base64":
		var derr error
		data, derr = base64.StdEncoding.DecodeString(req.Content)
		if derr != nil {
			return fmt.Errorf("invalid base64 content: %w", derr)
		}
	default:
		return fmt.Errorf("unsupported encoding %q (use utf-8 or base64)", req.Encoding)
	}
	res, err := s.F.EditFile(r.Context(), u, rp, forge.FileEdit{
		Branch:         req.Branch,
		OldPath:        req.OldPath,
		Path:           r.PathValue("path"),
		Content:        data,
		Message:        req.Message,
		Expect:         req.Expect,
		NewBranch:      req.NewBranch,
		PullRequest:    req.PullRequest,
		AllowOverwrite: true,
	})
	if err != nil {
		return err
	}
	out := map[string]any{"sha": res.SHA, "branch": res.Branch, "path": res.Path}
	if res.PR != nil {
		out["pull_request"] = res.PR.Number
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) deleteFileAPI(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	var req struct {
		Branch      string `json:"branch"`
		Message     string `json:"message"`
		Expect      string `json:"expect"`
		NewBranch   string `json:"new_branch"`
		PullRequest bool   `json:"pull_request"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			return err
		}
	}
	if req.Branch == "" {
		req.Branch = r.URL.Query().Get("branch")
	}
	if req.Message == "" {
		req.Message = r.URL.Query().Get("message")
	}
	if req.Expect == "" {
		req.Expect = r.URL.Query().Get("expect")
	}
	if req.PullRequest {
		if err := u.Grant.Require(store.ScopeIssues, store.AccessWrite); err != nil {
			return err
		}
	}
	res, err := s.F.DeleteFile(r.Context(), u, rp, forge.FileDelete{
		Branch:      req.Branch,
		Path:        r.PathValue("path"),
		Message:     req.Message,
		Expect:      req.Expect,
		NewBranch:   req.NewBranch,
		PullRequest: req.PullRequest,
	})
	if err != nil {
		return err
	}
	out := map[string]any{"sha": res.SHA, "branch": res.Branch, "path": res.Path}
	if res.PR != nil {
		out["pull_request"] = res.PR.Number
	}
	writeJSON(w, 200, out)
	return nil
}
