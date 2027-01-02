package web

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/cooperspencer/frg/internal/ci"
	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

func noContent(w http.ResponseWriter, err error) error {
	if err == nil {
		w.WriteHeader(http.StatusNoContent)
	}
	return err
}

func (s *Server) deleteNamed(remove func(context.Context, *store.User, *store.Repo, string) error) apiFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) error {
		repo, err := s.repo(r, u, store.AccessWrite)
		if err != nil {
			return err
		}
		return noContent(w, remove(r.Context(), u, repo, r.PathValue("name")))
	}
}

func (s *Server) watchRepo(w http.ResponseWriter, r *http.Request, u *store.User) error {
	repo, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	return noContent(w, s.F.WatchRepo(r.Context(), u, repo, r.Method == http.MethodPut))
}

func (s *Server) watchIssue(w http.ResponseWriter, r *http.Request, u *store.User) error {
	repo, i, err := s.issue(r, u)
	if err != nil {
		return err
	}
	return noContent(w, s.F.WatchIssue(r.Context(), u, repo, i, r.Method == http.MethodPut))
}

func (s *Server) readNotifications(w http.ResponseWriter, r *http.Request, u *store.User) error {
	return noContent(w, s.F.ReadNotifications(r.Context(), u))
}

func (s *Server) manageSite(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return forge.ErrForbidden
	}
	ctx := r.Context()
	if r.Method == http.MethodPost {
		var req struct {
			Name, Key, Access string
			Admin             bool
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		user, err := s.F.AdminCreateUserWithAccess(ctx, u, req.Name, req.Key, req.Access, req.Admin)
		if err != nil {
			return err
		}
		writeJSON(w, 201, toUser(user, false))
		return nil
	}
	if name := r.PathValue("runner"); name != "" {
		runner, err := s.F.Store.RunnerByName(ctx, name)
		if err != nil {
			return err
		}
		return noContent(w, s.F.DeleteRunner(ctx, u, runner.ID))
	}
	target, err := s.F.Store.UserByName(ctx, r.PathValue("name"))
	if err != nil {
		return err
	}
	return noContent(w, s.F.DeleteUser(ctx, u, target))
}

func (s *Server) suspendUserAPI(suspended bool) apiFunc {
	return func(w http.ResponseWriter, r *http.Request, u *store.User) error {
		if !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
			return forge.ErrForbidden
		}
		target, err := s.F.Store.UserByName(r.Context(), r.PathValue("name"))
		if err != nil {
			return err
		}
		return noContent(w, s.F.SuspendUser(r.Context(), u, target, suspended))
	}
}

func (s *Server) revokeUserSessionsAPI(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return forge.ErrForbidden
	}
	target, err := s.F.Store.UserByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	return noContent(w, s.F.RevokeUserSessions(r.Context(), u, target))
}

func (s *Server) revokeUserTokensAPI(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return forge.ErrForbidden
	}
	target, err := s.F.Store.UserByName(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	return noContent(w, s.F.RevokeUserTokens(r.Context(), u, target))
}

