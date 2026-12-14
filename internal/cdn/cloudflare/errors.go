package cloudflare

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
)

// tokenHint is what the GraphQL source's API token needs.
const tokenHint = "the API token needs Zone > Analytics > Read on every zone in zone_ids"

// httpError classifies a non-2xx answer from the GraphQL endpoint. The
// message comes from the error body (Cloudflare's v4 envelope or GraphQL
// errors), redacted and length-capped.
func (p *Provider) httpError(op string, status int, body []byte, retryAfter time.Duration) error {
	var env struct {
		Errors []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(body, &env)
	var parts []string
	for _, e := range env.Errors {
		if m := strings.TrimSpace(e.Message); m != "" {
			parts = append(parts, m)
		}
	}
	text := strings.Join(parts, "; ")
	if text == "" {
		text = http.StatusText(status)
	}
	text = p.clip(text)

	kind := providererr.KindFromStatus(status)
	var hint string
	switch status {
	case http.StatusBadRequest:
		kind = providererr.KindConfiguration
		hint = "check zone_ids and the scan window"
	case http.StatusUnauthorized:
		kind = providererr.KindAuthentication
		hint = fmt.Sprintf("the API token was rejected; check %s", p.settings.APITokenEnv)
	case http.StatusForbidden:
		kind = providererr.KindAuthorization
		hint = tokenHint
	case http.StatusTooManyRequests:
		hint = "the GraphQL API allows 300 queries per 5 minutes"
	}
	msg := fmt.Sprintf("HTTP %d: %s", status, text)
	if hint != "" {
		msg += " (" + hint + ")"
	}
	opts := []providererr.Option{providererr.WithStatus(status), providererr.WithMessage(msg)}
	if retryAfter > 0 {
		opts = append(opts, providererr.WithRetryAfter(int(retryAfter.Round(time.Second)/time.Second)))
	}
	return providererr.New(kind, ProviderName, op, nil, opts...)
}

// queryError classifies the errors of a GraphQL answer. GraphQL reports
// them with HTTP 200, so the kind is read from the message.
func (p *Provider) queryError(op string, errs []gqlError) error {
	var parts []string
	for _, e := range errs {
		if m := strings.TrimSpace(e.Message); m != "" {
			parts = append(parts, m)
		}
	}
	text := p.clip(strings.Join(parts, "; "))
	lower := strings.ToLower(text)

	kind := providererr.KindConfiguration
	hint := "Cloudflare rejected the query; the zone's plan may not include per-path request analytics"
	switch {
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many"):
		kind = providererr.KindRateLimited
		hint = "the GraphQL API allows 300 queries per 5 minutes"
	case strings.Contains(lower, "authz") || strings.Contains(lower, "not authorized") ||
		strings.Contains(lower, "does not have access") || strings.Contains(lower, "permission"):
		kind = providererr.KindAuthorization
		hint = tokenHint
	case strings.Contains(lower, "older than") || strings.Contains(lower, "time range") ||
		strings.Contains(lower, "duration"):
		hint = "the scan window is outside what the zone's plan allows"
	}
	if text == "" {
		text = "unknown error"
	}
	return providererr.New(kind, ProviderName, op, nil,
		providererr.WithMessage(fmt.Sprintf("GraphQL error: %s (%s)", text, hint)))
}

func (p *Provider) clip(s string) string {
	s = p.redactor.Redact(s)
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// transportError classifies a failure to get a response at all.
func (p *Provider) transportError(op string, err error) error {
	msg := p.redactor.Redact(err.Error())
	var netErr net.Error
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		return providererr.New(providererr.KindTimeout, ProviderName, op, err, providererr.WithMessage(msg))
	case strings.Contains(msg, "context canceled"):
		return providererr.New(providererr.KindCancelled, ProviderName, op, err, providererr.WithMessage("cancelled"))
	default:
		return providererr.New(providererr.KindUnavailable, ProviderName, op, err,
			providererr.WithMessage("could not reach "+p.settings.APIURL.Host+": "+msg))
	}
}

// retryDelay reads Retry-After (seconds or HTTP date). Delays beyond two
// minutes are ignored rather than stalling a scan.
func retryDelay(h http.Header, now time.Time) time.Duration {
	var d time.Duration
	if v := h.Get("Retry-After"); v != "" {
		if s, err := strconv.Atoi(v); err == nil {
			d = time.Duration(s) * time.Second
		} else if t, err := http.ParseTime(v); err == nil {
			d = t.Sub(now)
		}
	}
	if d <= 0 || d > 2*time.Minute {
		return 0
	}
	return d
}
