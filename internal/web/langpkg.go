package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/cooperspencer/frg/internal/forge"
	"github.com/cooperspencer/frg/internal/langpkg"
	"github.com/cooperspencer/frg/internal/store"
)

// Language package registries served under /api/packages/{owner}/:
//
// npm:
//   PUT    /api/packages/{owner}/npm/{pkg}
//   GET    /api/packages/{owner}/npm/{pkg}
//   GET    /api/packages/{owner}/npm/{pkg}/-/{filename}
//   GET    /api/packages/{owner}/npm/-/package/{pkg}/dist-tags
//   PUT    /api/packages/{owner}/npm/-/package/{pkg}/dist-tags/{tag}
//   DELETE /api/packages/{owner}/npm/-/package/{pkg}/dist-tags/{tag}
//
// PyPI (PEP 503 / PEP 691 + twine upload):
//   POST   /api/packages/{owner}/pypi[/]
//   GET    /api/packages/{owner}/pypi/simple[/]
//   GET    /api/packages/{owner}/pypi/simple/{name}[/]
//   GET    /api/packages/{owner}/pypi/files/{name}/{version}/{filename}
//
// Go module proxy (GOPROXY):
//   PUT    /api/packages/{owner}/go/upload[?replace=1]
//   PUT    /api/packages/{owner}/go/{module...}/@v/{version}.zip[?replace=1]
//   GET    /api/packages/{owner}/go/{module...}/@v/list
//   GET    /api/packages/{owner}/go/{module...}/@v/{version}.info
//   GET    /api/packages/{owner}/go/{module...}/@v/{version}.mod
//   GET    /api/packages/{owner}/go/{module...}/@v/{version}.zip
//   GET    /api/packages/{owner}/go/{module...}/@latest

func (s *Server) langPackageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/packages/{owner}/npm", s.npmDispatch)
	mux.HandleFunc("/api/packages/{owner}/npm/", s.npmDispatch)
	mux.HandleFunc("/api/packages/{owner}/pypi", s.pypiDispatch)
	mux.HandleFunc("/api/packages/{owner}/pypi/", s.pypiDispatch)
	mux.HandleFunc("/api/packages/{owner}/go", s.goDispatch)
	mux.HandleFunc("/api/packages/{owner}/go/", s.goDispatch)
}

func (s *Server) langOwner(w http.ResponseWriter, r *http.Request) (forge.PkgActor, *store.User, bool) {
	if dotSegments(r.URL.Path) {
		writeErr(w, errors.New("invalid path"))
		return forge.PkgActor{}, nil, false
	}
	a, err := s.pkgActor(r)
	if err != nil {
		writeAuthChallenge(w, err)
		return forge.PkgActor{}, nil, false
	}
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
	if anonymous(a) && (!isRead || !s.F.Cfg.AnonymousRead) {
		writeAuthChallenge(w, nil)
		return forge.PkgActor{}, nil, false
	}
	owner, err := s.F.Store.UserByName(r.Context(), r.PathValue("owner"))
	if err != nil {
		writeErr(w, store.ErrNotFound)
		return forge.PkgActor{}, nil, false
	}
	if !isRead && !s.F.CanStagePackageUpload(r.Context(), a, owner) {
		writeErr(w, forge.ErrForbidden)
		return forge.PkgActor{}, nil, false
	}
	return a, owner, true
}

func writeLangErr(w http.ResponseWriter, a forge.PkgActor, isWrite bool, err error) {
	switch {
	case errors.Is(err, forge.ErrForbidden):
		if anonymous(a) {
			writeAuthChallenge(w, nil)
		} else if isWrite {
			writeErr(w, forge.ErrForbidden)
		} else {
			writeErr(w, store.ErrNotFound)
		}
	case errors.Is(err, store.ErrExists):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, forge.ErrPackageTooLarge), errors.Is(err, forge.ErrPackageQuotaExceeded):
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
	case errors.Is(err, forge.ErrDigestMismatch):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeErr(w, err)
	}
}

// ---------------------------------------------------------------- npm

