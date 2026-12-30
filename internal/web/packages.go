package web

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/store"
)

// Generic packages: arbitrary files addressed by owner/name/version/filename.
//
//	PUT    /api/packages/{owner}/generic/{name}/{version}/{file}   upload (body = content)
//	GET    /api/packages/{owner}/generic/{name}/{version}/{file}   download
//	DELETE /api/packages/{owner}/generic/{name}/{version}/{file}   delete a file
//	DELETE /api/packages/{owner}/generic/{name}/{version}          delete a version
//
// Files are immutable: uploading an existing file is a 409; delete it first.

var (
	pkgNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	pkgVersionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,99}$`)
	pkgFileRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,199}$`)
)

func (s *Server) packageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v2/", s.oci)
	g := "/api/packages/{owner}/generic/{name}/{version}"
	mux.HandleFunc("PUT "+g+"/{file}", s.genericHandler(s.genericPut))
	mux.HandleFunc("GET "+g+"/{file}", s.genericHandler(s.genericGet))
	mux.HandleFunc("DELETE "+g+"/{file}", s.genericHandler(s.genericDelete))
	mux.HandleFunc("DELETE "+g, s.genericHandler(s.genericDelete))
	s.linuxPackageRoutes(mux)
	s.langPackageRoutes(mux)

	h := func(pattern, scopes string, fn apiFunc) { mux.HandleFunc(pattern, s.api(scopes, fn)) }
	h("GET /api/v1/packages", "packages:read", s.listPackages)
	h("GET /api/v1/packages/{owner}", "packages:read", s.listPackages)
	h("GET /api/v1/packages/{owner}/usage", "packages:read", s.packageUsage)
	h("PUT /api/v1/packages/{owner}/quota", "site-admin", s.setPackageQuota)
	h("POST /api/v1/packages/gc", "site-admin", s.packageGC)
	h("GET /api/v1/packages/{owner}/{type}/{name...}", "packages:read", s.getPackage)
	h("PATCH /api/v1/packages/{owner}/{type}/{name...}", "packages:write", s.linkPackage)
}

type genericReq struct {
	actor forge.PkgActor
	owner *store.User
	name  string
	ver   string
	file  string
}

type genericFunc func(w http.ResponseWriter, r *http.Request, q *genericReq) error

func (s *Server) genericHandler(fn genericFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, err := s.pkgActor(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
			writeErr(w, fmt.Errorf("%w: %v", errUnauthorized, err))
			return
		}
		q := &genericReq{actor: a, name: r.PathValue("name"), ver: r.PathValue("version"), file: r.PathValue("file")}
		if !pkgNameRe.MatchString(q.name) || !pkgVersionRe.MatchString(q.ver) || (q.file != "" && !pkgFileRe.MatchString(q.file)) {
			writeErr(w, errors.New("invalid package name, version or file name (letters, digits, . _ - +)"))
			return
		}
		need := store.AccessRead
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			need = store.AccessWrite
		}
		lvl := store.AccessNone
		if q.owner, err = s.F.Store.UserByName(r.Context(), r.PathValue("owner")); err == nil {
			lvl = s.F.PackageAccess(r.Context(), a, q.owner, store.PkgGeneric, q.name)
		}
		if lvl < need {
			switch {
			case anonymous(a):
				w.Header().Set("WWW-Authenticate", `Basic realm="frg"`)
				writeErr(w, errUnauthorized)
			case lvl >= store.AccessRead || need == store.AccessWrite:
				writeErr(w, forge.ErrForbidden)
			default:
				writeErr(w, store.ErrNotFound)
			}
			return
		}
		if err := fn(w, r, q); err != nil {
			if errors.Is(err, store.ErrExists) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			if errors.Is(err, forge.ErrPackageTooLarge) || errors.Is(err, forge.ErrPackageQuotaExceeded) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
				return
			}
			writeErr(w, err)
		}
	}
}

func queryBool(r *http.Request, key string) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key))) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func (s *Server) genericPut(w http.ResponseWriter, r *http.Request, q *genericReq) error {
	pf, p, err := s.F.UploadGeneric(r.Context(), q.actor, q.owner, q.name, q.ver, q.file, r.Body, queryBool(r, "replace"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"package": p.FullName(), "version": q.ver, "file": q.file, "size": pf.Size,
		"sha256": strings.TrimPrefix(pf.Digest, "sha256:"),
		"url":    s.F.Cfg.HTTP.PublicURL + r.URL.Path,
	})
	return nil
}

func (s *Server) genericGet(w http.ResponseWriter, r *http.Request, q *genericReq) error {
	ctx := r.Context()
	p, err := s.F.Store.PackageByName(ctx, q.owner.ID, store.PkgGeneric, q.name)
	if err != nil {
		return err
	}
	f, err := s.F.Store.File(ctx, p.ID, q.ver, q.file)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", f.Filename))
	w.Header().Set("X-Checksum-Sha256", strings.TrimPrefix(f.Digest, "sha256:"))
	s.serveBlob(w, r, f.Digest, "application/octet-stream")
	return nil
}

