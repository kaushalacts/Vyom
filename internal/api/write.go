package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/correlate"
	"github.com/kaushalacts/vyom/internal/optimize"
	"github.com/kaushalacts/vyom/internal/policy"
	"github.com/kaushalacts/vyom/internal/provider"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/scan"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/internal/transport"
	"github.com/kaushalacts/vyom/pkg/models"
)

// scanRequest starts a scan. Omitted fields use vyom.yaml defaults.
type scanRequest struct {
	CDN           string   `json:"cdn"`
	Storage       []string `json:"storage"`
	From          string   `json:"from"`
	To            string   `json:"to"`
	Policy        string   `json:"policy"`
	NoProbe       bool     `json:"no_probe"`
	NoCalibration bool     `json:"no_calibration"`
}

func (s *Server) startScan(w http.ResponseWriter, r *http.Request) {
	var req scanRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if req.CDN == "" {
		req.CDN = s.cfg.Providers.CDN.ID
	}
	if len(req.Storage) == 0 && s.cfg.Providers.Storage.ID != "" {
		req.Storage = []string{s.cfg.Providers.Storage.ID}
	}
	if req.CDN == "" || len(req.Storage) == 0 {
		writeError(w, providererr.Configuration("api", "scan", "cdn and storage provider IDs are required (or set providers.* in vyom.yaml)"))
		return
	}
	window, err := models.ParseDateWindow(req.From, req.To, s.now(), s.cfg.Scan.DaysBack)
	if err != nil {
		writeError(w, providererr.Configuration("api", "scan", err.Error()))
		return
	}
	pol, err := policy.Resolve(r.Context(), s.db, s.policyName(req.Policy))
	if err != nil {
		writeError(w, err)
		return
	}
	corr, err := correlate.New(s.cfg.Correlation)
	if err != nil {
		writeError(w, providererr.Configuration("api", "scan", err.Error()))
		return
	}

	cdnCfg, err := s.db.GetProvider(r.Context(), req.CDN)
	if err != nil {
		writeError(w, err)
		return
	}
	cp, err := s.opener.CDN(r.Context(), *cdnCfg)
	if err != nil {
		writeError(w, err)
		return
	}
	stores, err := s.openStores(r.Context(), req.Storage)
	if err != nil {
		_ = cp.Close()
		writeError(w, err)
		return
	}

	job, launched, err := start(s.jobs, "scan", "scan", func(ctx context.Context, created func(*models.ScanJob)) error {
		defer cp.Close()
		defer closeStores(stores)
		_, _, err := scan.Run(ctx, scan.Deps{
			DB: s.db, CDN: cp, CDNID: cdnCfg.ID, Storage: stores, Correlator: corr,
			Policy: pol, Weights: policy.DefaultWeights(), SkipProbe: req.NoProbe, NoCalibration: req.NoCalibration,
			Log: transport.Slog(s.log), Source: "api", OnCreated: created,
		}, window)
		if err != nil {
			s.log.Warn("scan finished with an error", "error", providererr.Summarize(err).Message)
		}
		return err
	})
	if err != nil {
		if !launched {
			_ = cp.Close()
			closeStores(stores)
		}
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/scans/"+job.ID)
	writeJSONStatus(w, http.StatusAccepted, job)
}

// optimizeRequest starts an optimize job.
type optimizeRequest struct {
	ScanID string   `json:"scan_id"`
	Policy string   `json:"policy"`
	Limit  int      `json:"limit"`
	Keys   []string `json:"keys"`
	// Apply writes copies to storage and needs the apply scope.
	Apply bool `json:"apply"`
}

const maxOptimizeLimit = 1000

func (s *Server) startOptimization(w http.ResponseWriter, r *http.Request) {
	var req optimizeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if req.Apply && !tokenFrom(r.Context()).Allows(models.ScopeApply) {
		forbidden(w, models.ScopeApply)
		return
	}
	if req.Limit == 0 {
		req.Limit = 20
	}
	if req.Limit < 1 || req.Limit > maxOptimizeLimit {
		writeError(w, providererr.Configuration("api", "optimize", "limit must be 1-1000"))
		return
	}
	sc, err := s.resolveScan(r.Context(), req.ScanID)
	if err != nil {
		writeError(w, err)
		return
	}
	pol, err := policy.Resolve(r.Context(), s.db, s.policyName(req.Policy))
	if err != nil {
		writeError(w, err)
		return
	}
	stores, err := s.openStores(r.Context(), strings.Split(sc.StorageProvider, ","))
	if err != nil {
		writeError(w, err)
		return
	}
	opt, err := s.opener.Optimizer(r.Context())
	if err != nil {
		closeStores(stores)
		writeError(w, err)
		return
	}

	job, launched, err := start(s.jobs, "optimize job", "optimize", func(ctx context.Context, created func(*models.OptimizationJob)) error {
		defer opt.Close()
		defer closeStores(stores)
		_, _, err := optimize.Run(ctx, optimize.Deps{
			DB: s.db, Storage: stores, Optimizer: opt, Policy: pol, Log: transport.Slog(s.log), OnCreated: created,
		}, optimize.Options{
			ScanID: sc.ID, Limit: req.Limit, Keys: req.Keys, Apply: req.Apply,
			Concurrency: s.cfg.Optimization.Concurrency, KeyTemplate: s.cfg.Optimization.OutputKeyTemplate,
			CacheControl: s.cfg.Optimization.CacheControl,
		})
		return err
	})
	if err != nil {
		if !launched {
			_ = opt.Close()
			closeStores(stores)
		}
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/optimizations/"+job.ID)
	writeJSONStatus(w, http.StatusAccepted, job)
}

// rollback runs synchronously: it only deletes the copies one job wrote. It
// takes the optimize slot so it cannot race an apply.
func (s *Server) rollback(w http.ResponseWriter, r *http.Request) {
	job, err := s.db.GetOptimizationJob(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	stores, err := s.openStores(r.Context(), s.scanStorageIDs(r.Context(), job.ScanID))
	if err != nil {
		writeError(w, err)
		return
	}
	type result struct {
		Job      *models.OptimizationJob `json:"job"`
		Rollback optimize.RollbackResult `json:"rollback"`
	}
	res, launched, err := start(s.jobs, "optimize job", "rollback", func(ctx context.Context, created func(result)) error {
		defer closeStores(stores)
		j, rr, err := optimize.Rollback(ctx, optimize.Deps{DB: s.db, Storage: stores}, job.ID)
		if err == nil {
			created(result{Job: j, Rollback: rr})
		}
		return err
	})
	if err != nil {
		if !launched {
			closeStores(stores)
		}
		writeError(w, err)
		return
	}
	writeJSON(w, res)
}

// checkProvider opens a provider and runs its connectivity check.
func (s *Server) checkProvider(w http.ResponseWriter, r *http.Request) {
	p, err := s.db.GetProvider(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	err = s.ping(ctx, *p)
	out := map[string]any{"provider": p.ID, "ok": err == nil}
	if err != nil {
		out["error"] = providererr.Summarize(err)
		out["hint"] = providererr.Hint(providererr.KindOf(err))
	}
	writeJSON(w, out)
}

func (s *Server) ping(ctx context.Context, p models.ProviderConfig) error {
	switch p.Kind {
	case models.KindCDN:
		cp, err := s.opener.CDN(ctx, p)
		if err != nil {
			return err
		}
		defer cp.Close()
		if pg, ok := cp.(cdn.Pinger); ok {
			return pg.Ping(ctx)
		}
	case models.KindStorage:
		sp, err := s.opener.Storage(ctx, p)
		if err != nil {
			return err
		}
		defer sp.Close()
		if pg, ok := sp.(storage.Pinger); ok {
			return pg.Ping(ctx)
		}
	}
	return nil
}

// providerRequest creates a provider. Credentials name environment variables
// on the server; secret values are refused.
type providerRequest struct {
	Kind        string            `json:"kind"`
	Type        string            `json:"type"`
	Name        string            `json:"name"`
	Options     map[string]string `json:"options"`
	Credentials models.SecretRefs `json:"credentials"`
}

func (s *Server) createProvider(w http.ResponseWriter, r *http.Request) {
	var req providerRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	cfg, err := provider.NewConfig(req.Kind, req.Type, req.Name, req.Options, req.Credentials)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.db.UpsertProvider(r.Context(), &cfg); err != nil {
		writeError(w, err)
		return
	}
	stored, err := s.db.GetProvider(r.Context(), cfg.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/providers/"+cfg.ID)
	writeJSONStatus(w, http.StatusCreated, stored)
}

func (s *Server) deleteProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.db.GetProvider(r.Context(), id); err != nil {
		writeError(w, err)
		return
	}
	if err := s.db.DeleteProvider(r.Context(), id); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putPolicy(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	var p models.OptimizationPolicy
	if err := decodeJSON(r, &p); err != nil {
		writeError(w, err)
		return
	}
	if p.Name != "" && p.Name != name {
		writeError(w, providererr.Configuration("api", "policy", "name in the body must match the URL"))
		return
	}
	p.Name = name
	if err := policy.Validate(p); err != nil {
		writeError(w, providererr.Configuration("api", "policy", err.Error()))
		return
	}
	if err := s.db.UpsertPolicy(r.Context(), &p); err != nil {
		writeError(w, err)
		return
	}
	stored, err := s.db.GetPolicy(r.Context(), name)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, stored)
}

func (s *Server) deletePolicy(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if _, err := s.db.GetPolicy(r.Context(), name); err != nil {
		writeError(w, err)
		return
	}
	if err := s.db.DeletePolicy(r.Context(), name); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) policyName(n string) string {
	if n != "" {
		return n
	}
	return s.cfg.Policy.Name
}

func (s *Server) resolveScan(ctx context.Context, id string) (*models.ScanJob, error) {
	if id == "" {
		sc, err := s.db.LatestReportableScan(ctx)
		if providererr.Is(err, providererr.KindNotFound) {
			return nil, providererr.NotFound("api", "scan", "no completed scan yet; start one with POST /api/v1/scans")
		}
		return sc, err
	}
	sc, err := s.db.GetScan(ctx, id)
	if err != nil {
		return nil, err
	}
	if sc.Status != models.ScanStatusCompleted && sc.Status != models.ScanStatusPartial {
		return nil, providererr.Configuration("api", "scan", "scan "+sc.ID+" is "+string(sc.Status)+" and has no results")
	}
	return sc, nil
}

func (s *Server) scanStorageIDs(ctx context.Context, scanID string) []string {
	if scanID == "" {
		return nil
	}
	sc, err := s.db.GetScan(ctx, scanID)
	if err != nil {
		return nil
	}
	return strings.Split(sc.StorageProvider, ",")
}

func (s *Server) openStores(ctx context.Context, ids []string) (map[string]storage.Provider, error) {
	stores := map[string]storage.Provider{}
	for _, id := range ids {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		pc, err := s.db.GetProvider(ctx, id)
		if err != nil {
			closeStores(stores)
			return nil, err
		}
		sp, err := s.opener.Storage(ctx, *pc)
		if err != nil {
			closeStores(stores)
			return nil, err
		}
		stores[pc.ID] = sp
	}
	if len(stores) == 0 {
		return nil, providererr.Configuration("api", "storage", "no storage provider to open")
	}
	return stores, nil
}

func closeStores(m map[string]storage.Provider) {
	for _, sp := range m {
		_ = sp.Close()
	}
}
