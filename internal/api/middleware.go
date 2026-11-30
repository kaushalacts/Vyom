package api

import (
	"context"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/kaushalacts/vyom/internal/auth"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// maxBodyBytes bounds request bodies; the largest legitimate body is a
// policy document of a few kilobytes.
const maxBodyBytes = 1 << 20

// touchEvery limits last_used_at writes to one per token per interval.
const touchEvery = time.Minute

type ctxKey int

const (
	tokenKey ctxKey = iota
	principalKey
)

// principal lets authenticate report the caller to the outer access log,
// which sees the request before authentication runs.
type principal struct{ id string }

// anonymous is the principal when server.auth is "none": read only.
var anonymous = &models.APIToken{ID: "anonymous", Name: "anonymous", Scopes: []string{models.ScopeRead}}

// authenticate resolves the bearer token. With server.auth "none", requests
// without a token act as a read-only anonymous principal; a presented token
// is still verified and grants its own scopes.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		if h == "" && s.openAuth {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey, anonymous)))
			return
		}
		secret, ok := strings.CutPrefix(h, "Bearer ")
		if !ok {
			unauthorized(w)
			return
		}
		now := s.now()
		tok, err := auth.Verify(r.Context(), s.db, strings.TrimSpace(secret), now)
		if providererr.Is(err, providererr.KindAuthentication) {
			unauthorized(w)
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		if p, ok := r.Context().Value(principalKey).(*principal); ok {
			p.id = tok.ID
		}
		if tok.LastUsedAt == nil || now.Sub(*tok.LastUsedAt) > touchEvery {
			if err := s.db.TouchToken(r.Context(), tok.ID, now); err != nil {
				s.log.Warn("could not record token use", "token", tok.ID, "error", err)
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey, tok)))
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="vyom"`)
	writeError(w, providererr.New(providererr.KindAuthentication, "api", "auth", nil,
		providererr.WithMessage("missing, invalid, expired or revoked API token; create one with 'vyom token create'")))
}

// tokenFrom returns the authenticated principal.
func tokenFrom(ctx context.Context) *models.APIToken {
	t, _ := ctx.Value(tokenKey).(*models.APIToken)
	return t
}

// require rejects principals without scope.
func require(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if t := tokenFrom(r.Context()); t == nil || !t.Allows(scope) {
				forbidden(w, scope)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func forbidden(w http.ResponseWriter, scope string) {
	writeError(w, providererr.New(providererr.KindAuthorization, "api", "auth", nil,
		providererr.WithMessage("this request needs a token with the "+scope+" scope")))
}

// requireJSON rejects request bodies that are not JSON. Browsers cannot send
// a cross-site application/json body without a CORS preflight, which this
// API never approves.
func requireJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
			mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mt != "application/json" {
				writeStatus(w, http.StatusUnsupportedMediaType, providererr.Configuration("api", "content-type",
					"request bodies must be application/json"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func limitBody(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}

// securityHeaders suit a JSON API that no browser should render or frame.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// accessLog records requests without query strings or headers, which can
// carry tokens.
func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		p := &principal{}
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
		route := ""
		if rc := chi.RouteContext(r.Context()); rc != nil {
			route = rc.RoutePattern()
		}
		s.mx.ObserveHTTP(r.Method, route, ww.Status(), time.Since(start))
		s.log.Info("http request", "method", r.Method, "path", r.URL.Path, "status", ww.Status(),
			"duration_ms", time.Since(start).Milliseconds(), "token", p.id,
			"request_id", middleware.GetReqID(r.Context()))
	})
}
