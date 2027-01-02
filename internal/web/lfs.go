package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/gitx"
	"github.com/cooperspencer/frg/internal/storage"
	"github.com/cooperspencer/frg/internal/store"
)

// Git LFS API (https://github.com/git-lfs/git-lfs/blob/main/docs/api):
//
//	POST <repo>.git/info/lfs/objects/batch
//	PUT  <repo>.git/info/lfs/objects/<oid>      upload (write access, LFS enabled)
//	GET  <repo>.git/info/lfs/objects/<oid>      download
//	POST <repo>.git/info/lfs/locks              create lock (write access, LFS enabled)
//	GET  <repo>.git/info/lfs/locks              list locks (read access)
//	POST <repo>.git/info/lfs/locks/verify       verify locks (write access)
//	POST <repo>.git/info/lfs/locks/<id>/unlock  release lock (owner or admin+force)
//
// Credentials are the same as for git over HTTP (token as password, or the
// job token in CI), plus the short-lived tokens `git-lfs-authenticate` hands
// out over SSH.

const lfsMediaType = "application/vnd.git-lfs+json"

// isLFSRequest splits "/owner/repo.git/info/lfs/objects/batch".
func isLFSRequest(p string) (repo, rest string, ok bool) {
	p = strings.TrimPrefix(p, "/")
	i := strings.Index(p, "/info/lfs/")
	if i <= 0 {
		return "", "", false
	}
	return strings.TrimSuffix(p[:i], ".git"), p[i+len("/info/lfs"):], true
}

func lfsError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", lfsMediaType)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

// lfsAuth resolves the repository, authenticated actor (nil if anonymous/job),
// and whether the caller may write to it.
func (s *Server) lfsAuth(w http.ResponseWriter, r *http.Request, full string) (*store.Repo, *store.User, bool, bool) {
	ctx := r.Context()
	deny := func(err error) (*store.Repo, *store.User, bool, bool) {
		switch {
		case errors.Is(err, forge.ErrForbidden):
			lfsError(w, http.StatusForbidden, "permission denied")
		case errors.Is(err, store.ErrScope):
			lfsError(w, http.StatusForbidden, err.Error())
		case errors.Is(err, errUnauthorized):
			w.Header().Set("LFS-Authenticate", `Basic realm="frg"`)
			w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
			lfsError(w, http.StatusUnauthorized, "authentication required")
		default:
			lfsError(w, http.StatusNotFound, "repository not found")
		}
		return nil, nil, false, false
	}
	// tokens from `git-lfs-authenticate` over SSH
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer lfs.") {
		uid, rid, write, ok := s.F.VerifyLFSToken(strings.TrimPrefix(h, "Bearer "))
		if !ok {
			return deny(errUnauthorized)
		}
		u, err := s.F.Store.UserByID(ctx, uid)
		if err != nil || u.Suspended {
			return deny(errUnauthorized)
		}
		repo, acc, err := s.F.ResolveRepo(ctx, u, full, store.AccessRead)
		if err != nil || repo.ID != rid {
			return deny(store.ErrNotFound)
		}
		return repo, u, write && acc >= store.AccessWrite, true
	}
	pr, err := s.authenticate(r)
	if err != nil {
		return deny(errUnauthorized)
	}
	if pr.jobID != 0 {
		repo, err := s.jobRepo(ctx, pr.jobID, pr.jobAttempt)
		if err != nil || !strings.EqualFold(repo.FullName(), strings.TrimSuffix(strings.Trim(full, "/"), ".git")) {
			return deny(forge.ErrForbidden)
		}
		return repo, nil, false, true // job tokens are read-only
	}
	u := pr.user
	if u != nil && !u.Grant.Allows(store.ScopeCode, store.AccessRead) {
		u = nil // like an anonymous client
	}
	repo, acc, err := s.F.ResolveRepo(ctx, u, full, store.AccessRead)
	if err != nil {
		if pr.user != nil && u == nil {
			return deny(pr.user.Grant.Require(store.ScopeCode, store.AccessRead))
		}
		if u == nil {
			return deny(errUnauthorized)
		}
		return deny(err)
	}
	return repo, u, acc >= store.AccessWrite && u != nil && u.Grant.Allows(store.ScopeCode, store.AccessWrite), true
}

// lfsDenyWrite answers a write without permission: 401 for anonymous
// clients (so git-lfs asks for credentials), 403 otherwise.
func lfsDenyWrite(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		w.Header().Set("LFS-Authenticate", `Basic realm="frg"`)
		w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
		lfsError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	lfsError(w, http.StatusForbidden, "permission denied")
}

