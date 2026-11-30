// Package server is garner's HTTP server: the public tree, the API, health
// endpoints and metrics (design sections 4, 13 and 14).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/avesst/garner/internal/auth"
	"github.com/avesst/garner/internal/config"
	"github.com/avesst/garner/internal/format"
	"github.com/avesst/garner/internal/ingest"
	"github.com/avesst/garner/internal/metrics"
	"github.com/avesst/garner/internal/publish"
	"github.com/avesst/garner/internal/store"
)

// Syncer triggers forge syncs.
type Syncer interface {
	// Trigger starts a sync of the named source; it returns an error if
	// the source does not exist.
	Trigger(name string) error
	// Status returns per-source state for /api/v1/status.
	Status(ctx context.Context) []SourceStatus
	// IgnoreAge records that the release tag of repo in source may skip
	// min_release_age; by names who decided it. It does not start a sync.
	IgnoreAge(ctx context.Context, source, repo, tag, by string) error
}

// SourceStatus is one source's sync state.
type SourceStatus struct {
	Name string `json:"name"`
	// Upstream and Type are the source's upstream and its type.
	Upstream string `json:"upstream"`
	Type     string `json:"type"`
	// Namespaces are the ecosystems the source can deliver to; the UI
	// lists the source under each (section 14).
	Namespaces  []string `json:"namespaces"`
	LastRun     string   `json:"last_run,omitempty"`
	LastSuccess string   `json:"last_success,omitempty"`
	LastError   string   `json:"last_error,omitempty"`
	Unmatched   []string `json:"repos_without_assets,omitempty"`
	// Skipped lists assets of the last run whose distribution or
	// architecture is not configured.
	Skipped []string `json:"skipped_assets,omitempty"`
	// Deferred lists releases the last run left for being younger than
	// min_release_age.
	Deferred []DeferredRelease `json:"deferred_releases,omitempty"`
}

// DeferredRelease is a release waiting for min_release_age.
type DeferredRelease struct {
	// ID is the forge's release ID, for garner's own bookkeeping.
	ID          string `json:"-"`
	Repo        string `json:"repo"`
	Tag         string `json:"tag"`
	PublishedAt string `json:"published_at,omitempty"`
	// EligibleAt is when the release is old enough; empty when the forge
	// gave no publish time, so only an override lets it through.
	EligibleAt string `json:"eligible_at,omitempty"`
}

// Server serves everything on one handler.
type Server struct {
	Store     *store.Store
	Formats   *format.Registry
	Ingester  *ingest.Ingester
	Publisher *publish.Publisher
	// PublishNow publishes at once, as a scheduled publish does, metrics
	// and GC included.
	PublishNow func(context.Context) (*store.Snapshot, error)
	Scheduler  *publish.Scheduler
	Syncer     Syncer
	Config     func() *config.Config
	// ConfigCommit returns the git commit of the configuration, or "".
	ConfigCommit func() string
	Reload       func() error
	Metrics      *metrics.Registry
	Root         string
	Version      string
	Log          *slog.Logger

	// MetricsSeparate disables /metrics on the main handler.
	MetricsSeparate bool
	// Live are format handlers at the host root, by path prefix ("/v2/").
	Live map[string]http.Handler

	httpRequests *metrics.Vec
	uploads      *metrics.Vec
	uploadBytes  *metrics.Vec
}

