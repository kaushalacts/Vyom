package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// CreateToken stores a token by the hash of its secret.
func (d *DB) CreateToken(ctx context.Context, t *models.APIToken, hash string) error {
	if t.ID == "" {
		t.ID = models.NewID(models.PrefixToken)
	}
	_, err := d.q.ExecContext(ctx, `
		INSERT INTO api_tokens (id, name, token_hash, prefix, scopes, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, t.ID, t.Name, hash, t.Prefix, strings.Join(t.Scopes, ","), t.CreatedAt.UTC().Format(time.RFC3339), nullTimePtr(t.ExpiresAt))
	if err != nil {
		return providererr.Wrap(err, "sqlite", "CreateToken", providererr.KindInternal)
	}
	return nil
}

// TokenByHash finds a token by the hash of its secret.
func (d *DB) TokenByHash(ctx context.Context, hash string) (*models.APIToken, error) {
	return scanToken(d.q.QueryRowContext(ctx, tokenSelect+" WHERE token_hash = ?", hash))
}

// ListTokens returns every token, newest first.
func (d *DB) ListTokens(ctx context.Context) ([]models.APIToken, error) {
	rows, err := d.q.QueryContext(ctx, tokenSelect+" ORDER BY created_at DESC, id DESC")
	if err != nil {
		return nil, providererr.Wrap(err, "sqlite", "ListTokens", providererr.KindInternal)
	}
	defer rows.Close()
	out := []models.APIToken{}
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// RevokeToken marks a token revoked. Revoking twice is not an error.
func (d *DB) RevokeToken(ctx context.Context, id string, at time.Time) error {
	res, err := d.q.ExecContext(ctx,
		"UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?", at.UTC().Format(time.RFC3339), id)
	if err != nil {
		return providererr.Wrap(err, "sqlite", "RevokeToken", providererr.KindInternal)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return providererr.NotFound("sqlite", "RevokeToken", id)
	}
	return nil
}

// TouchToken records when a token was last used.
func (d *DB) TouchToken(ctx context.Context, id string, at time.Time) error {
	_, err := d.q.ExecContext(ctx, "UPDATE api_tokens SET last_used_at = ? WHERE id = ?", at.UTC().Format(time.RFC3339), id)
	if err != nil {
		return providererr.Wrap(err, "sqlite", "TouchToken", providererr.KindInternal)
	}
	return nil
}

const tokenSelect = `SELECT id, name, prefix, scopes, created_at, last_used_at, expires_at, revoked_at FROM api_tokens`

func scanToken(s interface{ Scan(...any) error }) (*models.APIToken, error) {
	var t models.APIToken
	var scopes, created string
	var used, expires, revoked sql.NullString
	if err := s.Scan(&t.ID, &t.Name, &t.Prefix, &scopes, &created, &used, &expires, &revoked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, providererr.NotFound("sqlite", "token", "")
		}
		return nil, providererr.Wrap(err, "sqlite", "scanToken", providererr.KindMalformedResponse)
	}
	t.Scopes = strings.Split(scopes, ",")
	t.CreatedAt, _ = time.Parse(time.RFC3339, created)
	t.LastUsedAt, t.ExpiresAt, t.RevokedAt = parseTimePtr(used), parseTimePtr(expires), parseTimePtr(revoked)
	return &t, nil
}

func parseTimePtr(s sql.NullString) *time.Time {
	if !s.Valid || s.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s.String)
	if err != nil {
		return nil
	}
	return &t
}

func nullTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}
