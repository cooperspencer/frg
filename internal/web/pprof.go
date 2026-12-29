package web

import (
	"errors"
	"net/http"
	"net/http/pprof"

	"github.com/cooperspencer/frg/internal/forge"
)

// pprofRoutes mounts Go pprof endpoints behind service-layer authorization.
// Called only when cfg.Pprof.Enabled is true.
func (s *Server) pprofRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /debug/pprof/", s.authPprof(pprof.Index))
	mux.HandleFunc("GET /debug/pprof/cmdline", s.authPprof(pprof.Cmdline))
	mux.HandleFunc("GET /debug/pprof/profile", s.authPprof(pprof.Profile))
	mux.HandleFunc("GET /debug/pprof/symbol", s.authPprof(pprof.Symbol))
	mux.HandleFunc("POST /debug/pprof/symbol", s.authPprof(pprof.Symbol))
	mux.HandleFunc("GET /debug/pprof/trace", s.authPprof(pprof.Trace))
	mux.HandleFunc("GET /debug/pprof/{name}", s.authPprof(pprof.Index))
}

func (s *Server) authPprof(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pr, err := s.authenticate(r)
		if err != nil || pr.user == nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="frg pprof"`)
			writeErr(w, errUnauthorized)
			return
		}
		if err := s.F.AuthorizePprof("", pr.user); errors.Is(err, forge.ErrPprofOff) {
			http.NotFound(w, r)
			return
		} else if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}
