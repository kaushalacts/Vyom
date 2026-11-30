package models

import (
	"testing"
	"time"
)

func TestTokenScopes(t *testing.T) {
	cases := []struct {
		have []string
		want map[string]bool
	}{
		{[]string{ScopeRead}, map[string]bool{ScopeRead: true, ScopeScan: false, ScopeApply: false, ScopeAdmin: false}},
		{[]string{ScopeScan}, map[string]bool{ScopeRead: true, ScopeScan: true, ScopeApply: false, ScopeAdmin: false}},
		{[]string{ScopeApply}, map[string]bool{ScopeRead: true, ScopeScan: true, ScopeApply: true, ScopeAdmin: false}},
		{[]string{ScopeAdmin}, map[string]bool{ScopeRead: true, ScopeScan: true, ScopeApply: true, ScopeAdmin: true}},
		{[]string{"bogus"}, map[string]bool{ScopeRead: false, "bogus": false}},
		{nil, map[string]bool{ScopeRead: false}},
	}
	for _, c := range cases {
		tok := APIToken{Scopes: c.have}
		for scope, want := range c.want {
			if got := tok.Allows(scope); got != want {
				t.Errorf("%v allows %q = %v, want %v", c.have, scope, got, want)
			}
		}
	}
}

func TestTokenActive(t *testing.T) {
	now := time.Now()
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	if !(APIToken{}).Active(now) || !(APIToken{ExpiresAt: &future}).Active(now) {
		t.Error("token should be active")
	}
	if (APIToken{ExpiresAt: &past}).Active(now) || (APIToken{RevokedAt: &past}).Active(now) {
		t.Error("expired or revoked token must not be active")
	}
}
