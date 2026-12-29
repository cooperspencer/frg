package web

import (
	"net/http"
	"strconv"
	"time"

	"github.com/cooperspencer/frg/internal/store"
)

type environmentDTO struct {
	Name              string     `json:"name"`
	URL               string     `json:"url,omitempty"`
	Refs              []string   `json:"refs"`
	Approvers         []string   `json:"approvers"`
	RequiredApprovals int        `json:"required_approvals"`
	WaitSeconds       int        `json:"wait_seconds"`
	AllowSelfApprove  bool       `json:"allow_self_approve"`
	ProtectedOnly     bool       `json:"protected_only"`
	Locked            bool       `json:"locked"`
	State             string     `json:"state"`
	Ephemeral         bool       `json:"ephemeral,omitempty"`
	PRNumber          int64      `json:"pr_number,omitempty"`
	SourceRef         string     `json:"source_ref,omitempty"`
	OnStopJob         string     `json:"on_stop_job,omitempty"`
	AutoStopSeconds   int        `json:"auto_stop_seconds,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	StoppedAt         *time.Time `json:"stopped_at,omitempty"`
	StoppedBy         string     `json:"stopped_by,omitempty"`
	Created           time.Time  `json:"created_at"`
	Updated           time.Time  `json:"updated_at"`
}

func toEnvironment(e store.Environment) environmentDTO {
	refs := e.Refs
	if refs == nil {
		refs = []string{}
	}
	approvers := e.Approvers
	if approvers == nil {
		approvers = []string{}
	}
	return environmentDTO{
		Name:              e.Name,
		URL:               e.URL,
		Refs:              refs,
		Approvers:         approvers,
		RequiredApprovals: e.RequiredApprovals,
		WaitSeconds:       e.WaitSeconds,
		AllowSelfApprove:  e.AllowSelfApprove,
		ProtectedOnly:     e.ProtectedOnly,
		Locked:            e.Locked,
		State:             e.State,
		Ephemeral:         e.Ephemeral,
		PRNumber:          e.PRNumber,
		SourceRef:         e.SourceRef,
		OnStopJob:         e.OnStopJob,
		AutoStopSeconds:   e.AutoStopSeconds,
		ExpiresAt:         optTime(e.ExpiresAt),
		StoppedAt:         optTime(e.StoppedAt),
		StoppedBy:         e.StoppedBy,
		Created:           e.CreatedAt,
		Updated:           e.UpdatedAt,
	}
}

type deploymentDTO struct {
	ID            int64      `json:"id"`
	Environment   string     `json:"environment"`
	Run           int64      `json:"run"`
	JobID         int64      `json:"job_id"`
	Attempt       int        `json:"attempt"`
	SHA           string     `json:"sha"`
	Ref           string     `json:"ref"`
	URL           string     `json:"url,omitempty"`
	Action        string     `json:"action,omitempty"`
	StopReason    string     `json:"stop_reason,omitempty"`
	Actor         string     `json:"actor,omitempty"`
	Approver      string     `json:"approver,omitempty"`
	RejectedBy    string     `json:"rejected_by,omitempty"`
	RejectComment string     `json:"reject_comment,omitempty"`
	RollbackOf    int64      `json:"rollback_of,omitempty"`
	Status        string     `json:"status"`
	Created       time.Time  `json:"created_at"`
	Approved      *time.Time `json:"approved_at,omitempty"`
	Started       *time.Time `json:"started_at,omitempty"`
	Finished      *time.Time `json:"finished_at,omitempty"`
}

func toDeployment(d store.Deployment) deploymentDTO {
	return deploymentDTO{
		ID:            d.ID,
		Environment:   d.Environment,
		Run:           d.RunNumber,
		JobID:         d.JobID,
		Attempt:       d.Attempt,
		SHA:           d.SHA,
		Ref:           d.Ref,
		URL:           d.URL,
		Action:        d.Action,
		StopReason:    d.StopReason,
		Actor:         d.Actor,
		Approver:      d.Approver,
		RejectedBy:    d.RejectedBy,
		RejectComment: d.RejectComment,
		RollbackOf:    d.RollbackOf,
		Status:        d.Status,
		Created:       d.CreatedAt,
		Approved:      optTime(d.ApprovedAt),
		Started:       optTime(d.StartedAt),
		Finished:      optTime(d.FinishedAt),
	}
}

func (s *Server) listEnvironments(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	envs, err := s.F.Environments(r.Context(), u, rp)
	if err != nil {
		return err
	}
	out := make([]environmentDTO, 0, len(envs))
	for _, e := range envs {
		out = append(out, toEnvironment(e))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) getEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	e, err := s.F.Environment(r.Context(), u, rp, r.PathValue("env"))
	if err != nil {
		return err
	}
	writeJSON(w, 200, toEnvironment(e))
	return nil
}

func (s *Server) putEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	var req struct {
		URL               string   `json:"url"`
		Refs              []string `json:"refs"`
		Approvers         []string `json:"approvers"`
		RequiredApprovals int      `json:"required_approvals"`
		WaitSeconds       int      `json:"wait_seconds"`
		AllowSelfApprove  bool     `json:"allow_self_approve"`
		ProtectedOnly     bool     `json:"protected_only"`
		Locked            bool     `json:"locked"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	e, err := s.F.SetEnvironment(r.Context(), u, rp, store.Environment{
		Name:              r.PathValue("env"),
		URL:               req.URL,
		Refs:              req.Refs,
		Approvers:         req.Approvers,
		RequiredApprovals: req.RequiredApprovals,
		WaitSeconds:       req.WaitSeconds,
		AllowSelfApprove:  req.AllowSelfApprove,
		ProtectedOnly:     req.ProtectedOnly,
		Locked:            req.Locked,
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, toEnvironment(e))
	return nil
}

func (s *Server) deleteEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := s.F.DeleteEnvironment(r.Context(), u, rp, r.PathValue("env")); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) listEnvironmentSecrets(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	ss, err := s.F.EnvironmentSecrets(r.Context(), u, rp, r.PathValue("env"))
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(ss))
	for _, sc := range ss {
		out = append(out, map[string]any{"name": sc.Name, "updated_at": sc.UpdatedAt, "scope": "environment", "environment": r.PathValue("env")})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) putEnvironmentSecret(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	var req struct {
		Value string `json:"value"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if err := s.F.SetEnvironmentSecret(r.Context(), u, rp, r.PathValue("env"), r.PathValue("name"), req.Value); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) deleteEnvironmentSecret(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := s.F.DeleteEnvironmentSecret(r.Context(), u, rp, r.PathValue("env"), r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) listDeployments(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	envName := r.PathValue("env")
	if envName == "" {
		envName = q.Get("env")
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	ds, err := s.F.Deployments(r.Context(), u, rp, envName, limit, before)
	if err != nil {
		return err
	}
	out := make([]deploymentDTO, 0, len(ds))
	for _, d := range ds {
		out = append(out, toDeployment(d))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) listEnvironmentVariables(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	vars, err := s.F.EnvironmentVariables(r.Context(), u, rp, r.PathValue("env"))
	if err != nil {
		return err
	}
	writeJSON(w, 200, vars)
	return nil
}

func (s *Server) putEnvironmentVariable(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	var req struct {
		Value string `json:"value"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if err := s.F.SetEnvironmentVariable(r.Context(), u, rp, r.PathValue("env"), r.PathValue("name"), req.Value); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) deleteEnvironmentVariable(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	if err := s.F.DeleteEnvironmentVariable(r.Context(), u, rp, r.PathValue("env"), r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s *Server) stopEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			return err
		}
	}
	e, err := s.F.StopEnvironment(r.Context(), u, rp, r.PathValue("env"), req.Reason)
	if err != nil {
		return err
	}
	writeJSON(w, 200, toEnvironment(e))
	return nil
}

