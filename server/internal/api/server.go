// Package api is the HTTP API and the embedded GUI.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/sudoalex-zombie/corso/server/internal/config"
	"github.com/sudoalex-zombie/corso/server/internal/engine"
	"github.com/sudoalex-zombie/corso/server/internal/graph"
	"github.com/sudoalex-zombie/corso/server/internal/jobs"
	"github.com/sudoalex-zombie/corso/server/internal/sched"
	"github.com/sudoalex-zombie/corso/server/internal/secrets"
	"github.com/sudoalex-zombie/corso/server/internal/store"
)

type Server struct {
	Cfg    config.Config
	Store  *store.Store
	Box    *secrets.Box
	Engine *engine.Engine
	Jobs   *jobs.Manager
	Sched  *sched.Scheduler
	Log    *slog.Logger
	Web    fs.FS // built GUI; may be nil in dev
	// Restart asks the process to exit so systemd restarts it with new
	// bootstrap settings.
	Restart func()
	Started time.Time
}

type ctxKey int

const userKey ctxKey = 1

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(securityHeaders)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})

	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/version", s.handleVersion)
		r.Get("/setup/status", s.handleSetupStatus)
		r.Post("/setup/admin", s.handleSetupAdmin)
		r.Post("/auth/login", s.handleLogin)
		r.Get("/health/summary", s.handleHealthSummary) // token or session

		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)

			r.Post("/auth/logout", s.handleLogout)
			r.Get("/auth/me", s.handleMe)
			r.Post("/auth/password", s.handleChangePassword)

			r.Get("/dashboard", s.handleDashboard)

			r.Get("/tenants", s.handleTenants)
			r.With(s.requireRole("admin")).Post("/tenants", s.handleSaveTenant)
			r.With(s.requireRole("admin")).Put("/tenants/{id}", s.handleSaveTenant)
			r.With(s.requireRole("admin")).Delete("/tenants/{id}", s.handleDeleteTenant)
			r.With(s.requireRole("admin")).Post("/tenants/test", s.handleTestTenant)
			r.With(s.requireRole("operator")).Post("/tenants/{id}/discover", s.handleDiscover)
			r.Get("/tenants/{id}/resources", s.handleResources)
			r.With(s.requireRole("operator")).Put("/resources/{id}", s.handleUpdateResource)
			r.Get("/permissions", s.handlePermissions)

			r.Get("/repos", s.handleRepos)
			r.With(s.requireRole("admin")).Post("/repos", s.handleSaveRepo)
			r.With(s.requireRole("admin")).Put("/repos/{id}", s.handleSaveRepo)
			r.With(s.requireRole("admin")).Delete("/repos/{id}", s.handleDeleteRepo)
			r.With(s.requireRole("admin")).Post("/repos/test", s.handleTestRepo)
			r.With(s.requireRole("admin")).Post("/repos/{id}/init", s.handleRepoJob(jobs.KindRepoInit))
			r.With(s.requireRole("operator")).Post("/repos/{id}/connect", s.handleRepoJob(jobs.KindRepoConnect))
			r.With(s.requireRole("operator")).Post("/repos/{id}/maintenance", s.handleRepoJob(jobs.KindMaintenance))
			r.With(s.requireRole("operator")).Post("/repos/{id}/refresh", s.handleRepoJob(jobs.KindListBackups))
			r.With(s.requireRole("admin")).Post("/repos/{id}/passphrase", s.handleChangePassphrase)

			r.Get("/policies", s.handlePolicies)
			r.With(s.requireRole("admin")).Post("/policies", s.handleSavePolicy)
			r.With(s.requireRole("admin")).Put("/policies/{id}", s.handleSavePolicy)
			r.With(s.requireRole("admin")).Delete("/policies/{id}", s.handleDeletePolicy)
			r.With(s.requireRole("operator")).Post("/policies/{id}/run", s.handleRunPolicy)

			r.Get("/jobs", s.handleJobs)
			r.Get("/jobs/{id}", s.handleJob)
			r.Get("/jobs/{id}/log", s.handleJobLog)
			r.Get("/jobs/{id}/stream", s.handleJobStream)
			r.Get("/jobs/{id}/detail", s.handleJobDetail)
			r.With(s.requireRole("operator")).Post("/jobs/{id}/cancel", s.handleCancelJob)
			r.With(s.requireRole("operator")).Post("/jobs/{id}/pin", s.handlePinJob)

			r.Get("/backups", s.handleBackups)
			r.With(s.requireRole("admin")).Delete("/repos/{id}/backups/{backupId}", s.handleDeleteBackup)
			r.With(s.requireRole("operator")).Post("/repos/{id}/backups/{backupId}/export", s.handleExportBackup)
			r.Get("/jobs/{id}/export", s.handleDownloadExport)

			r.Get("/settings", s.handleSettings)
			r.With(s.requireRole("admin")).Put("/settings/general", s.handleSaveGeneral)
			r.With(s.requireRole("admin")).Put("/settings/testmode", s.handleSaveTestMode)
			r.With(s.requireRole("admin")).Put("/settings/server", s.handleSaveServer)
			r.With(s.requireRole("admin")).Post("/settings/server/apply", s.handleApplyRestart)
			r.Get("/settings/changes", s.handleChanges)

			r.With(s.requireRole("admin")).Get("/users", s.handleUsers)
			r.With(s.requireRole("admin")).Post("/users", s.handleCreateUser)
			r.With(s.requireRole("admin")).Delete("/users/{id}", s.handleDeleteUser)

			r.With(s.requireRole("admin")).Put("/config/bundle-password", s.handleSetBundlePassword)
			r.With(s.requireRole("admin")).Post("/config/bundle", s.handleDownloadBundle)
			r.With(s.requireRole("admin")).Post("/config/bundle/s3", s.handleBundleToS3)
			r.With(s.requireRole("admin")).Get("/config/bundles", s.handleListBundles)
			r.Get("/config/review", s.handleRestoreReview)
			r.With(s.requireRole("admin")).Post("/config/enable", s.handleEnable)

			r.With(s.requireRole("admin")).Get("/diagnostics", s.handleDiagnostics)
		})
	})

	if s.Web != nil {
		r.NotFound(s.serveWeb)
	}

	return r
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; connect-src 'self'")

		if r.TLS != nil {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}

		next.ServeHTTP(w, r)
	})
}

// serveWeb serves the SPA: real files when they exist, index.html otherwise.
func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}

	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == "" {
		p = "index.html"
	}

	if _, err := fs.Stat(s.Web, p); err != nil {
		p = "index.html"
	}

	if strings.HasPrefix(p, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	http.ServeFileFS(w, r, s.Web, p)
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	default:
		s.Log.Error("request failed", "err", err)
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20))
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid request body: " + err.Error())
	}

	return nil
}

func idParam(r *http.Request, name string) (int64, error) {
	return strconv.ParseInt(chi.URLParam(r, name), 10, 64)
}

func userFrom(ctx context.Context) store.User {
	u, _ := ctx.Value(userKey).(store.User)
	return u
}

func (s *Server) logChange(r *http.Request, what string) {
	s.Store.LogChange(r.Context(), userFrom(r.Context()).Username, what)
}

func (s *Server) graphFor(ctx context.Context, t store.Tenant) (*graph.Client, error) {
	secret, err := s.Box.Open(t.ClientSecret)
	if err != nil {
		return nil, err
	}

	return graph.New(t.AzureTenant, t.ClientID, secret), nil
}

// GraphFor is exported for the job manager.
func (s *Server) GraphFor(ctx context.Context, t store.Tenant) (*graph.Client, error) {
	return s.graphFor(ctx, t)
}