func (s *Server) listAuditLogsAPI(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if !u.SiteAdmin() || (u.Grant != nil && len(u.Grant.Repos) > 0) {
		return forge.ErrForbidden
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	entries, err := s.F.ListAuditLogs(r.Context(), u, limit)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"id":         e.ID,
			"actor":      e.Actor,
			"action":     e.Action,
			"target":     e.Target,
			"outcome":    e.Outcome,
			"remote_ip":  e.RemoteIP,
			"detail":     e.Detail,
			"created_at": e.CreatedAt,
		})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) members(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	org, err := s.F.Store.UserByName(ctx, r.PathValue("org"))
	if err != nil || !org.IsOrg {
		return store.ErrNotFound
	}
	if !s.F.CanViewOrg(ctx, u, org) {
		return forge.ErrForbidden
	}
	name := r.PathValue("user")
	switch r.Method {
	case http.MethodPut:
		var req struct{ Role string }
		if err := decode(r, &req); err != nil {
			return err
		}
		return noContent(w, s.F.SetOrgMember(ctx, u, org, name, cmp.Or(req.Role, "member")))
	case http.MethodDelete:
		target, err := s.F.Store.UserByName(ctx, name)
		if err != nil {
			return err
		}
		return noContent(w, s.F.RemoveOrgMember(ctx, u, org, target.ID))
	}
	members, err := s.F.Store.OrgMembers(ctx, org.ID)
	if err != nil {
		return err
	}
	out := []map[string]string{}
	for _, m := range members {
		out = append(out, map[string]string{"name": m.User.Name, "role": m.Role})
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) sshKeys(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	// A new login key can exercise every permission of the account.
	if u.Grant != nil && !u.Grant.Full {
		return forge.ErrForbidden
	}
	ctx := r.Context()
	var req struct{ Key, Access string }
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		if err := decode(r, &req); err != nil {
			return err
		}
	}
	switch r.Method {
	case http.MethodGet:
		keys, err := s.F.Store.SSHKeys(ctx, u.ID)
		if err != nil {
			return err
		}
		out := []map[string]any{}
		for _, k := range keys {
			out = append(out, map[string]any{"id": k.ID, "title": k.Title, "key": k.PublicKey, "fingerprint": k.Fingerprint, "access": k.Access, "created_at": k.CreatedAt})
		}
		writeJSON(w, 200, out)
		return nil
	case http.MethodPost:
		return noContent(w, s.F.AddKeyWithAccess(ctx, u, u, req.Key, req.Access))
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	if r.Method == http.MethodPatch {
		return noContent(w, s.F.SetKeyAccess(ctx, u, id, req.Access))
	}
	return noContent(w, s.F.DeleteKey(ctx, u, id))
}

func (s *Server) lintPipelines(w http.ResponseWriter, r *http.Request, u *store.User) error {
	repo, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	g := s.F.Git(repo)
	_, sha, err := s.F.FindRef(r.Context(), repo, r.URL.Query().Get("ref"))
	if err != nil {
		return err
	}
	pipes, errs := s.F.CI.LintPipelines(r.Context(), g, sha)
	out := map[string]any{}
	for file, p := range pipes {
		out[file] = map[string]any{"warnings": p.Warnings, "stages": p.Stages, "inputs": p.Inputs, "jobs": p.Expand(p.Name)}
	}
	for file, err := range errs {
		out[file] = map[string]string{"error": err.Error()}
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) lintRawPipeline(w http.ResponseWriter, r *http.Request, u *store.User) error {
	repo, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	var raw []byte
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var req struct {
			YAML string `json:"yaml"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		raw = []byte(req.YAML)
	} else {
		body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil {
			return err
		}
		raw = body
	}
	p, err := s.F.LintRawPipeline(r.Context(), u, repo, raw)
	if err != nil {
		writeJSON(w, 200, map[string]any{"valid": false, "error": err.Error()})
		return nil
	}
	writeJSON(w, 200, map[string]any{
		"valid":    true,
		"name":     p.Name,
		"version":  p.Version,
		"stages":   p.Stages,
		"inputs":   p.Inputs,
		"warnings": p.Warnings,
		"jobs":     p.Expand(p.Name),
	})
	return nil
}

func (s *Server) planPipelines(w http.ResponseWriter, r *http.Request, u *store.User) error {
	repo, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	var req ci.PlanRequest
	if r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			return err
		}
	}
	ref := cmp.Or(req.Ref, r.URL.Query().Get("ref"), repo.DefaultBranch)
	plans, err := s.F.PlanPipelines(r.Context(), u, repo, ref, req)
	if err != nil {
		return err
	}
	writeJSON(w, 200, plans)
	return nil
}

func (s *Server) repoSchedules(w http.ResponseWriter, r *http.Request, u *store.User) error {
	repo, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	scheds, err := s.F.RepoSchedules(r.Context(), u, repo)
	if err != nil {
		return err
	}
	writeJSON(w, 200, scheds)
	return nil
}

func (s *Server) activeQueue(w http.ResponseWriter, r *http.Request, u *store.User) error {
	limit := 100
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	items, err := s.F.ActiveQueue(r.Context(), u, limit)
	if err != nil {
		return err
	}
	type queueItemDTO struct {
		Repo      string `json:"repo"`
		RunNumber int64  `json:"run_number"`
		Pipeline  string `json:"pipeline"`
		Ref       string `json:"ref"`
		Job       jobDTO `json:"job"`
	}
	out := make([]queueItemDTO, 0, len(items))
	for _, it := range items {
		out = append(out, queueItemDTO{
			Repo:      it.Repo,
			RunNumber: it.RunNumber,
			Pipeline:  it.Pipeline,
			Ref:       it.Ref,
			Job:       toJob(it.Job),
		})
	}
	writeJSON(w, 200, out)
	return nil
}
