package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Principal is an authenticated key: who it is, the org it acts in, what it
// may do, and when it stops working.
type Principal struct {
	ID        string
	Name      string
	Org       string // the key's home org; every request it makes is scoped to it
	Grants    Grants
	ExpiresAt *time.Time // nil: never expires
}

// Store is the minimal persistence surface Middleware needs. store.TokenStore
// implements it; tests can fake it without a real database.
type Store interface {
	// Authenticate returns the unrevoked key whose hash is tokenHash, or nil
	// if there is none, and best-effort records its use. It must not fail
	// the request on a last-used-at update error. Expiry is the
	// middleware's to check.
	Authenticate(ctx context.Context, tokenHash string) (*Principal, error)
}

type contextKey int

const principalContextKey contextKey = iota

// PrincipalFrom returns the authenticated key from a request context
// populated by Middleware.Require, or nil.
func PrincipalFrom(ctx context.Context) *Principal {
	p, _ := ctx.Value(principalContextKey).(*Principal)
	return p
}

// TokenOrg returns the authenticated key's home org, if any, from a request
// context populated by Middleware.Require.
func TokenOrg(ctx context.Context) string { return TokenOrgOf(PrincipalFrom(ctx)) }

// TokenOrgOf returns p's home org, or "" for no principal.
func TokenOrgOf(p *Principal) string {
	if p == nil {
		return ""
	}
	return p.Org
}

// WithPrincipal returns ctx carrying p, as Require does. Tests use it to
// call handlers directly.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalContextKey, p)
}

// Middleware enforces key authentication and each route's permission.
type Middleware struct {
	store Store
	now   func() time.Time
}

// NewMiddleware returns a Middleware backed by store, judging expiry by now
// (time.Now if nil).
func NewMiddleware(store Store, now func() time.Time) *Middleware {
	if now == nil {
		now = time.Now
	}
	return &Middleware{store: store, now: now}
}

// Require wraps next so it runs only for requests carrying a valid,
// unexpired key that holds perm. An empty perm accepts any valid key.
// Namespace-scoped permissions are checked here only for being held at all;
// the handler checks the namespace (Grants.Allows).
//
// On failure it writes the same {"error": [...]} JSON shape used everywhere
// else, duplicated here (rather than imported from internal/api) to avoid a
// package cycle, matching cinc-server-ng's own precedent of keeping
// auth-layer error responses self-contained.
func (m *Middleware) Require(perm Permission, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			writeAuthError(w, http.StatusUnauthorized, "missing or malformed Authorization or X-Data-Collector-Token header")
			return
		}

		p, err := m.store.Authenticate(r.Context(), HashToken(token))
		if err != nil {
			writeAuthError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if p == nil {
			writeAuthError(w, http.StatusUnauthorized, "invalid or revoked token")
			return
		}
		if p.ExpiresAt != nil && !m.now().Before(*p.ExpiresAt) {
			writeAuthError(w, http.StatusUnauthorized, "key expired at "+p.ExpiresAt.UTC().Format(time.RFC3339))
			return
		}
		if perm != "" && !p.Grants.Has(perm) {
			writeAuthError(w, http.StatusForbidden, "this key lacks the "+string(perm)+" permission")
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	}
}

func bearerToken(r *http.Request) (string, bool) {
	if h := r.Header.Get("Authorization"); h != "" {
		const prefix = "Bearer "
		if strings.HasPrefix(h, prefix) {
			if token := strings.TrimSpace(h[len(prefix):]); token != "" {
				return token, true
			}
		}
		return "", false
	}
	// The ingest endpoint's real callers don't send Authorization: Bearer at
	// all -- chef-client's data_collector handler reaches it only via
	// cinc-server-ng's signed reverse proxy, which injects the token as
	// X-Data-Collector-Token (mirroring Chef Infra Server's own
	// data_collector['token'] forwarding), and InSpec's own automate
	// reporter (lib/inspec/reporters/automate.rb's send_report) sets the
	// same header directly, with no "Bearer " prefix. Neither tool can be
	// reconfigured to send a different header, so this is the ingest
	// endpoint's actual wire format, not a second scheme invented here --
	// every other route's documented header is Authorization: Bearer.
	if token := strings.TrimSpace(r.Header.Get("X-Data-Collector-Token")); token != "" {
		return token, true
	}
	return "", false
}

func writeAuthError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error []string `json:"error"`
	}{Error: []string{message}})
}