func (s *Server) lockEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessAdmin)
	if err != nil {
		return err
	}
	locked := true
	if r.Body != nil && r.ContentLength != 0 {
		var req struct {
			Locked *bool `json:"locked"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if req.Locked != nil {
			locked = *req.Locked
		}
	}
	e, err := s.F.SetEnvironmentLocked(r.Context(), u, rp, r.PathValue("env"), locked)
	if err != nil {
		return err
	}
	writeJSON(w, 200, toEnvironment(e))
	return nil
}

func (s *Server) listDeploymentAudit(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	envName := r.PathValue("env")
	if envName == "" {
		envName = q.Get("env")
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	entries, err := s.F.DeploymentAudit(r.Context(), u, rp, envName, limit)
	if err != nil {
		return err
	}
	writeJSON(w, 200, entries)
	return nil
}

func (s *Server) approveDeployment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	j, err := s.F.ApproveDeployment(r.Context(), u, rp, run, id)
	if err != nil {
		return err
	}
	writeJSON(w, 202, toJob(j))
	return nil
}

func (s *Server) rejectDeployment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, run, err := s.run(r, u)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	var req struct {
		Comment string `json:"comment"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			return err
		}
	}
	j, err := s.F.RejectDeployment(r.Context(), u, rp, run, id, req.Comment)
	if err != nil {
		return err
	}
	writeJSON(w, 202, toJob(j))
	return nil
}

func (s *Server) rollbackDeployment(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	dep, err := s.F.RollbackDeployment(r.Context(), u, rp, r.PathValue("env"), id)
	if err != nil {
		return err
	}
	writeJSON(w, 202, toDeployment(*dep))
	return nil
}
