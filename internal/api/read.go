package api

import (
	"bytes"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kaushalacts/vyom/internal/calibrate"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/report"
	"github.com/kaushalacts/vyom/internal/version"
	"github.com/kaushalacts/vyom/pkg/models"
)

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"status": "ok"})
}

// me describes the caller, so clients can show only what it may do.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	t := tokenFrom(r.Context())
	writeJSON(w, map[string]any{
		"id": t.ID, "name": t.Name, "scopes": t.Scopes, "anonymous": t == anonymous,
		"can": map[string]bool{
			models.ScopeRead: t.Allows(models.ScopeRead), models.ScopeScan: t.Allows(models.ScopeScan),
			models.ScopeApply: t.Allows(models.ScopeApply), models.ScopeAdmin: t.Allows(models.ScopeAdmin),
		},
	})
}

func (s *Server) versionInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, version.Get())
}

// scanIDFor returns ?scan_id= (which must exist), or the latest reportable
// scan. Assets and impacts belong to one scan; mixing scans double-counts.
func (s *Server) scanIDFor(r *http.Request) (string, error) {
	if id := r.URL.Query().Get("scan_id"); id != "" {
		if _, err := s.db.GetScan(r.Context(), id); err != nil {
			if providererr.Is(err, providererr.KindNotFound) {
				return "", providererr.NotFound("api", "scan", id)
			}
			return "", err
		}
		return id, nil
	}
	sc, err := s.db.LatestReportableScan(r.Context())
	if providererr.Is(err, providererr.KindNotFound) {
		return "", providererr.NotFound("api", "scan", "no completed scan yet; start one with POST /api/v1/scans")
	}
	if err != nil {
		return "", err
	}
	return sc.ID, nil
}

func (s *Server) listAssets(w http.ResponseWriter, r *http.Request) {
	page, err := parsePageRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	f := models.AssetFilter{CDNProvider: q.Get("cdn_provider"), StorageProvider: q.Get("storage_provider"),
		Format: q.Get("format"), Search: q.Get("search")}
	if f.ScanID, err = s.scanIDFor(r); err != nil {
		writeError(w, err)
		return
	}
	res, err := s.db.ListAssets(r.Context(), f, page)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) getAsset(w http.ResponseWriter, r *http.Request) {
	a, err := s.db.GetAsset(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, a)
}

func (s *Server) listImpacts(w http.ResponseWriter, r *http.Request) {
	page, err := parsePageRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	scanID, err := s.scanIDFor(r)
	if err != nil {
		writeError(w, err)
		return
	}
	res, err := s.db.ListImpacts(r.Context(), scanID, page)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) topImpacts(w http.ResponseWriter, r *http.Request) {
	limit, err := intParam(r, "limit", 20, models.MaxPageLimit)
	if err != nil {
		writeError(w, err)
		return
	}
	scanID, err := s.scanIDFor(r)
	if err != nil {
		writeError(w, err)
		return
	}
	res, err := s.db.TopImpacts(r.Context(), scanID, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) listScans(w http.ResponseWriter, r *http.Request) {
	page, err := parsePageRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	res, err := s.db.ListScans(r.Context(), page)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) getScan(w http.ResponseWriter, r *http.Request) {
	sc, err := s.db.GetScan(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, sc)
}

func (s *Server) latestScan(w http.ResponseWriter, r *http.Request) {
	sc, err := s.db.LatestScan(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, sc)
}

// getReport renders a scan's report as JSON (default) or CSV.
func (s *Server) getReport(w http.ResponseWriter, r *http.Request) {
	limit, err := intParam(r, "limit", 20, models.MaxPageLimit)
	if err != nil {
		writeError(w, err)
		return
	}
	rep, err := report.Build(r.Context(), s.db, report.Options{
		ScanID: r.URL.Query().Get("scan_id"), Limit: limit, Pricing: s.cfg.Pricing, VyomVersion: version.Get().Version,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	switch f := r.URL.Query().Get("format"); f {
	case "", "json":
		writeJSON(w, rep)
	case "csv":
		var b bytes.Buffer
		if err := rep.WriteCSV(&b); err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="vyom-report-`+rep.Scan.ID+`.csv"`)
		_, _ = w.Write(b.Bytes())
	default:
		writeError(w, providererr.Configuration("api", "format", "format must be json or csv"))
	}
}

func (s *Server) getCalibration(w http.ResponseWriter, r *http.Request) {
	c, err := calibrate.Load(r.Context(), s.db, calibrate.Options{})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, c)
}

func (s *Server) listOptimizations(w http.ResponseWriter, r *http.Request) {
	page, err := parsePageRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	res, err := s.db.ListOptimizationJobs(r.Context(), page)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *Server) getOptimization(w http.ResponseWriter, r *http.Request) {
	j, err := s.db.GetOptimizationJob(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, j)
}

func (s *Server) getManifest(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.db.GetOptimizationJob(r.Context(), id); err != nil {
		writeError(w, err)
		return
	}
	m, err := s.db.GetManifest(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, m)
}

func (s *Server) listPolicies(w http.ResponseWriter, r *http.Request) {
	ps, err := s.db.ListPolicies(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, ps)
}

func (s *Server) getPolicy(w http.ResponseWriter, r *http.Request) {
	p, err := s.db.GetPolicy(r.Context(), chi.URLParam(r, "name"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, p)
}

func (s *Server) listProviders(w http.ResponseWriter, r *http.Request) {
	ps, err := s.db.ListProviders(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, ps)
}

func (s *Server) getProvider(w http.ResponseWriter, r *http.Request) {
	p, err := s.db.GetProvider(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, p)
}
