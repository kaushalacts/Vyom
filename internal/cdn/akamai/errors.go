package akamai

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

// problem is Akamai's RFC 9457 error body.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Status int    `json:"status"`
}

// httpError classifies a non-2xx response. The message is built from the
// problem title and detail, redacted and length-capped.
func (p *Provider) httpError(op string, status int, body []byte, h http.Header) error {
	var pr problem
	_ = json.Unmarshal(body, &pr)
	text := strings.TrimSpace(strings.Join(nonEmpty(pr.Title, pr.Detail), ": "))
	if text == "" {
		text = http.StatusText(status)
	}
	text = p.redactor.Redact(text)
	if len(text) > 300 {
		text = text[:300] + "..."
	}

	kind := providererr.KindFromStatus(status)
	var hint string
	switch status {
	case http.StatusBadRequest:
		// A 400 here means Vyom sent something Akamai would not accept:
		// usually a CP code or a window outside what the report allows.
		kind = providererr.KindConfiguration
		hint = "check the cp_codes option and the scan window"
	case http.StatusUnauthorized:
		hint = fmt.Sprintf("EdgeGrid credentials were rejected; check %s, %s and %s and that the machine clock is correct",
			p.settings.ClientTokenEnv, p.settings.ClientSecretEnv, p.settings.AccessTokenEnv)
	case http.StatusForbidden:
		hint = "the API client needs READ access to the Reporting API, and the CP codes must belong to the account"
	case http.StatusNotFound:
		hint = "a CP code was not found, or the account does not have the Basic Traffic Reports product"
	case http.StatusTooManyRequests:
		hint = "Akamai allows 120 report requests per minute per account"
	}

	msg := fmt.Sprintf("HTTP %d: %s", status, text)
	if hint != "" {
		msg += " (" + hint + ")"
	}
	opts := []providererr.Option{providererr.WithStatus(status), providererr.WithMessage(msg)}
	if d := retryDelay(h, p.now()); d > 0 {
		opts = append(opts, providererr.WithRetryAfter(int(d.Round(time.Second)/time.Second)))
	}
	return providererr.New(kind, ProviderName, op, nil, opts...)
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
			providererr.WithMessage("could not reach "+p.settings.APIBase.Host+": "+msg))
	}
}

// retryDelay reads how long Akamai asked us to wait: Retry-After (seconds or
// HTTP date) or the Reporting API's Akamai-RateLimit-Next timestamp. Delays
// beyond two minutes are ignored rather than stalling a scan.
func retryDelay(h http.Header, now time.Time) time.Duration {
	var d time.Duration
	if v := h.Get("Retry-After"); v != "" {
		if s, err := strconv.Atoi(v); err == nil {
			d = time.Duration(s) * time.Second
		} else if t, err := http.ParseTime(v); err == nil {
			d = t.Sub(now)
		}
	}
	if d <= 0 {
		if v := h.Get("Akamai-RateLimit-Next"); v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				d = t.Sub(now)
			}
		}
	}
	if d <= 0 || d > 2*time.Minute {
		return 0
	}
	return d
}

func nonEmpty(ss ...string) []string {
	out := ss[:0]
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}
