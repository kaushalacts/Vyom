package azureblob

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/kaushalacts/vyom/internal/providererr"
)

// redactedError carries a scrubbed message while keeping the original error
// reachable through errors.Is/As (for example *azcore.ResponseError).
//
// The Azure SDK's error text includes the full request URL, which for SAS
// auth contains the token. Only the redacted text is ever rendered.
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

// classify converts an SDK error into a *providererr.Error. The resulting
// message is built from the status and Azure error code only, never from the
// SDK's raw text.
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

	var re *azcore.ResponseError
	if errors.As(err, &re) {
		kind := kindForResponse(re)
		code := re.ErrorCode
		if code == "" {
			code = http.StatusText(re.StatusCode)
		}
		msg := fmt.Sprintf("HTTP %d %s", re.StatusCode, code)
		if key != "" {
			msg += fmt.Sprintf(" for blob %q", key)
		}
		if hint := hintForCode(re.ErrorCode, p.settings); hint != "" {
			msg += ": " + hint
		}
		opts := []providererr.Option{providererr.WithStatus(re.StatusCode), providererr.WithMessage(msg)}
		if re.RawResponse != nil {
			if s, err := strconv.Atoi(re.RawResponse.Header.Get("Retry-After")); err == nil && s > 0 {
				opts = append(opts, providererr.WithRetryAfter(s))
			}
		}
		return providererr.New(kind, ProviderName, op, safe, opts...)
	}

	var authErr *azidentity.AuthenticationFailedError
	if errors.As(err, &authErr) || strings.Contains(err.Error(), "DefaultAzureCredential") {
		return providererr.New(providererr.KindAuthentication, ProviderName, op, safe,
			providererr.WithMessage("Microsoft Entra ID authentication failed; run 'az login', or set AZURE_CLIENT_ID/AZURE_TENANT_ID/AZURE_CLIENT_SECRET, or use a managed identity"))
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		kind := providererr.KindUnavailable
		if netErr.Timeout() {
			kind = providererr.KindTimeout
		}
		return providererr.New(kind, ProviderName, op, safe,
			providererr.WithMessage("network error reaching "+p.settings.ServiceURL.Host+": "+safe.msg))
	}

	return providererr.New(providererr.KindInternal, ProviderName, op, safe, providererr.WithMessage(safe.msg))
}

func kindForResponse(re *azcore.ResponseError) providererr.Kind {
	switch re.ErrorCode {
	case "AuthenticationFailed", "InvalidAuthenticationInfo", "NoAuthenticationInformation":
		// Azure answers a bad signature or an expired SAS with 403, but the
		// operator's fix is "correct the credential", not "grant access".
		return providererr.KindAuthentication
	case "ContainerNotFound", "BlobNotFound", "ResourceNotFound":
		return providererr.KindNotFound
	case "BlobAlreadyExists", "ConditionNotMet":
		return providererr.KindConflict
	}
	return providererr.KindFromStatus(re.StatusCode)
}

func hintForCode(code string, s Settings) string {
	switch code {
	case "ContainerNotFound":
		return fmt.Sprintf("container %q does not exist in account %q", s.Container, s.Account)
	case "AuthenticationFailed":
		switch s.Auth {
		case AuthSharedKey:
			return "the account key was rejected; check " + s.AccountKeyEnv
		case AuthSAS:
			return "the SAS token was rejected or has expired; check " + s.SASTokenEnv
		}
		return "credentials were rejected"
	case "AuthorizationPermissionMismatch", "AuthorizationFailure":
		if s.Auth == AuthEntraID {
			return "the identity needs 'Storage Blob Data Reader' to scan, or 'Storage Blob Data Contributor' to write optimized copies"
		}
		return "the credential lacks permission; a SAS needs read (r) and list (l) to scan, plus create (c) and write (w) to write copies and delete (d) to roll them back"
	case "BlobAlreadyExists":
		return "a blob with this name already exists; Vyom never overwrites"
	case "ConditionNotMet":
		return "the blob changed since Vyom wrote it, so it was left in place"
	}
	return ""
}

func errorsAs(err error, target **providererr.Error) bool { return errors.As(err, target) }