func (s *Server) serveLFS(w http.ResponseWriter, r *http.Request, full, rest string) {
	repo, actor, canWrite, ok := s.lfsAuth(w, r, full)
	if !ok {
		return
	}
	switch {
	case rest == "/objects/batch" && r.Method == http.MethodPost:
		s.lfsBatch(w, r, repo, canWrite)
	case strings.HasPrefix(rest, "/objects/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.lfsDownload(w, r, repo, strings.TrimPrefix(rest, "/objects/"))
	case strings.HasPrefix(rest, "/objects/") && r.Method == http.MethodPut:
		if !canWrite {
			lfsDenyWrite(w, r)
			return
		}
		s.lfsUpload(w, r, repo, strings.TrimPrefix(rest, "/objects/"))
	case rest == "/locks" && r.Method == http.MethodPost:
		s.lfsCreateLock(w, r, repo, actor, canWrite)
	case rest == "/locks" && r.Method == http.MethodGet:
		s.lfsListLocks(w, r, repo, actor)
	case rest == "/locks/verify" && r.Method == http.MethodPost:
		s.lfsVerifyLocks(w, r, repo, actor, canWrite)
	case strings.HasPrefix(rest, "/locks/") && strings.HasSuffix(rest, "/unlock") && r.Method == http.MethodPost:
		idStr := strings.TrimSuffix(strings.TrimPrefix(rest, "/locks/"), "/unlock")
		if idStr == "" || strings.Contains(idStr, "/") {
			lfsError(w, http.StatusNotFound, "not found")
			return
		}
		s.lfsUnlock(w, r, repo, actor, canWrite, idStr)
	default:
		lfsError(w, http.StatusNotFound, "not found")
	}
}

type lfsObject struct {
	OID           string                `json:"oid"`
	Size          int64                 `json:"size"`
	Authenticated bool                  `json:"authenticated,omitempty"`
	Actions       map[string]*lfsAction `json:"actions,omitempty"`
	Error         *lfsObjError          `json:"error,omitempty"`
}

type lfsAction struct {
	Href      string            `json:"href"`
	Header    map[string]string `json:"header,omitempty"`
	ExpiresIn int               `json:"expires_in,omitempty"`
}

type lfsObjError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// lfsBase is the URL the client reached us at, so object links work for
// runners and LAN clients as well as through the public URL. Only trusts
// X-Forwarded-Proto when the request arrived from a configured trusted proxy.
func (s *Server) lfsBase(r *http.Request) string {
	pub := strings.TrimRight(s.F.Cfg.HTTP.PublicURL, "/")
	if u, err := url.Parse(pub); err == nil && strings.EqualFold(u.Host, r.Host) {
		return pub
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if s.F.Cfg.IsTrustedProxy(r.RemoteAddr) {
		if p := r.Header.Get("X-Forwarded-Proto"); p == "https" || p == "http" {
			scheme = p
		}
	}
	return scheme + "://" + r.Host
}

const maxLFSBatchObjects = 1000

func (s *Server) lfsBatch(w http.ResponseWriter, r *http.Request, repo *store.Repo, canWrite bool) {
	var req struct {
		Operation string      `json:"operation"`
		Transfers []string    `json:"transfers"`
		Objects   []lfsObject `json:"objects"`
		HashAlgo  string      `json:"hash_algo"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		lfsError(w, http.StatusUnprocessableEntity, "invalid JSON")
		return
	}
	if len(req.Objects) > maxLFSBatchObjects {
		lfsError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("too many objects in batch (max %d)", maxLFSBatchObjects))
		return
	}
	if req.HashAlgo != "" && req.HashAlgo != "sha256" {
		lfsError(w, http.StatusConflict, "only sha256 is supported")
		return
	}
	if len(req.Transfers) > 0 && !contains(req.Transfers, "basic") {
		lfsError(w, http.StatusUnprocessableEntity, "only the basic transfer adapter is supported")
		return
	}
	switch req.Operation {
	case "download":
	case "upload":
		if repo.Archived {
			lfsError(w, http.StatusForbidden, forge.ErrArchived.Error())
			return
		}
		if !canWrite {
			lfsDenyWrite(w, r)
			return
		}
		if repo.Mirror {
			lfsError(w, http.StatusForbidden, s.F.ReadOnlyError(r.Context(), repo).Error())
			return
		}
		if !repo.LFS {
			lfsError(w, http.StatusForbidden, fmt.Sprintf("Git LFS is not enabled for %s. Enable it in the repository settings (TUI: Settings › e) or with: %s repo edit --lfs true %s",
				repo.FullName(), s.F.Cfg.SSHCommand(), repo.FullName()))
			return
		}
	default:
		lfsError(w, http.StatusUnprocessableEntity, "operation must be download or upload")
		return
	}
	header := map[string]string{}
	if h := r.Header.Get("Authorization"); h != "" {
		header["Authorization"] = h
	}
	base := s.lfsBase(r) + "/" + repo.FullName() + ".git/info/lfs/objects/"
	max := s.F.LFSMaxBytes()
	out := make([]lfsObject, 0, len(req.Objects))
	for _, o := range req.Objects {
		res := lfsObject{OID: o.OID, Size: o.Size, Authenticated: true}
		size, have := s.F.LFSHas(r.Context(), repo, o.OID)
		switch {
		case !gitx.ValidLFSOID(o.OID) || o.Size < 0:
			res.Error = &lfsObjError{422, "invalid object id or size"}
		case req.Operation == "download" && !have:
			res.Error = &lfsObjError{404, "object not found on the server"}
		case req.Operation == "download":
			res.Size = size
			res.Actions = map[string]*lfsAction{"download": {Href: base + o.OID, Header: header, ExpiresIn: 3600}}
		case have:
			// already stored for this repository: nothing to upload
		case max > 0 && o.Size > max:
			res.Error = &lfsObjError{422, fmt.Sprintf("object is larger than the server limit of %d MB", s.F.Cfg.LFS.MaxObjectMB)}
		default:
			res.Actions = map[string]*lfsAction{"upload": {Href: base + o.OID, Header: header, ExpiresIn: 3600}}
		}
		out = append(out, res)
	}
	w.Header().Set("Content-Type", lfsMediaType)
	json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "objects": out, "hash_algo": "sha256"})
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func (s *Server) lfsDownload(w http.ResponseWriter, r *http.Request, repo *store.Repo, oid string) {
	fh, size, err := s.F.OpenLFSObject(r.Context(), repo, oid)
	if err != nil {
		lfsError(w, http.StatusNotFound, "object not found")
		return
	}
	defer fh.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	storage.Serve(w, r, fh, oid, time.Time{}, size) // supports Range on local, streaming on S3
}

func (s *Server) lfsUpload(w http.ResponseWriter, r *http.Request, repo *store.Repo, oid string) {
	err := s.F.PutLFSObject(r.Context(), repo, oid, r.ContentLength, r.Body)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, forge.ErrLFSDisabled):
		lfsError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, forge.ErrLFSTooLarge):
		lfsError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, forge.ErrLFSMismatch):
		lfsError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		s.F.Log.Error().Err(err).Str("repo", repo.FullName()).Msg("lfs upload")
		lfsError(w, http.StatusInternalServerError, "upload failed")
	}
}

// ------------------------------------------------------------------ file locks

type lfsLockOwnerDTO struct {
	Name string `json:"name"`
}

type lfsLockDTO struct {
	ID       string          `json:"id"`
	Path     string          `json:"path"`
	LockedAt string          `json:"locked_at"`
	Owner    lfsLockOwnerDTO `json:"owner"`
}

func toLFSLockDTO(l *store.LFSLock) lfsLockDTO {
	return lfsLockDTO{
		ID:       strconv.FormatInt(l.ID, 10),
		Path:     l.Path,
		LockedAt: l.LockedAt.UTC().Format(time.RFC3339),
		Owner:    lfsLockOwnerDTO{Name: l.Owner},
	}
}

func toLFSLockDTOs(locks []*store.LFSLock) []lfsLockDTO {
	out := make([]lfsLockDTO, 0, len(locks))
	for _, l := range locks {
		out = append(out, toLFSLockDTO(l))
	}
	return out
}

func lfsJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", lfsMediaType)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) lfsCreateLock(w http.ResponseWriter, r *http.Request, repo *store.Repo, actor *store.User, canWrite bool) {
	if !canWrite || actor == nil {
		lfsDenyWrite(w, r)
		return
	}
	var req struct {
		Path string `json:"path"`
		Ref  *struct {
			Name string `json:"name"`
		} `json:"ref"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		lfsError(w, http.StatusUnprocessableEntity, "invalid JSON")
		return
	}
	refName := ""
	if req.Ref != nil {
		refName = req.Ref.Name
	}
	lock, err := s.F.CreateLFSLock(r.Context(), actor, repo, req.Path, refName)
	switch {
	case err == nil:
		lfsJSON(w, http.StatusCreated, map[string]any{"lock": toLFSLockDTO(lock)})
	case errors.Is(err, forge.ErrLFSLockConflict):
		resp := map[string]any{"message": "already created lock"}
		if lock != nil {
			resp["lock"] = toLFSLockDTO(lock)
		}
		lfsJSON(w, http.StatusConflict, resp)
	case errors.Is(err, forge.ErrLFSDisabled), errors.Is(err, forge.ErrForbidden):
		lfsError(w, http.StatusForbidden, err.Error())
	default:
		lfsError(w, http.StatusUnprocessableEntity, err.Error())
	}
}

func (s *Server) lfsListLocks(w http.ResponseWriter, r *http.Request, repo *store.Repo, actor *store.User) {
	q := r.URL.Query()
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			lfsError(w, http.StatusUnprocessableEntity, "invalid limit")
			return
		}
		limit = n
	}
	locks, nextCursor, err := s.F.ListLFSLocks(r.Context(), actor, repo, q.Get("path"), q.Get("id"), q.Get("cursor"), limit)
	if err != nil {
		if errors.Is(err, forge.ErrForbidden) {
			lfsError(w, http.StatusForbidden, err.Error())
			return
		}
		lfsError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	resp := map[string]any{"locks": toLFSLockDTOs(locks)}
	if nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	lfsJSON(w, http.StatusOK, resp)
}

func (s *Server) lfsVerifyLocks(w http.ResponseWriter, r *http.Request, repo *store.Repo, actor *store.User, canWrite bool) {
	if !canWrite || actor == nil {
		lfsDenyWrite(w, r)
		return
	}
	var req struct {
		Cursor string `json:"cursor"`
		Limit  int    `json:"limit"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		lfsError(w, http.StatusUnprocessableEntity, "invalid JSON")
		return
	}
	if req.Limit < 0 {
		lfsError(w, http.StatusUnprocessableEntity, "invalid limit")
		return
	}
	ours, theirs, nextCursor, err := s.F.VerifyLFSLocks(r.Context(), actor, repo, req.Cursor, req.Limit)
	if err != nil {
		if errors.Is(err, forge.ErrForbidden) {
			lfsError(w, http.StatusForbidden, err.Error())
			return
		}
		lfsError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	resp := map[string]any{
		"ours":   toLFSLockDTOs(ours),
		"theirs": toLFSLockDTOs(theirs),
	}
	if nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	lfsJSON(w, http.StatusOK, resp)
}

func (s *Server) lfsUnlock(w http.ResponseWriter, r *http.Request, repo *store.Repo, actor *store.User, canWrite bool, idStr string) {
	if !canWrite || actor == nil {
		lfsDenyWrite(w, r)
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		lfsError(w, http.StatusNotFound, "lock not found")
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		lfsError(w, http.StatusUnprocessableEntity, "invalid JSON")
		return
	}
	lock, err := s.F.DeleteLFSLock(r.Context(), actor, repo, id, req.Force)
	switch {
	case err == nil:
		lfsJSON(w, http.StatusOK, map[string]any{"lock": toLFSLockDTO(lock)})
	case errors.Is(err, store.ErrNotFound), errors.Is(err, forge.ErrNotFound):
		lfsError(w, http.StatusNotFound, "lock not found")
	case errors.Is(err, forge.ErrForbidden):
		lfsError(w, http.StatusForbidden, err.Error())
	default:
		lfsError(w, http.StatusUnprocessableEntity, err.Error())
	}
}

// ------------------------------------------------------------------ REST API

func (s *Server) listLFSLocksAPI(w http.ResponseWriter, r *http.Request, u *store.User) error {
	rp, err := s.repo(r, u, store.AccessRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return fmt.Errorf("invalid limit")
		}
		limit = n
	}
	locks, nextCursor, err := s.F.ListLFSLocks(r.Context(), u, rp, q.Get("path"), q.Get("id"), q.Get("cursor"), limit)
	if err != nil {
		return err
	}
	resp := map[string]any{"locks": toLFSLockDTOs(locks)}
	if nextCursor != "" {
		resp["next_cursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) createLFSLockAPI(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	var req struct {
		Path string `json:"path"`
		Ref  string `json:"ref"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	lock, err := s.F.CreateLFSLock(r.Context(), u, rp, req.Path, req.Ref)
	if errors.Is(err, forge.ErrLFSLockConflict) {
		resp := map[string]any{"error": err.Error()}
		if lock != nil {
			resp["lock"] = toLFSLockDTO(lock)
		}
		writeJSON(w, http.StatusConflict, resp)
		return nil
	}
	if err != nil {
		if errors.Is(err, forge.ErrLFSDisabled) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return nil
		}
		return err
	}
	writeJSON(w, http.StatusCreated, toLFSLockDTO(lock))
	return nil
}

func (s *Server) deleteLFSLockAPI(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if err := needUser(u); err != nil {
		return err
	}
	rp, err := s.repo(r, u, store.AccessWrite)
	if err != nil {
		return err
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return err
	}
	force := r.URL.Query().Get("force") == "true" || r.URL.Query().Get("force") == "1"
	if !force {
		var req struct {
			Force bool `json:"force"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		force = req.Force
	}
	if _, err := s.F.DeleteLFSLock(r.Context(), u, rp, id, force); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
