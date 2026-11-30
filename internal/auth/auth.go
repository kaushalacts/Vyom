// Package auth creates and verifies API tokens.
//
// A token is "vyom_" followed by 32 random bytes in URL-safe base64. Only its
// SHA-256 hash is stored; a database leak does not reveal usable tokens. The
// first characters are kept as a display prefix so people can tell tokens
// apart without seeing them.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository"
	"github.com/kaushalacts/vyom/pkg/models"
)

// TokenPrefix starts every token, so secret scanners and people can spot one.
const TokenPrefix = "vyom_"

const (
	secretBytes   = 32
	displayLength = len(TokenPrefix) + 8
)

// Hash returns the stored form of a token.
func Hash(token string) string {
	s := sha256.Sum256([]byte(token))
	return hex.EncodeToString(s[:])
}

// ParseScopes validates a comma-separated scope list.
func ParseScopes(s string) ([]string, error) {
	valid := map[string]bool{}
	for _, v := range models.Scopes() {
		valid[v] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(strings.ToLower(p))
		if p == "" || seen[p] {
			continue
		}
		if !valid[p] {
			return nil, providererr.Configuration("auth", "scopes",
				fmt.Sprintf("unknown scope %q (use %s)", p, strings.Join(models.Scopes(), ", ")))
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, providererr.Configuration("auth", "scopes", "at least one scope is required")
	}
	return out, nil
}

// Create generates a token, stores its hash and returns the token secret,
// which is not recoverable afterwards.
func Create(ctx context.Context, db repository.TokenRepo, name string, scopes []string, ttl time.Duration, now time.Time) (string, *models.APIToken, error) {
	if strings.TrimSpace(name) == "" {
		return "", nil, providererr.Configuration("auth", "create", "a token name is required")
	}
	buf := make([]byte, secretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, providererr.Internal("auth", "create", err)
	}
	secret := TokenPrefix + base64.RawURLEncoding.EncodeToString(buf)
	t := &models.APIToken{Name: name, Prefix: secret[:displayLength], Scopes: scopes, CreatedAt: now.UTC()}
	if ttl > 0 {
		exp := now.UTC().Add(ttl)
		t.ExpiresAt = &exp
	}
	if err := db.CreateToken(ctx, t, Hash(secret)); err != nil {
		return "", nil, err
	}
	return secret, t, nil
}

// Verify returns the active token for a presented secret. Every failure is
// reported as the same authentication error, so callers cannot probe which
// tokens exist.
func Verify(ctx context.Context, db repository.TokenRepo, secret string, now time.Time) (*models.APIToken, error) {
	denied := providererr.New(providererr.KindAuthentication, "auth", "verify", nil,
		providererr.WithMessage("missing, invalid, expired or revoked API token"))
	if !strings.HasPrefix(secret, TokenPrefix) || len(secret) < displayLength+8 {
		return nil, denied
	}
	t, err := db.TokenByHash(ctx, Hash(secret))
	if providererr.Is(err, providererr.KindNotFound) {
		return nil, denied
	}
	if err != nil {
		return nil, err
	}
	if !t.Active(now) {
		return nil, denied
	}
	return t, nil
}
