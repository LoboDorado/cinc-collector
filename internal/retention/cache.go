package retention

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/cinc-project/cinc-collector/internal/store"
)

// DefaultCacheTTL is how long Cache trusts what it read before reading the
// settings again.
const DefaultCacheTTL = 60 * time.Second

// Lister reads every org's saved settings. store.RetentionStore is one.
type Lister interface {
	List(ctx context.Context) ([]store.RetentionSettings, error)
}

// Cache holds every org's settings in memory for ingest, which checks
// raw_messages and resources on every converge message. It reads the whole
// table at most once per TTL, in the request that finds its copy stale,
// while other requests go on with the stale copy. So ingest adds no
// database read per report. A failed read keeps the old copy and is
// retried after another TTL. Before the first read succeeds, every org has
// the defaults (keep everything), which is also what an org with no saved
// settings gets.
//
// Settings saved on another replica take up to one TTL to apply here; Put
// applies ones saved on this replica at once.
type Cache struct {
	src Lister
	ttl time.Duration
	now func() time.Time

	mu         sync.Mutex
	byOrg      map[string]store.RetentionSettings
	readAt     time.Time // zero: never read
	refreshing bool
	putDuring  map[string]store.RetentionSettings // Puts made while a read was in flight
}

// NewCache returns a Cache reading from src, trusting each read for ttl
// (DefaultCacheTTL if 0), judging time by now (time.Now if nil).
func NewCache(src Lister, ttl time.Duration, now func() time.Time) *Cache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &Cache{src: src, ttl: ttl, now: now}
}

// Get returns org's settings as last read, or the defaults if it has none.
func (c *Cache) Get(ctx context.Context, org string) store.RetentionSettings {
	c.refreshIfStale(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.byOrg[org]; ok {
		return s
	}
	return store.DefaultRetention(org)
}

// Converge returns org's converge run settings. A nil Cache answers the
// defaults: keep everything.
func (c *Cache) Converge(ctx context.Context, org string) store.ConvergeRetention {
	if c == nil {
		return store.DefaultRetention(org).ConvergeRuns
	}
	return c.Get(ctx, org).ConvergeRuns
}

// RawMessages returns org's raw_messages setting. A nil Cache answers
// store.RawMessagesAll.
func (c *Cache) RawMessages(ctx context.Context, org string) string {
	return c.Converge(ctx, org).RawMessages
}

// Resources returns org's converge_runs.resources setting. A nil Cache
// answers store.ResourcesAll.
func (c *Cache) Resources(ctx context.Context, org string) string {
	return c.Converge(ctx, org).Resources
}

// Put records settings this replica just saved, so they apply here at once.
func (c *Cache) Put(s store.RetentionSettings) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byOrg == nil {
		c.byOrg = map[string]store.RetentionSettings{}
	}
	c.byOrg[s.Org] = s
	if c.refreshing {
		// The read in flight may have started before this save, so its
		// result mustn't replace it.
		if c.putDuring == nil {
			c.putDuring = map[string]store.RetentionSettings{}
		}
		c.putDuring[s.Org] = s
	}
}

func (c *Cache) refreshIfStale(ctx context.Context) {
	c.mu.Lock()
	if c.refreshing || (!c.readAt.IsZero() && c.now().Sub(c.readAt) < c.ttl) {
		c.mu.Unlock()
		return
	}
	c.refreshing = true
	c.mu.Unlock()

	// A client hanging up mid-read shouldn't fail the read for everyone.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	list, err := c.src.List(readCtx)
	cancel()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshing = false
	c.readAt = c.now()
	if err != nil {
		slog.Warn("retention: cannot read retention settings; using the last ones read", "error", err)
		c.putDuring = nil
		return
	}
	byOrg := make(map[string]store.RetentionSettings, len(list))
	for _, s := range list {
		byOrg[s.Org] = s
	}
	for org, s := range c.putDuring {
		byOrg[org] = s
	}
	c.putDuring = nil
	c.byOrg = byOrg
}