func (s *Server) npmDispatch(w http.ResponseWriter, r *http.Request) {
	a, owner, ok := s.langOwner(w, r)
	if !ok {
		return
	}
	base := "/api/packages/" + r.PathValue("owner") + "/npm"
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, base), "/")
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

	if rest == "-/ping" {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		writeBytes(w, r, "application/json", []byte(`{}`))
		return
	}

	// Dist-tags: /-/package/{pkg}/dist-tags[/{tag}]
	if tail, ok := strings.CutPrefix(rest, "-/package/"); ok {
		var pkgName, tag string
		if strings.HasSuffix(tail, "/dist-tags") {
			pkgName = strings.TrimSuffix(tail, "/dist-tags")
		} else if p, t, found := strings.Cut(tail, "/dist-tags/"); found && !strings.Contains(t, "/") {
			pkgName, tag = p, t
		} else {
			writeErr(w, store.ErrNotFound)
			return
		}

		switch r.Method {
		case http.MethodGet, http.MethodHead:
			if tag != "" {
				writeErr(w, store.ErrNotFound)
				return
			}
			tags, err := s.F.NPMDistTags(r.Context(), a, owner, pkgName)
			if err != nil {
				writeLangErr(w, a, false, err)
				return
			}
			b, _ := json.Marshal(tags)
			writeBytes(w, r, "application/json", b)
		case http.MethodPut:
			if tag == "" {
				writeErr(w, store.ErrNotFound)
				return
			}
			raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
			if err != nil {
				writeErr(w, err)
				return
			}
			ver := strings.TrimSpace(string(raw))
			if strings.HasPrefix(ver, `"`) {
				var parsed string
				if err := json.Unmarshal([]byte(ver), &parsed); err != nil {
					writeErr(w, fmt.Errorf("invalid dist-tag version JSON: %w", err))
					return
				}
				ver = parsed
			}
			tags, err := s.F.SetNPMDistTag(r.Context(), a, owner, pkgName, tag, ver)
			if err != nil {
				writeLangErr(w, a, true, err)
				return
			}
			writeJSON(w, http.StatusOK, tags)
		case http.MethodDelete:
			if tag == "" {
				writeErr(w, store.ErrNotFound)
				return
			}
			if err := s.F.DeleteNPMDistTag(r.Context(), a, owner, pkgName, tag); err != nil {
				writeLangErr(w, a, true, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	// Tarball download: /{pkg}/-/{filename}
	if !strings.HasPrefix(rest, "-/") {
		if pkgName, filename, ok := strings.Cut(rest, "/-/"); ok {
			if !isRead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if strings.Contains(filename, "/") {
				writeErr(w, store.ErrNotFound)
				return
			}
			pf, err := s.F.NPMTarball(r.Context(), a, owner, pkgName, filename)
			if err != nil {
				writeLangErr(w, a, false, err)
				return
			}
			w.Header().Set("X-Checksum-Sha256", strings.TrimPrefix(pf.Digest, "sha256:"))
			s.serveBlob(w, r, pf.Digest, "application/gzip")
			return
		}
	}

	if rest == "" || strings.HasPrefix(rest, "-/") {
		writeErr(w, store.ErrNotFound)
		return
	}

	// Package metadata (GET/HEAD) or publish (PUT): /{pkg}
	pkgName := rest
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		doc, err := s.F.NPMPackument(r.Context(), a, owner, pkgName)
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		b, err := json.Marshal(doc)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeBytes(w, r, "application/json", b)
	case http.MethodPut:
		p, versions, err := s.F.PublishNPM(r.Context(), a, owner, pkgName, r.Body)
		if err != nil {
			writeLangErr(w, a, true, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"ok":       true,
			"id":       p.Name,
			"versions": versions,
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// ---------------------------------------------------------------- PyPI

const (
	maxPyPIFormFields    = 64
	maxPyPIFormFieldSize = 64 << 10 // 64 KiB per text field
)

func (s *Server) pypiDispatch(w http.ResponseWriter, r *http.Request) {
	a, owner, ok := s.langOwner(w, r)
	if !ok {
		return
	}
	base := "/api/packages/" + r.PathValue("owner") + "/pypi"
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, base), "/")
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

	// Upload: POST /api/packages/{owner}/pypi[/]
	if rest == "" {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.pypiUpload(w, r, a, owner)
		return
	}

	// Simple Index root: GET /api/packages/{owner}/pypi/simple[/]
	if rest == "simple" {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		projects, hasHidden, err := s.F.PyPISimpleRoot(r.Context(), a, owner)
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		if len(projects) == 0 && hasHidden && anonymous(a) {
			writeAuthChallenge(w, nil)
			return
		}
		if langpkg.WantsPyPIJSON(r.Header.Get("Accept")) {
			writeBytes(w, r, "application/vnd.pypi.simple.v1+json", langpkg.BuildPyPISimpleRootJSON(projects))
			return
		}
		writeBytes(w, r, "text/html; charset=utf-8", langpkg.BuildPyPISimpleRootHTML(projects))
		return
	}

	// Simple Index project: GET /api/packages/{owner}/pypi/simple/{name}[/]
	if name, ok := strings.CutPrefix(rest, "simple/"); ok {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if name == "" || strings.Contains(name, "/") {
			writeErr(w, store.ErrNotFound)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		normName, files, err := s.F.PyPISimpleProject(r.Context(), a, owner, name)
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		if langpkg.WantsPyPIJSON(r.Header.Get("Accept")) {
			writeBytes(w, r, "application/vnd.pypi.simple.v1+json", langpkg.BuildPyPISimpleProjectJSON(normName, files))
			return
		}
		writeBytes(w, r, "text/html; charset=utf-8", langpkg.BuildPyPISimpleProjectHTML(normName, files))
		return
	}

	// File download: GET /api/packages/{owner}/pypi/files/{name}/{version}/{filename}
	if tail, ok := strings.CutPrefix(rest, "files/"); ok {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		parts := strings.Split(tail, "/")
		if len(parts) != 3 {
			writeErr(w, store.ErrNotFound)
			return
		}
		pf, err := s.F.PyPIFile(r.Context(), a, owner, parts[0], parts[1], parts[2])
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", pf.Filename))
		w.Header().Set("X-Checksum-Sha256", strings.TrimPrefix(pf.Digest, "sha256:"))
		s.serveBlob(w, r, pf.Digest, langpkg.PyPIContentType(pf.Filename))
		return
	}

	writeErr(w, store.ErrNotFound)
}

func (s *Server) pypiUpload(w http.ResponseWriter, r *http.Request, a forge.PkgActor, owner *store.User) {
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, fmt.Errorf("expected multipart/form-data upload: %w", err))
		return
	}

	var (
		action     string
		params     = forge.PyPIUploadParams{Replace: queryBool(r, "replace")}
		stagedPath string
		fieldCount int
	)
	defer func() {
		if stagedPath != "" {
			os.Remove(stagedPath)
		}
	}()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeErr(w, fmt.Errorf("read multipart upload: %w", err))
			return
		}
		fieldCount++
		if fieldCount > maxPyPIFormFields {
			part.Close()
			writeErr(w, errors.New("too many multipart form fields"))
			return
		}

		name := part.FormName()
		if name == "content" {
			if stagedPath != "" {
				part.Close()
				writeErr(w, errors.New("multiple content files in upload"))
				return
			}
			fn := part.FileName()
			if fn == "" || strings.ContainsAny(fn, `/\`) {
				part.Close()
				writeErr(w, fmt.Errorf("invalid uploaded filename %q", fn))
				return
			}
			tmp, _, err := s.F.StageBlob(part)
			part.Close()
			if err != nil {
				writeLangErr(w, a, true, err)
				return
			}
			stagedPath = tmp
			params.Filename = fn
			continue
		}

		val, err := io.ReadAll(io.LimitReader(part, maxPyPIFormFieldSize+1))
		part.Close()
		if err != nil {
			writeErr(w, err)
			return
		}
		if len(val) > maxPyPIFormFieldSize {
			writeErr(w, fmt.Errorf("form field %q exceeds maximum size", name))
			return
		}
		sv := strings.TrimSpace(string(val))
		switch name {
		case ":action":
			action = sv
		case "name":
			params.Name = sv
		case "version":
			params.Version = sv
		case "sha256_digest":
			params.SHA256 = sv
		case "md5_digest":
			params.MD5 = sv
		case "requires_python":
			params.RequiresPython = sv
		case "summary":
			params.Summary = sv
		case "metadata_version":
			params.MetadataVersion = sv
		case "filetype":
			params.FileType = sv
		case "pyversion":
			params.PyVersion = sv
		}
	}

	if action != "" && action != "file_upload" {
		writeErr(w, fmt.Errorf("unsupported PyPI action %q", action))
		return
	}
	if stagedPath == "" {
		writeErr(w, errors.New("missing content file in multipart upload"))
		return
	}

	tmp := stagedPath
	stagedPath = ""
	pf, p, err := s.F.UploadPyPI(r.Context(), a, owner, params, tmp)
	if err != nil {
		writeLangErr(w, a, true, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"package": p.FullName(),
		"version": pf.Version,
		"file":    pf.Filename,
		"size":    pf.Size,
		"sha256":  strings.TrimPrefix(pf.Digest, "sha256:"),
		"url":     s.F.PyPIFileURL(owner.Name, p.Name, pf.Version, pf.Filename),
	})
}

// ---------------------------------------------------------------- Go module proxy

func (s *Server) goDispatch(w http.ResponseWriter, r *http.Request) {
	a, owner, ok := s.langOwner(w, r)
	if !ok {
		return
	}
	base := "/api/packages/" + r.PathValue("owner") + "/go"
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, base), "/")
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead

	// Upload with inferred module@version from zip: PUT /api/packages/{owner}/go/upload
	if rest == "upload" {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		pf, meta, err := s.F.UploadGoModule(r.Context(), a, owner, "", "", r.Body, queryBool(r, "replace"))
		if err != nil {
			writeLangErr(w, a, true, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"module":  meta.Module,
			"version": pf.Version,
			"size":    pf.Size,
			"sha256":  strings.TrimPrefix(pf.Digest, "sha256:"),
			"time":    meta.Time,
			"url":     s.F.GoZipURL(owner.Name, meta.Module, pf.Version),
		})
		return
	}

	// Latest version info: GET /{module...}/@latest
	if escMod, ok := strings.CutSuffix(rest, "/@latest"); ok {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mod, err := langpkg.UnescapeGoPath(escMod)
		if err != nil {
			writeErr(w, err)
			return
		}
		ver, meta, err := s.F.GoModuleLatest(r.Context(), a, owner, mod)
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		b, _ := json.Marshal(struct {
			Version string `json:"Version"`
			Time    string `json:"Time"`
		}{Version: ver, Time: meta.Time})
		writeBytes(w, r, "application/json", b)
		return
	}

	// Versioned endpoints: /{module...}/@v/{list|{ver}.info|{ver}.mod|{ver}.zip}
	escMod, tail, ok := strings.Cut(rest, "/@v/")
	if !ok || escMod == "" || tail == "" || strings.Contains(tail, "/") {
		writeErr(w, store.ErrNotFound)
		return
	}
	mod, err := langpkg.UnescapeGoPath(escMod)
	if err != nil {
		writeErr(w, err)
		return
	}

	if tail == "list" {
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		versions, err := s.F.GoModuleList(r.Context(), a, owner, mod)
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		body := strings.Join(versions, "\n") + "\n"
		writeBytes(w, r, "text/plain; charset=utf-8", []byte(body))
		return
	}

	switch {
	case strings.HasSuffix(tail, ".zip"):
		ver, err := langpkg.UnescapeGoPath(strings.TrimSuffix(tail, ".zip"))
		if err != nil {
			writeErr(w, err)
			return
		}
		switch r.Method {
		case http.MethodPut:
			pf, meta, err := s.F.UploadGoModule(r.Context(), a, owner, mod, ver, r.Body, queryBool(r, "replace"))
			if err != nil {
				writeLangErr(w, a, true, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{
				"module":  meta.Module,
				"version": pf.Version,
				"size":    pf.Size,
				"sha256":  strings.TrimPrefix(pf.Digest, "sha256:"),
				"time":    meta.Time,
				"url":     s.F.GoZipURL(owner.Name, meta.Module, pf.Version),
			})
		case http.MethodGet, http.MethodHead:
			pf, _, err := s.F.GoModuleVersion(r.Context(), a, owner, mod, ver)
			if err != nil {
				writeLangErr(w, a, false, err)
				return
			}
			w.Header().Set("X-Checksum-Sha256", strings.TrimPrefix(pf.Digest, "sha256:"))
			s.serveBlob(w, r, pf.Digest, "application/zip")
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}

	case strings.HasSuffix(tail, ".info"):
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		ver, err := langpkg.UnescapeGoPath(strings.TrimSuffix(tail, ".info"))
		if err != nil {
			writeErr(w, err)
			return
		}
		_, meta, err := s.F.GoModuleVersion(r.Context(), a, owner, mod, ver)
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		b, _ := json.Marshal(struct {
			Version string `json:"Version"`
			Time    string `json:"Time"`
		}{Version: ver, Time: meta.Time})
		writeBytes(w, r, "application/json", b)

	case strings.HasSuffix(tail, ".mod"):
		if !isRead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		ver, err := langpkg.UnescapeGoPath(strings.TrimSuffix(tail, ".mod"))
		if err != nil {
			writeErr(w, err)
			return
		}
		_, meta, err := s.F.GoModuleVersion(r.Context(), a, owner, mod, ver)
		if err != nil {
			writeLangErr(w, a, false, err)
			return
		}
		writeBytes(w, r, "text/plain; charset=utf-8", []byte(meta.GoMod))

	default:
		writeErr(w, store.ErrNotFound)
	}
}
