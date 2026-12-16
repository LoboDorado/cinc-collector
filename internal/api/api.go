// Package api implements Cinc Collector's HTTP handlers: the Chef
// Automate-compatible data-collector ingest endpoint, the query API for
// Cinc Console, the InSpec profile store, and system/health endpoints.
package api

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/metrics"
	"github.com/cinc-project/cinc-collector/internal/retention"
	"github.com/cinc-project/cinc-collector/internal/storage"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// Pinger is satisfied by store.DB; declared as an interface here so tests
// can fake it without a real database.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Options configures the API.
type Options struct {
	DB         Pinger
	Tokens     *store.TokenStore
	Nodes      *store.NodeStore
	Runs       *store.RunStore
	Reports    *store.ReportStore
	Profiles   *store.ProfileStore
	Namespaces *store.NamespaceStore
	Retention  *store.RetentionStore
	// RetentionCache gives ingest each org's raw_messages setting. If nil,
	// every org stores raw messages, as with no saved settings.
	RetentionCache *retention.Cache
	Blobs          storage.Backend
	Metrics        *metrics.Registry
	StatsUser      string
	StatsPassword  string
	BodyLimit      int64
	Now            func() time.Time
}

// API holds the dependencies for all HTTP handlers and builds the final
// http.Handler.
type API struct {
	opts     Options
	draining atomic.Bool
	auth     *auth.Middleware
}

// New constructs an API from Options.
func New(opts Options) *API {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	a := &API{opts: opts}
	if opts.Tokens != nil {
		a.auth = auth.NewMiddleware(opts.Tokens, opts.Now)
	}
	return a
}

// require wraps next so it runs only for a valid key holding perm (any
// valid key, for an empty perm), or runs it unauthenticated if no key store
// was configured (e.g. in tests exercising a single handler directly).
func (a *API) require(perm auth.Permission, next http.HandlerFunc) http.HandlerFunc {
	if a.auth == nil {
		return next
	}
	return a.auth.Require(perm, next)
}

// allows reports whether the request's key may use perm in namespace (see
// auth.Grants.Allows). With no key store configured, everything is allowed,
// as with require.
func (a *API) allows(r *http.Request, perm auth.Permission, namespace string) bool {
	if a.auth == nil {
		return true
	}
	p := auth.PrincipalFrom(r.Context())
	return p != nil && p.Grants.Allows(perm, namespace)
}

// actingUser returns the person a trusted caller (cinc-dashboard) says it
// is acting for, from X-Cinc-Acting-User, for the record only: it grants
// nothing. Control characters are dropped and it is capped at 200 bytes.
func actingUser(r *http.Request) string {
	v := strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, r.Header.Get("X-Cinc-Acting-User"))
	v = strings.TrimSpace(v)
	if len(v) > 200 {
		v = v[:200]
	}
	return v
}

// createdBy describes who made a change, for records like a key's or a
// namespace's created_by: the key's name, and the acting user if its caller
// gave one.
func createdBy(r *http.Request) string {
	who := "unauthenticated"
	if p := auth.PrincipalFrom(r.Context()); p != nil {
		who = "key " + p.Name
	}
	if u := actingUser(r); u != "" {
		who += " for " + u
	}
	return who
}

// Drain marks the API as draining: /_status starts returning 503 so a load
// balancer stops routing new traffic, while in-flight and already-accepted
// requests continue to be served normally.
func (a *API) Drain() { a.draining.Store(true) }

// Handler assembles the full middleware chain and route table.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()

	a.registerSystemRoutes(mux)
	a.registerIngestRoutes(mux)
	a.registerQueryRoutes(mux)
	a.registerProfileRoutes(mux)
	a.registerNamespaceRoutes(mux)
	a.registerKeyRoutes(mux)
	if a.opts.Retention != nil {
		a.registerRetentionRoutes(mux)
	}

	h := withJSONErrors(mux)
	h = a.instrument(h)
	if a.opts.BodyLimit > 0 {
		h = limitBody(h, a.opts.BodyLimit)
	}
	return h
}

func limitBody(next http.Handler, limit int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}
