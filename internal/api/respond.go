package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

func writeJSON(w http.ResponseWriter, v any) { writeJSONStatus(w, http.StatusOK, v) }

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// statusFor maps an error kind to an HTTP status.
func statusFor(err error) int {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return http.StatusRequestEntityTooLarge
	}
	switch providererr.KindOf(err) {
	case providererr.KindNotFound:
		return http.StatusNotFound
	case providererr.KindConfiguration, providererr.KindUnsupported:
		return http.StatusBadRequest
	case providererr.KindAuthentication:
		return http.StatusUnauthorized
	case providererr.KindAuthorization:
		return http.StatusForbidden
	case providererr.KindConflict:
		return http.StatusConflict
	case providererr.KindRateLimited:
		return http.StatusTooManyRequests
	case providererr.KindUnavailable, providererr.KindTimeout:
		return http.StatusServiceUnavailable
	case providererr.KindMalformedResponse:
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func writeError(w http.ResponseWriter, err error) { writeStatus(w, statusFor(err), err) }

// writeStatus writes the error envelope {"error": {...}}. Internal errors are
// summarized without detail; the full error is in the server log.
func writeStatus(w http.ResponseWriter, status int, err error) {
	sum := providererr.Summarize(err)
	if status == http.StatusInternalServerError {
		sum.Message = "internal error; see the server log"
	}
	writeJSONStatus(w, status, map[string]any{"error": sum})
}

// decodeJSON reads a strict JSON body: unknown fields and trailing data are
// errors, so typos in field names fail loudly instead of being ignored.
func decodeJSON(r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return err // 413, see statusFor
		}
		return providererr.Configuration("api", "body", "invalid JSON body: "+err.Error())
	}
	if dec.More() {
		return providererr.Configuration("api", "body", "unexpected data after the JSON body")
	}
	return nil
}

func parsePageRequest(r *http.Request) (models.PageRequest, error) {
	q := r.URL.Query()
	p := models.PageRequest{Limit: models.DefaultPageLimit, Sort: q.Get("sort"), Order: models.SortOrder(q.Get("order"))}
	for name, dst := range map[string]*int{"limit": &p.Limit, "offset": &p.Offset} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return p, providererr.Configuration("api", name, name+" must be a non-negative integer")
			}
			*dst = n
		}
	}
	if err := p.Validate(); err != nil {
		return p, providererr.Configuration("api", "page", err.Error())
	}
	return p, nil
}

func intParam(r *http.Request, name string, def, max int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > max {
		return 0, providererr.Configuration("api", name, fmt.Sprintf("%s must be 1-%d", name, max))
	}
	return n, nil
}
