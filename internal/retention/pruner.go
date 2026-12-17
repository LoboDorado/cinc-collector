package retention

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/cinc-project/cinc-collector/internal/store"
)

// Store is what the pruner needs. store.RetentionStore is one; see it for
// what each statement does.
type Store interface {
	List(ctx context.Context) ([]store.RetentionSettings, error)
	RecordPrune(ctx context.Context, org string, p store.PruneResult) error
	DeleteRunsOlderThan(ctx context.Context, org string, cutoff time.Time, limit int) (int64, error)
	DeleteRunsBeyondKeep(ctx context.Context, org string, keep, limit int) (int64, error)
	ClearRawMessages(ctx context.Context, org string, keepLatest bool, limit int) (int64, error)
	TrimRunResources(ctx context.Context, org string, limit int) (int64, error)
	DeleteReportsOlderThan(ctx context.Context, org string, cutoff time.Time, limit int) (int64, error)
	DeleteReportsBeyondKeep(ctx context.Context, org string, keep, limit int) (int64, error)
}

// Defaults for PrunerOptions.
const (
	DefaultInterval   = time.Hour
	DefaultFirstDelay = time.Minute
	DefaultBatchSize  = 1000
	// DefaultTrimBatchSize is far below DefaultBatchSize because trimming
	// reads and rewrites each run's resources, 0.3 to 1.1 MB on a real
	// node, inside the statement: 25 runs is about 30 MB at most.
	DefaultTrimBatchSize = 25
)

// PrunerOptions configures a Pruner. Zero values take the defaults above,
// except Interval: Run does nothing when it's 0.
type PrunerOptions struct {
	Interval   time.Duration // time between passes; 0 or less turns Run off
	FirstDelay time.Duration // time from Run to the first pass
	BatchSize  int           // most rows one delete or raw-message statement changes
	// TrimBatchSize is the most runs one statement trims the resources of
	// (converge_runs.resources "changed").
	TrimBatchSize int
	Now           func() time.Time
	Logger        *slog.Logger
	// ConflictRetries is how many times a statement refused for a write
	// conflict with another replica is retried (default 5), ConflictBackoff
	// the base wait before each retry (default 200ms, doubled each time).
	ConflictRetries int
	ConflictBackoff time.Duration
}

// Pruner deletes converge runs and compliance reports, clears converge
// runs' raw messages, and trims their resources, as each org's saved
// settings say. Every replica runs one: each statement picks its rows
// afresh and touches at most BatchSize of them (TrimBatchSize when
// trimming), takes no locks, and is retried when it collides with another
// replica's, so passes running at once only share the work. It never
// touches the nodes table.
type Pruner struct {
	store Store
	opts  PrunerOptions
}

// NewPruner returns a Pruner over st.
func NewPruner(st Store, opts PrunerOptions) *Pruner {
	if opts.FirstDelay <= 0 {
		opts.FirstDelay = DefaultFirstDelay
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchSize
	}
	if opts.TrimBatchSize <= 0 {
		opts.TrimBatchSize = DefaultTrimBatchSize
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.ConflictRetries <= 0 {
		opts.ConflictRetries = 5
	}
	if opts.ConflictBackoff <= 0 {
		opts.ConflictBackoff = 200 * time.Millisecond
	}
	return &Pruner{store: st, opts: opts}
}

// Run makes a pass over every org about FirstDelay after it's called, then
// one every Interval, until ctx ends. Each wait gets up to a tenth more at
// random, so replicas started together drift apart. It returns at once if
// Interval is 0 or less.
func (p *Pruner) Run(ctx context.Context) {
	if p.opts.Interval <= 0 {
		return
	}
	p.opts.Logger.Info("retention: pruner started", "interval", p.opts.Interval.String(), "first_pass_in", p.opts.FirstDelay.String())
	timer := time.NewTimer(withJitter(p.opts.FirstDelay))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			p.opts.Logger.Info("retention: pruner stopped")
			return
		case <-timer.C:
		}
		p.PruneAll(ctx)
		timer.Reset(withJitter(p.opts.Interval))
	}
}

func withJitter(d time.Duration) time.Duration {
	if d < 10 {
		return d
	}
	return d + rand.N(d/10)
}

// PruneAll makes one pass over every org with saved settings. An org's
// failure is logged and recorded, and the pass goes on to the next org.
func (p *Pruner) PruneAll(ctx context.Context) {
	list, err := p.store.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			p.opts.Logger.Error("retention: cannot list orgs' retention settings", "error", err)
		}
		return
	}
	for _, s := range list {
		if ctx.Err() != nil {
			return
		}
		p.PruneOrg(ctx, s)
	}
}