// Handler builds the HTTP handler.
func (s *Server) Handler() http.Handler {
	s.httpRequests = s.Metrics.Counter("garner_http_requests_total", "HTTP requests by route and status code.", "route", "code")
	s.uploads = s.Metrics.Counter("garner_uploads_total", "Uploads by result.", "result")
	s.uploadBytes = s.Metrics.Counter("garner_upload_bytes_total", "Bytes of accepted uploads.")

	mux := http.NewServeMux()
	handle := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, s.instrument(pattern, h))
	}
	handle("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	handle("GET /readyz", s.readyz)
	if !s.MetricsSeparate {
		mux.Handle("GET /metrics", s.Metrics.Handler())
	}

	handle("PUT /api/v1/upload", s.authed(auth.ScopeUpload, s.upload))
	handle("GET /api/v1/status", s.status)
	handle("GET /api/v1/packages", s.listPackages)
	handle("DELETE /api/v1/packages/{name}", s.authed(auth.ScopeAdmin, s.removePackage))
	handle("POST /api/v1/packages/{id}/approve", s.authed(auth.ScopePublish, s.approve))
	handle("GET /api/v1/owners", s.listOwners)
	handle("PUT /api/v1/owners/{name}", s.authed(auth.ScopeAdmin, s.setOwner))
	handle("POST /api/v1/sources/{name}/sync", s.authed(auth.ScopePublish, s.sync))
	handle("GET /api/v1/conflicts", s.authed(auth.ScopePublish, s.listConflicts))
	handle("GET /api/v1/snapshots", s.listSnapshots)
	handle("POST /api/v1/snapshots/{id}/rollback", s.authed(auth.ScopePublish, s.rollback))
	handle("POST /api/v1/publish", s.authed(auth.ScopePublish, s.publishNow))
	handle("POST /api/v1/reload", s.authed(auth.ScopeAdmin, s.reload))
	handle("POST /api/v1/gc", s.authed(auth.ScopeAdmin, s.gc))
	handle("POST /api/v1/verify", s.authed(auth.ScopePublish, s.verify))
	handle("GET /api/v1/tokens", s.authed(auth.ScopeAdmin, s.listTokens))
	handle("POST /api/v1/tokens", s.authed(auth.ScopeAdmin, s.createToken))
	handle("DELETE /api/v1/tokens/{name}", s.authed(auth.ScopeAdmin, s.revokeToken))
	// The catch-all matches every method, so ServeMux never answers 405
	// for an API path itself; find the methods the path does take.
	handle("/api/", func(w http.ResponseWriter, r *http.Request) {
		if allow := allowedMethods(mux, r); len(allow) > 0 {
			methods := strings.Join(allow, ", ")
			w.Header().Set("Allow", methods)
			writeError(w, http.StatusMethodNotAllowed,
				fmt.Sprintf("method %s not allowed; allowed: %s", r.Method, methods))
			return
		}
		writeError(w, http.StatusNotFound, "no such API endpoint")
	})
	for prefix, h := range s.Live {
		handle(prefix, h.ServeHTTP)
	}

	files := http.FileServer(http.Dir(filepath.Join(s.Root, "public")))
	// "/" without a method: "GET /" would overlap "/api/" ambiguously.
	handle("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "the repository is read-only")
			return
		}
		setCache(w, r)
		files.ServeHTTP(w, r)
	})
	return mux
}

// allowedMethods returns the methods for which mux routes r's path to a
// pattern other than the "/api/" catch-all. A GET route also takes HEAD.
func allowedMethods(mux *http.ServeMux, r *http.Request) []string {
	var allow []string
	for _, m := range []string{http.MethodDelete, http.MethodGet, http.MethodHead,
		http.MethodPatch, http.MethodPost, http.MethodPut} {
		probe := *r
		probe.Method = m
		if _, pattern := mux.Handler(&probe); pattern != "" && pattern != "/api/" {
			allow = append(allow, m)
		}
	}
	return allow
}

// ownRoutes are garner's own paths, which no format may claim (section
// 17).
var ownRoutes = []string{"/api/", "/snapshots/", "/healthz", "/readyz", "/metrics", "/key.asc", "/key.gpg", "/index.html"}

// CheckLive rejects live prefixes that overlap garner's own routes or each
// other.
func CheckLive(prefixes []string) error {
	for i, p := range prefixes {
		if !strings.HasPrefix(p, "/") || !strings.HasSuffix(p, "/") || p == "/" {
			return fmt.Errorf("live route %q must be a path prefix such as /v2/", p)
		}
		for _, o := range ownRoutes {
			if strings.HasPrefix(o, p) || strings.HasPrefix(p, o) {
				return fmt.Errorf("live route %q overlaps garner's %s", p, o)
			}
		}
		for _, q := range prefixes[i+1:] {
			if strings.HasPrefix(p, q) || strings.HasPrefix(q, p) {
				return fmt.Errorf("live routes %q and %q overlap", p, q)
			}
		}
	}
	return nil
}