func (s *Server) genericDelete(w http.ResponseWriter, r *http.Request, q *genericReq) error {
	ctx := r.Context()
	p, err := s.F.Store.PackageByName(ctx, q.owner.ID, store.PkgGeneric, q.name)
	if err != nil {
		return err
	}
	if err := s.F.DeletePackageVersion(ctx, q.actor, q.owner, p, q.ver, q.file); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---------------------------------------------------------------- JSON API

type packageJSON struct {
	Owner     string    `json:"owner"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	Repo      string    `json:"repository,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (s *Server) toPackageJSON(r *http.Request, p *store.Package) packageJSON {
	out := packageJSON{Owner: p.Owner, Name: p.Name, Type: p.Type, UpdatedAt: p.UpdatedAt}
	if repo := s.F.PackageRepo(r.Context(), p); repo != nil {
		out.Repo = repo.FullName()
	}
	return out
}

func (s *Server) listPackages(w http.ResponseWriter, r *http.Request, u *store.User) error {
	var owner *store.User
	if n := r.PathValue("owner"); n != "" {
		var err error
		if owner, err = s.F.Store.UserByName(r.Context(), n); err != nil {
			return err
		}
	}
	pkgs, err := s.F.VisiblePackages(r.Context(), forge.PkgActor{User: u}, owner)
	if err != nil {
		return err
	}
	out := []packageJSON{}
	for _, p := range pkgs {
		out = append(out, s.toPackageJSON(r, p))
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) getPackage(w http.ResponseWriter, r *http.Request, u *store.User) error {
	ctx := r.Context()
	p, _, _, err := s.F.ResolvePackage(ctx, forge.PkgActor{User: u}, r.PathValue("owner")+"/"+r.PathValue("name"), r.PathValue("type"))
	if err != nil {
		return err
	}
	out := map[string]any{"package": s.toPackageJSON(r, p)}
	switch p.Type {
	case store.PkgContainer:
		tags, _ := s.F.Store.Tags(ctx, p.ID)
		ts := []map[string]any{}
		for _, t := range tags {
			item := map[string]any{"tag": t.Name, "digest": t.Digest, "updated_at": t.UpdatedAt,
				"size": s.F.ImageSize(ctx, p, t.Digest)}
			if refs, err := s.F.Referrers(ctx, p.ID, t.Digest, ""); err == nil && len(refs) > 0 {
				rs := make([]map[string]any, 0, len(refs))
				for _, ref := range refs {
					rItem := map[string]any{
						"digest":        ref.Digest,
						"media_type":    ref.MediaType,
						"artifact_type": ref.ArtifactType,
						"size":          ref.Size,
						"created_at":    ref.CreatedAt,
					}
					if len(ref.Annotations) > 0 {
						rItem["annotations"] = ref.Annotations
					}
					rs = append(rs, rItem)
				}
				item["referrers"] = rs
			}
			ts = append(ts, item)
		}
		out["tags"] = ts
		out["pull"] = "docker pull " + s.F.ImageRef(p) + ":<tag>"
	case store.PkgDebian, store.PkgRPM, store.PkgAlpine:
		files, _ := s.F.Store.LinuxFiles(ctx, p.ID)
		fs := []map[string]any{}
		for _, f := range files {
			item := map[string]any{
				"version": f.Version, "arch": f.Arch, "file": f.Filename, "size": f.Size,
				"sha256": strings.TrimPrefix(f.Digest, "sha256:"), "created_at": f.CreatedAt, "by": f.Creator,
				"url": s.F.LinuxFileURL(p, f),
			}
			switch p.Type {
			case store.PkgDebian:
				item["distribution"] = f.Distribution
				item["component"] = f.Component
			case store.PkgRPM:
				if f.Distribution != "" {
					item["group"] = f.Distribution
				}
			case store.PkgAlpine:
				item["branch"] = f.Distribution
				item["repository"] = f.Component
			}
			fs = append(fs, item)
		}
		out["files"] = fs
		switch p.Type {
		case store.PkgDebian:
			out["repository"] = s.F.DebianBaseURL(p.Owner)
			out["key"] = s.F.DebianBaseURL(p.Owner) + "/repository.key"
		case store.PkgRPM:
			out["repository"] = s.F.RPMBaseURL(p.Owner, "")
			out["key"] = s.F.RPMBaseURL(p.Owner, "") + "/repository.key"
		case store.PkgAlpine:
			out["repository"] = fmt.Sprintf("%s/api/packages/%s/alpine", s.F.Cfg.HTTP.PublicURL, p.Owner)
			out["key"] = fmt.Sprintf("%s/api/packages/%s/alpine/key", s.F.Cfg.HTTP.PublicURL, p.Owner)
		}
	case store.PkgNPM:
		files, _ := s.F.Store.Files(ctx, p.ID)
		fs := []map[string]any{}
		for _, f := range files {
			fs = append(fs, map[string]any{"version": f.Version, "file": f.Filename, "size": f.Size,
				"sha256": strings.TrimPrefix(f.Digest, "sha256:"), "created_at": f.CreatedAt, "by": f.Creator,
				"url": s.F.NPMTarballURL(p.Owner, p.Name, f.Filename)})
		}
		out["files"] = fs
		tags, _ := s.F.Store.DistTags(ctx, p.ID)
		dt := map[string]string{}
		for _, t := range tags {
			dt[t.Tag] = t.Version
		}
		out["dist_tags"] = dt
		out["registry"] = s.F.NPMBaseURL(p.Owner) + "/"
	case store.PkgPyPI:
		files, _ := s.F.Store.Files(ctx, p.ID)
		fs := []map[string]any{}
		for _, f := range files {
			fs = append(fs, map[string]any{"version": f.Version, "file": f.Filename, "size": f.Size,
				"sha256": strings.TrimPrefix(f.Digest, "sha256:"), "created_at": f.CreatedAt, "by": f.Creator,
				"url": s.F.PyPIFileURL(p.Owner, p.Name, f.Version, f.Filename)})
		}
		out["files"] = fs
		out["index"] = s.F.PyPISimpleURL(p.Owner)
	case store.PkgGo:
		files, _ := s.F.Store.Files(ctx, p.ID)
		fs := []map[string]any{}
		for _, f := range files {
			fs = append(fs, map[string]any{"version": f.Version, "file": f.Filename, "size": f.Size,
				"sha256": strings.TrimPrefix(f.Digest, "sha256:"), "created_at": f.CreatedAt, "by": f.Creator,
				"url": s.F.GoZipURL(p.Owner, p.Name, f.Version)})
		}
		out["files"] = fs
		out["goproxy"] = s.F.GoBaseURL(p.Owner)
	default:
		files, _ := s.F.Store.Files(ctx, p.ID)
		fs := []map[string]any{}
		for _, f := range files {
			fs = append(fs, map[string]any{"version": f.Version, "file": f.Filename, "size": f.Size,
				"sha256": strings.TrimPrefix(f.Digest, "sha256:"), "created_at": f.CreatedAt, "by": f.Creator,
				"url": s.F.GenericURL(p, f.Version, f.Filename)})
		}
		out["files"] = fs
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Server) linkPackage(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil {
		return errUnauthorized
	}
	ctx := r.Context()
	p, owner, _, err := s.F.ResolvePackage(ctx, forge.PkgActor{User: u}, r.PathValue("owner")+"/"+r.PathValue("name"), r.PathValue("type"))
	if err != nil {
		return err
	}
	var req struct {
		Repository string `json:"repository"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if _, err := s.F.LinkPackageRepo(ctx, u, owner, p, req.Repository); err != nil {
		return err
	}
	writeJSON(w, 200, s.toPackageJSON(r, p))
	return nil
}

func (s *Server) packageUsage(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil {
		return errUnauthorized
	}
	owner, err := s.F.Store.UserByName(r.Context(), r.PathValue("owner"))
	if err != nil {
		return err
	}
	usage, err := s.F.PackageUsage(r.Context(), u, owner)
	if err != nil {
		return err
	}
	writeJSON(w, 200, usage)
	return nil
}

func (s *Server) setPackageQuota(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil {
		return errUnauthorized
	}
	ctx := r.Context()
	owner, err := s.F.Store.UserByName(ctx, r.PathValue("owner"))
	if err != nil {
		return err
	}
	cur, err := s.F.Store.OwnerPackageSettings(ctx, owner.ID)
	if err != nil {
		return err
	}
	var req struct {
		MaxBytes     *int64 `json:"max_bytes"`
		KeepDays     *int   `json:"keep_days"`
		KeepVersions *int   `json:"keep_versions"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.MaxBytes != nil {
		cur.MaxBytes = *req.MaxBytes
	}
	if req.KeepDays != nil {
		cur.KeepDays = *req.KeepDays
	}
	if req.KeepVersions != nil {
		cur.KeepVersions = *req.KeepVersions
	}
	if err := s.F.SetOwnerPackageSettings(ctx, u, owner, cur); err != nil {
		return err
	}
	usage, err := s.F.PackageUsage(ctx, u, owner)
	if err != nil {
		return err
	}
	writeJSON(w, 200, usage)
	return nil
}

func (s *Server) packageGC(w http.ResponseWriter, r *http.Request, u *store.User) error {
	if u == nil {
		return errUnauthorized
	}
	expired, err := s.F.AdminExpirePackages(r.Context(), u)
	if err != nil {
		return err
	}
	st, err := s.F.AdminGCPackages(r.Context(), u)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{
		"expired":   expired,
		"blobs":     st.Blobs,
		"bytes":     st.Bytes,
		"links":     st.Links,
		"uploads":   st.Uploads,
		"packages":  st.Packages,
		"referrers": st.Referrers,
	})
	return nil
}