// PruneOrg makes one pass over s.Org under s, records it as the org's
// last_prune, logs it, and returns it. A pass cut short by ctx ending (a
// shutdown) is logged but not recorded.
func (p *Pruner) PruneOrg(ctx context.Context, s store.RetentionSettings) store.PruneResult {
	start := p.opts.Now()
	res, err := p.prune(ctx, s, start)
	res.At = start.UTC()
	log := p.opts.Logger.With(
		"org", s.Org,
		"converge_runs_deleted", res.ConvergeRunsDeleted,
		"compliance_reports_deleted", res.ComplianceReportsDeleted,
		"raw_messages_cleared", res.RawMessagesCleared,
		"resources_trimmed", res.ResourcesTrimmed,
		"duration", p.opts.Now().Sub(start).Round(time.Millisecond).String(),
	)
	if err != nil {
		res.Error = err.Error()
		if ctx.Err() != nil {
			log.Info("retention: prune interrupted", "error", err)
			return res
		}
		log.Error("retention: prune failed", "error", err)
	} else {
		log.Info("retention: pruned")
	}
	if err := p.retry(ctx, func() error { return p.store.RecordPrune(ctx, s.Org, res) }); err != nil {
		p.opts.Logger.Error("retention: cannot record prune", "org", s.Org, "error", err)
	}
	return res
}

// prune runs each statement s calls for until it's done, deleting by age
// before by count, so the ranking reads fewer rows, then clearing raw
// messages and trimming resources of the runs left. It stops at the first
// error.
func (p *Pruner) prune(ctx context.Context, s store.RetentionSettings, now time.Time) (store.PruneResult, error) {
	var res store.PruneResult
	org, limit, trimLimit := s.Org, p.opts.BatchSize, p.opts.TrimBatchSize
	conv, comp := s.ConvergeRuns, s.ComplianceReports

	steps := []struct {
		on    bool
		count *int64
		limit int
		batch func() (int64, error)
	}{
		{conv.MaxAgeDays > 0, &res.ConvergeRunsDeleted, limit, func() (int64, error) {
			return p.store.DeleteRunsOlderThan(ctx, org, daysBefore(now, conv.MaxAgeDays), limit)
		}},
		{conv.KeepPerNode > 0, &res.ConvergeRunsDeleted, limit, func() (int64, error) {
			return p.store.DeleteRunsBeyondKeep(ctx, org, conv.KeepPerNode, limit)
		}},
		{conv.RawMessages == store.RawMessagesLatest || conv.RawMessages == store.RawMessagesNone, &res.RawMessagesCleared, limit, func() (int64, error) {
			return p.store.ClearRawMessages(ctx, org, conv.RawMessages == store.RawMessagesLatest, limit)
		}},
		{conv.Resources == store.ResourcesChanged, &res.ResourcesTrimmed, trimLimit, func() (int64, error) {
			return p.store.TrimRunResources(ctx, org, trimLimit)
		}},
		{comp.MaxAgeDays > 0, &res.ComplianceReportsDeleted, limit, func() (int64, error) {
			return p.store.DeleteReportsOlderThan(ctx, org, daysBefore(now, comp.MaxAgeDays), limit)
		}},
		{comp.KeepPerNode > 0, &res.ComplianceReportsDeleted, limit, func() (int64, error) {
			return p.store.DeleteReportsBeyondKeep(ctx, org, comp.KeepPerNode, limit)
		}},
	}
	for _, st := range steps {
		if !st.on {
			continue
		}
		for {
			var n int64
			err := p.retry(ctx, func() (err error) {
				n, err = st.batch()
				return err
			})
			if err != nil {
				return res, err
			}
			*st.count += n
			if n < int64(st.limit) {
				break
			}
		}
	}
	return res, nil
}

// retry runs fn, and again after a growing wait each time it fails with a
// write conflict, up to ConflictRetries more times.
func (p *Pruner) retry(ctx context.Context, fn func() error) error {
	wait := p.opts.ConflictBackoff
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil || !store.IsWriteConflict(err) || attempt >= p.opts.ConflictRetries {
			return err
		}
		p.opts.Logger.Debug("retention: write conflict with another pruner, retrying", "error", err, "attempt", attempt+1)
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait + rand.N(wait)):
		}
		wait *= 2
	}
}

func daysBefore(now time.Time, days int) time.Time {
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}
