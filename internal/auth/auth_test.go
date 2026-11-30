package auth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/repository/sqlite"
	"github.com/kaushalacts/vyom/pkg/models"
)

func TestCreateVerifyRevoke(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.New(filepath.Join(t.TempDir(), "vyom.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()

	secret, tok, err := Create(ctx, db, "ci", []string{models.ScopeScan}, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, TokenPrefix) || len(secret) < 45 || !strings.HasPrefix(secret, tok.Prefix) {
		t.Fatalf("secret %q / prefix %q", secret, tok.Prefix)
	}
	got, err := Verify(ctx, db, secret, now)
	if err != nil || got.ID != tok.ID || !got.Allows(models.ScopeRead) || got.Allows(models.ScopeApply) {
		t.Fatalf("verify = %+v, %v", got, err)
	}

	// The database holds only the hash.
	all, _ := db.ListTokens(ctx)
	if len(all) != 1 || strings.Contains(all[0].Prefix+all[0].Name, secret[displayLength:]) {
		t.Fatalf("listing leaks the secret: %+v", all)
	}

	for _, bad := range []string{"", "Bearer x", "vyom_short", secret + "x", strings.Replace(secret, "vyom_", "VYOM_", 1)} {
		if _, err := Verify(ctx, db, bad, now); !providererr.Is(err, providererr.KindAuthentication) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}

	if err := db.RevokeToken(ctx, tok.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, db, secret, now); !providererr.Is(err, providererr.KindAuthentication) {
		t.Errorf("revoked token accepted: %v", err)
	}

	exp, _, _ := Create(ctx, db, "short", []string{models.ScopeRead}, time.Minute, now)
	if _, err := Verify(ctx, db, exp, now.Add(2*time.Minute)); !providererr.Is(err, providererr.KindAuthentication) {
		t.Errorf("expired token accepted: %v", err)
	}
	if err := db.RevokeToken(ctx, "tok_missing", now); !providererr.Is(err, providererr.KindNotFound) {
		t.Errorf("revoke unknown: %v", err)
	}
}

func TestParseScopes(t *testing.T) {
	if s, err := ParseScopes(" Read, scan ,read"); err != nil || strings.Join(s, ",") != "read,scan" {
		t.Errorf("got %v, %v", s, err)
	}
	for _, bad := range []string{"", ",", "root", "read,sudo"} {
		if _, err := ParseScopes(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
