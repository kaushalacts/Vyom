package s3store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/aws/smithy-go"

	"github.com/kaushalacts/vyom/internal/providererr"
)

// redactedError carries a scrubbed message while keeping the original error
// reachable through errors.Is/As (for example smithy.APIError).
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

func (p *Provider) redact(s string) string {
	if p == nil || p.redactor == nil {
		return providererr.Redact(s)
	}
	return p.redactor.Redact(s)
}

// statusCoder is implemented by the SDK's HTTP response errors.
type statusCoder interface{ HTTPStatusCode() int }

// classify converts an SDK error into a *providererr.Error. The message is
// built from the status and S3 error code only, never from the SDK's raw text.
func (p *Provider) classify(err error, op, key string) error {
	if err == nil {
		return nil
	}
	safe := &redactedError{msg: p.redact(err.Error()), cause: err}

	switch {
	case errors.Is(err, context.Canceled):
		return providererr.New(providererr.KindCancelled, ProviderName, op, safe, providererr.WithMessage("cancelled"))
	case errors.Is(err, context.DeadlineExceeded):
		return providererr.New(providererr.KindTimeout, ProviderName, op, safe, providererr.WithMessage("deadline exceeded"))
	}

	// Credential resolution fails before any request is sent.
	if strings.Contains(err.Error(), "failed to retrieve credentials") ||
		strings.Contains(err.Error(), "failed to refresh cached credentials") {
		msg := "no AWS credentials found; set AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, run 'aws sso login', or use an instance, task or pod role"
		if p.settings.Profile != "" {
			msg = fmt.Sprintf("could not get credentials for AWS profile %q; check ~/.aws/config, or run 'aws sso login --profile %s'", p.settings.Profile, p.settings.Profile)
		}
		return providererr.New(providererr.KindAuthentication, ProviderName, op, safe, providererr.WithMessage(msg))
	}

	var status int
	var sc statusCoder
	if errors.As(err, &sc) {
		status = sc.HTTPStatusCode()
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) || status != 0 {
		code := ""
		if apiErr != nil {
			code = apiErr.ErrorCode()
		}
		kind := kindFor(code, status)
		label := code
		if label == "" {
			label = http.StatusText(status)
		}
		msg := fmt.Sprintf("HTTP %d %s", status, label)
		if key != "" {
			msg += fmt.Sprintf(" for object %q", key)
		}
		if hint := hintFor(code, status, p.settings); hint != "" {
			msg += ": " + hint
		}
		opts := []providererr.Option{providererr.WithMessage(msg)}
		if status != 0 {
			opts = append(opts, providererr.WithStatus(status))
		}
		return providererr.New(kind, ProviderName, op, safe, opts...)
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		kind := providererr.KindUnavailable
		if netErr.Timeout() {
			kind = providererr.KindTimeout
		}
		return providererr.New(kind, ProviderName, op, safe,
			providererr.WithMessage("network error reaching "+p.settings.Host()+": "+safe.msg))
	}

	return providererr.New(providererr.KindInternal, ProviderName, op, safe, providererr.WithMessage(safe.msg))
}

func kindFor(code string, status int) providererr.Kind {
	switch code {
	case "InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken", "InvalidToken", "TokenRefreshRequired":
		// S3 answers these with 403, but the fix is "correct the
		// credential", not "grant access".
		return providererr.KindAuthentication
	case "NoSuchBucket", "NoSuchKey", "NotFound":
		return providererr.KindNotFound
	case "PreconditionFailed", "ConditionalRequestConflict":
		return providererr.KindConflict
	case "SlowDown":
		return providererr.KindRateLimited
	case "PermanentRedirect", "AuthorizationHeaderMalformed", "IllegalLocationConstraintException":
		return providererr.KindConfiguration
	}
	if status == 0 {
		return providererr.KindInternal
	}
	return providererr.KindFromStatus(status)
}

func hintFor(code string, status int, s Settings) string {
	switch code {
	case "NoSuchBucket":
		return fmt.Sprintf("bucket %q does not exist", s.Bucket)
	case "InvalidAccessKeyId", "SignatureDoesNotMatch":
		if s.Auth == AuthStatic {
			return fmt.Sprintf("the access key was rejected; check %s and %s", s.AccessKeyIDEnv, s.SecretAccessKeyEnv)
		}
		return "the access key was rejected"
	case "ExpiredToken", "InvalidToken", "TokenRefreshRequired":
		if s.SessionTokenEnv != "" {
			return "the session token was rejected or has expired; refresh " + s.SessionTokenEnv
		}
		return "the session token was rejected or has expired"
	case "PermanentRedirect", "AuthorizationHeaderMalformed", "IllegalLocationConstraintException":
		return fmt.Sprintf("the bucket is not in region %q; set option %q to the bucket's region", s.Region, OptRegion)
	case "AccessDenied":
		return "the credential lacks permission; scans need s3:ListBucket and s3:GetObject, writing copies needs s3:PutObject and rolling back needs s3:DeleteObject"
	case "PreconditionFailed", "ConditionalRequestConflict":
		return "the object already exists or changed; Vyom never overwrites and only deletes copies it wrote, unchanged"
	}
	if status == http.StatusMovedPermanently {
		return fmt.Sprintf("the bucket is not in region %q; set option %q to the bucket's region", s.Region, OptRegion)
	}
	return ""
}

// isNotImplemented reports whether the service rejected a feature it does not
// support, such as a conditional delete on an older S3-compatible server.
func isNotImplemented(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "NotImplemented" {
		return true
	}
	var sc statusCoder
	return errors.As(err, &sc) && sc.HTTPStatusCode() == http.StatusNotImplemented
}

func asProviderErr(err error) (*providererr.Error, bool) {
	var pe *providererr.Error
	ok := errors.As(err, &pe)
	return pe, ok
}
