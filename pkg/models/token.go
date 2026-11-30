package models

import "time"

// Token scopes. Each scope grants what the scopes before it grant, except
// that admin grants everything.
const (
	// ScopeRead views scans, assets, impacts, jobs, policies and providers.
	ScopeRead = "read"
	// ScopeScan starts scans, dry-run optimizations and provider checks.
	ScopeScan = "scan"
	// ScopeApply writes optimized copies to storage and rolls them back.
	ScopeApply = "apply"
	// ScopeAdmin manages providers and policies.
	ScopeAdmin = "admin"
)

// Scopes lists every scope, least privileged first.
func Scopes() []string { return []string{ScopeRead, ScopeScan, ScopeApply, ScopeAdmin} }

// APIToken describes an API token. The secret is never stored or returned
// after creation; Prefix identifies the token in listings and logs.
type APIToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// Active reports whether the token can authenticate at time now.
func (t APIToken) Active(now time.Time) bool {
	return t.RevokedAt == nil && (t.ExpiresAt == nil || now.Before(*t.ExpiresAt))
}

// Allows reports whether the token grants scope. Scopes are cumulative:
// apply includes scan, scan includes read. admin includes everything and is
// granted only by admin itself.
func (t APIToken) Allows(scope string) bool {
	rank := map[string]int{ScopeRead: 1, ScopeScan: 2, ScopeApply: 3}
	for _, s := range t.Scopes {
		switch {
		case s == ScopeAdmin:
			return true
		case scope == ScopeAdmin:
			continue
		case rank[s] > 0 && rank[scope] > 0 && rank[s] >= rank[scope]:
			return true
		}
	}
	return false
}
