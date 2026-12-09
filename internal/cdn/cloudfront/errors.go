package cloudfront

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
// reachable through errors.Is/As.
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

type statusCoder interface{ HTTPStatusCode() int }

// classify converts an S3 SDK error into a *providererr.Error. The message is
// built from the status and S3 error code, never from the SDK's raw text.
func (p *Provider) classify(err error, op, key string) error {
	safe := &redactedError{msg: p.redactor.Redact(err.Error()), cause: err}
	switch {
	case errors.Is(err, context.Canceled):
		return providererr.New(providererr.KindCancelled, ProviderName, op, safe, providererr.WithMessage("cancelled"))
	case errors.Is(err, context.DeadlineExceeded):
		return providererr.New(providererr.KindTimeout, ProviderName, op, safe, providererr.WithMessage("deadline exceeded"))
	}
	if strings.Contains(err.Error(), "failed to retrieve credentials") ||
		strings.Contains(err.Error(), "failed to refresh cached credentials") {
		msg := "no AWS credentials found; set AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, run 'aws sso login', or use an instance, task or pod role"
		if p.settings.Profile != "" {
			msg = fmt.Sprintf("could not get credentials for AWS profile %q; check ~/.aws/config, or run 'aws sso login --profile %s'",
				p.settings.Profile, p.settings.Profile)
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
		label := code
		if label == "" {
			label = http.StatusText(status)
		}
		msg := fmt.Sprintf("HTTP %d %s", status, label)
		if key != "" {
			msg += fmt.Sprintf(" for log %q", key)
		}
		if hint := p.hint(code, status); hint != "" {
			msg += ": " + hint
		}
		opts := []providererr.Option{providererr.WithMessage(msg)}
		if status != 0 {
			opts = append(opts, providererr.WithStatus(status))
		}
		return providererr.New(kindFor(code, status), ProviderName, op, safe, opts...)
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
		return providererr.KindAuthentication
	case "NoSuchBucket", "NoSuchKey", "NotFound":
		return providererr.KindNotFound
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

func (p *Provider) hint(code string, status int) string {
	s := p.settings
	switch code {
	case "NoSuchBucket":
		return fmt.Sprintf("log bucket %q does not exist", s.Bucket)
	case "InvalidAccessKeyId", "SignatureDoesNotMatch":
		if s.Auth == AuthStatic {
			return fmt.Sprintf("the access key was rejected; check %s and %s", s.AccessKeyIDEnv, s.SecretAccessKeyEnv)
		}
		return "the access key was rejected"
	case "ExpiredToken", "InvalidToken", "TokenRefreshRequired":
		return "the session token was rejected or has expired"
	case "PermanentRedirect", "AuthorizationHeaderMalformed", "IllegalLocationConstraintException":
		return fmt.Sprintf("the log bucket is not in region %q; set option %q to its region", s.Region, OptRegion)
	case "AccessDenied":
		return "the credential needs s3:ListBucket and s3:GetObject on the log bucket (and kms:Decrypt if the logs are KMS-encrypted)"
	}
	if status == http.StatusMovedPermanently {
		return fmt.Sprintf("the log bucket is not in region %q; set option %q to its region", s.Region, OptRegion)
	}
	return ""
}