// setCache lets proxies keep content-addressed files and makes them
// revalidate everything else, which changes with each publish.
//
// Directory listings change with each upload or publish, so paths ending
// in "/" always revalidate, even inside the pool and snapshots.
//
// For the mutable files it also drops If-Modified-Since: Last-Modified has
// one-second resolution, so after two publishes within a second a client
// would get 304 for a changed InRelease.
func setCache(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if !strings.HasSuffix(path, "/") && (strings.Contains(path, "/by-hash/") ||
		strings.Contains(path, "/pool/") || strings.HasPrefix(path, "/snapshots/")) {
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	r.Header.Del("If-Modified-Since")
}

// Timeouts of the HTTP servers. Without IdleTimeout and ReadTimeout,
// net/http never closes an idle keep-alive connection nor one that stops
// sending its body. Uploads extend their read deadline as data arrives
// (uploadIdleTimeout), so ReadTimeout does not limit their total time.
// Writes have no timeout: package downloads can take long.
var (
	readHeaderTimeout = 30 * time.Second
	readTimeout       = time.Minute
	idleTimeout       = 2 * time.Minute
	uploadIdleTimeout = time.Minute
)

// NewHTTPServer is an http.Server for h with garner's timeouts.
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout: readTimeout, IdleTimeout: idleTimeout}
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

// Unwrap lets http.ResponseController reach the connection.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) instrument(route string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		h.ServeHTTP(rec, r)
		s.httpRequests.Inc(route, fmt.Sprint(rec.code))
	})
}

type tokenKey struct{}

func tokenFrom(r *http.Request) *store.Token {
	t, _ := r.Context().Value(tokenKey{}).(*store.Token)
	return t
}

func (s *Server) policy() auth.Policy {
	cfg := s.Config()
	return auth.Policy{TrustedProxies: cfg.TrustedProxyPrefixes(), AllowInsecureAuth: cfg.Server.AllowInsecureAuth}
}

func (s *Server) authed(scope string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, err := auth.Authenticate(r.Context(), &s.Store.Queries, s.policy(), r)
		switch {
		case errors.Is(err, auth.ErrNoCredentials), errors.Is(err, auth.ErrBadToken):
			w.Header().Set("WWW-Authenticate", `Basic realm="garner"`)
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		case errors.Is(err, auth.ErrInsecure):
			writeError(w, http.StatusForbidden, err.Error())
			return
		case err != nil:
			s.internal(w, err)
			return
		}
		if !auth.HasScope(t, scope) {
			writeError(w, http.StatusForbidden, fmt.Sprintf("token %q lacks the %s scope", t.Name, scope))
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), tokenKey{}, t)))
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// errorBody is every API error response.
type errorBody struct {
	Error string `json:"error"`
	// Configured lists valid distributions on a 400 for an unknown one.
	Configured map[string][]string `json:"configured,omitempty"`
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, errorBody{Error: msg})
}

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.Log.Error("request failed", "err", err)
	writeError(w, http.StatusInternalServerError, "internal error; see the server log")
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var problems []string
	if err := s.Store.Ping(ctx); err != nil {
		problems = append(problems, "database: "+err.Error())
	}
	if _, err := os.Stat(filepath.Join(s.Root, "blobs")); err != nil {
		problems = append(problems, "storage: "+err.Error())
	}
	if _, err := os.Stat(filepath.Join(s.Root, "public", "current")); err != nil {
		problems = append(problems, "no current snapshot")
	}
	if len(problems) > 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, strings.Join(problems, "\n"))
		return
	}
	fmt.Fprintln(w, "ready")
}
