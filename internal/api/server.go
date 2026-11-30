// Package api is Vyom's REST API.
//
// Every endpoint except /health, /version and /openapi.yaml requires an API
// token (`vyom token create`), sent as "Authorization: Bearer <token>". Each
// route needs a scope: read < scan < apply, and admin for configuration.
// Tokens can only be created from the CLI, never over the API.
//
// Long-running work (scans, optimize jobs) runs in the background: the API
// answers 202 Accepted with the job, and clients poll the job's URL. One scan
// and one optimize job run at a time; another request gets 409 Conflict.
package api

import (
	"context"
	_ "embed"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/config"
	"github.com/kaushalacts/vyom/internal/logging"
	"github.com/kaushalacts/vyom/internal/metrics"
	"github.com/kaushalacts/vyom/internal/optimizer"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

//go:embed openapi.yaml
var openAPISpec []byte

// Opener opens providers from their stored configuration. The CLI wires the
// real connectors; tests use fakes.
type Opener interface {
	CDN(ctx context.Context, p models.ProviderConfig) (cdn.Provider, error)
	Storage(ctx context.Context, p models.ProviderConfig) (storage.Provider, error)
	Optimizer(ctx context.Context) (optimizer.Optimizer, error)
}

// Options configure a Server.
type Options struct {
	DB     repository.DB
	Log    *logging.Logger
	Config config.Config
	Opener Opener
	Now    func() time.Time
	// Dashboard, when set, is served at / and /static/.
	Dashboard http.Handler
	// Metrics, when set, records request and job metrics and is served at
	// /metrics (read scope).
	Metrics *metrics.Metrics
}

// Server is the HTTP API.
type Server struct {
	db     repository.DB
	log    *logging.Logger
	cfg    config.Config
	opener Opener
	now    func() time.Time
	jobs   *jobs
	dash   http.Handler
	mx     *metrics.Metrics
	// openAuth grants read access without a token (server.auth: none).
	openAuth bool
}

// New builds a server. Call Close to cancel running jobs on shutdown.
func New(o Options) *Server {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = logging.NewNop()
	}
	return &Server{
		db: o.DB, log: o.Log, cfg: o.Config, opener: o.Opener, now: o.Now,
		jobs: newJobs(o.Metrics), openAuth: o.Config.Server.Auth == "none", dash: o.Dashboard, mx: o.Metrics,
	}
}

// Close cancels background jobs and waits for them to record their state.
func (s *Server) Close(ctx context.Context) error { return s.jobs.shutdown(ctx) }

// RequestTimeout bounds synchronous requests. Background jobs are not bound
// by it.
const RequestTimeout = 60 * time.Second

// Handler returns the routed handler.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID, middleware.Recoverer, securityHeaders, s.accessLog,
		middleware.Timeout(RequestTimeout), limitBody(maxBodyBytes))

	if s.dash != nil {
		// The dashboard sets its own, less restrictive CSP over the API's.
		r.Handle("/", s.dash)
		r.Handle("/index.html", s.dash)
		r.Handle("/static/*", s.dash)
	}
	if s.mx != nil {
		r.With(s.authenticate, require(models.ScopeRead)).Get("/metrics", s.mx.Handler().ServeHTTP)
	}
	r.Get("/api/v1/health", s.health)
	r.Get("/api/v1/version", s.versionInfo)
	r.Get("/api/v1/openapi.yaml", serveSpec)

	r.Route("/api/v1", func(r chi.Router) {
		r.Use(s.authenticate)

		r.Group(func(r chi.Router) {
			r.Use(require(models.ScopeRead))
			r.Get("/me", s.me)
			r.Get("/assets", s.listAssets)
			r.Get("/assets/{id}", s.getAsset)
			r.Get("/impacts", s.listImpacts)
			r.Get("/impacts/top", s.topImpacts)
			r.Get("/scans", s.listScans)
			r.Get("/scans/latest", s.latestScan)
			r.Get("/scans/{id}", s.getScan)
			r.Get("/report", s.getReport)
			r.Get("/calibration", s.getCalibration)
			r.Get("/optimizations", s.listOptimizations)
			r.Get("/optimizations/{id}", s.getOptimization)
			r.Get("/optimizations/{id}/manifest", s.getManifest)
			r.Get("/policies", s.listPolicies)
			r.Get("/policies/{name}", s.getPolicy)
			r.Get("/providers", s.listProviders)
			r.Get("/providers/{id}", s.getProvider)
		})
		r.Group(func(r chi.Router) {
			r.Use(require(models.ScopeScan), requireJSON)
			r.Post("/scans", s.startScan)
			r.Post("/optimizations", s.startOptimization) // apply:true needs the apply scope
			r.Post("/providers/{id}/check", s.checkProvider)
		})
		r.Group(func(r chi.Router) {
			r.Use(require(models.ScopeApply), requireJSON)
			r.Post("/optimizations/{id}/rollback", s.rollback)
		})
		r.Group(func(r chi.Router) {
			r.Use(require(models.ScopeAdmin), requireJSON)
			r.Post("/providers", s.createProvider)
			r.Delete("/providers/{id}", s.deleteProvider)
			r.Put("/policies/{name}", s.putPolicy)
			r.Delete("/policies/{name}", s.deletePolicy)
		})
	})
	return r
}

func serveSpec(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(openAPISpec)
}
