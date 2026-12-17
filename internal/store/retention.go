package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// What a converge run keeps of its raw_message (ConvergeRetention.RawMessages).
const (
	RawMessagesAll    = "all"    // every run keeps it (the default)
	RawMessagesLatest = "latest" // only each node's newest run keeps it
	RawMessagesNone   = "none"   // ingest stores none, and the pruner clears what's there
)

// Which of a converge run's resources it keeps (ConvergeRetention.Resources),
// and what a stored run holds (ConvergeRun.ResourcesKept).
const (
	ResourcesAll     = "all"     // every resource the run reported (the default)
	ResourcesChanged = "changed" // only those whose status is updated or failed (ResourceChanged)
)

// ResourceChanged reports whether a resource with this status is one that
// ResourcesChanged keeps: chef-client's "updated" and "failed", not
// "up-to-date", "skipped" or "unprocessed". TrimRunResources's SQL
// spells out the same two statuses.
func ResourceChanged(status string) bool {
	return status == "updated" || status == "failed"
}

// ConvergeRetention is how long an org keeps converge runs. 0 is no limit.
type ConvergeRetention struct {
	KeepPerNode int    `json:"keep_per_node"` // each node's newest runs to keep, by start time
	MaxAgeDays  int    `json:"max_age_days"`  // delete runs that started longer ago than this
	RawMessages string `json:"raw_messages"`  // RawMessagesAll, RawMessagesLatest or RawMessagesNone
	// Resources is ResourcesAll or ResourcesChanged. Ingest stores only the
	// changed ones under ResourcesChanged, and the pruner trims runs stored
	// earlier. A run's raw message keeps every resource either way.
	Resources string `json:"resources"`
}

// ComplianceRetention is how long an org keeps compliance reports, judged by
// each report's end time, or its start time when it has none. 0 is no limit.
type ComplianceRetention struct {
	KeepPerNode int `json:"keep_per_node"`
	MaxAgeDays  int `json:"max_age_days"`
}

// PruneResult is what one pruning pass over an org did.
type PruneResult struct {
	At                       time.Time `json:"at"`
	ConvergeRunsDeleted      int64     `json:"converge_runs_deleted"`
	ComplianceReportsDeleted int64     `json:"compliance_reports_deleted"`
	RawMessagesCleared       int64     `json:"raw_messages_cleared"`
	ResourcesTrimmed         int64     `json:"resources_trimmed"` // runs whose resources were cut to the changed ones
	Error                    string    `json:"error"`
}

// RetentionSettings is an org's retention settings, as GET and PUT
// /api/v0/retention answer them.
type RetentionSettings struct {
	Org               string              `json:"org"`
	ConvergeRuns      ConvergeRetention   `json:"converge_runs"`
	ComplianceReports ComplianceRetention `json:"compliance_reports"`
	UpdatedAt         *time.Time          `json:"updated_at"` // nil until saved
	UpdatedBy         string              `json:"updated_by"`
	LastPrune         *PruneResult        `json:"last_prune"` // nil until a pass has run
}

// DefaultRetention returns the settings of an org that has saved none: keep
// everything, as the collector did before retention existed.
func DefaultRetention(org string) RetentionSettings {
	return RetentionSettings{Org: org, ConvergeRuns: ConvergeRetention{RawMessages: RawMessagesAll, Resources: ResourcesAll}}
}

// RetentionStore manages the retention_settings table, and the statements
// that prune converge_runs and compliance_reports under those settings.
type RetentionStore struct {
	db *DB
}

// NewRetentionStore returns a RetentionStore backed by db.
func NewRetentionStore(db *DB) *RetentionStore { return &RetentionStore{db: db} }

const retentionColumns = `org, converge_keep_per_node, converge_max_age_days, converge_raw_messages,
	converge_resources, compliance_keep_per_node, compliance_max_age_days, updated_at, COALESCE(updated_by, ''),
	last_prune_at, last_prune_converge_runs_deleted, last_prune_compliance_reports_deleted,
	last_prune_raw_messages_cleared, last_prune_resources_trimmed, COALESCE(last_prune_error, '')`

func scanRetention(row interface{ Scan(...any) error }) (RetentionSettings, error) {
	var s RetentionSettings
	var pruneAt *time.Time
	var p PruneResult
	if err := row.Scan(&s.Org,
		&s.ConvergeRuns.KeepPerNode, &s.ConvergeRuns.MaxAgeDays, &s.ConvergeRuns.RawMessages,
		&s.ConvergeRuns.Resources, &s.ComplianceReports.KeepPerNode, &s.ComplianceReports.MaxAgeDays,
		&s.UpdatedAt, &s.UpdatedBy,
		&pruneAt, &p.ConvergeRunsDeleted, &p.ComplianceReportsDeleted, &p.RawMessagesCleared,
		&p.ResourcesTrimmed, &p.Error,
	); err != nil {
		return s, err
	}
	if s.UpdatedAt != nil {
		t := s.UpdatedAt.UTC()
		s.UpdatedAt = &t
	}
	if pruneAt != nil {
		p.At = pruneAt.UTC()
		s.LastPrune = &p
	}
	return s, nil
}

// Get returns org's settings, or DefaultRetention(org) if it has saved none.
func (s *RetentionStore) Get(ctx context.Context, org string) (RetentionSettings, error) {
	r, err := scanRetention(s.db.Pool.QueryRow(ctx,
		`SELECT `+retentionColumns+` FROM retention_settings WHERE org = $1`, org))
	if err != nil {
		if isNoRows(err) {
			return DefaultRetention(org), nil
		}
		return r, fmt.Errorf("store: get retention settings: %w", err)
	}
	return r, nil
}

// List returns the settings of every org that has saved some, by org.
func (s *RetentionStore) List(ctx context.Context) ([]RetentionSettings, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT `+retentionColumns+` FROM retention_settings ORDER BY org`)
	if err != nil {
		return nil, fmt.Errorf("store: list retention settings: %w", err)
	}
	defer rows.Close()
	var out []RetentionSettings
	for rows.Next() {
		r, err := scanRetention(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan retention settings: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Put saves org's settings, recording who saved them and when, and returns
// what's stored. It leaves the last pass's record alone. Callers validate
// the values first. An empty conv.Resources is saved as ResourcesAll, the
// default.
func (s *RetentionStore) Put(ctx context.Context, org string, conv ConvergeRetention, comp ComplianceRetention, updatedBy string) (RetentionSettings, error) {
	if conv.Resources == "" {
		conv.Resources = ResourcesAll
	}
	r, err := scanRetention(s.db.Pool.QueryRow(ctx, `
		INSERT INTO retention_settings (
			org, converge_keep_per_node, converge_max_age_days, converge_raw_messages, converge_resources,
			compliance_keep_per_node, compliance_max_age_days, updated_at, updated_by
		) VALUES ($1, $2, $3, $4, $8, $5, $6, now(), $7)
		ON CONFLICT (org) DO UPDATE SET
			converge_keep_per_node = EXCLUDED.converge_keep_per_node,
			converge_max_age_days = EXCLUDED.converge_max_age_days,
			converge_raw_messages = EXCLUDED.converge_raw_messages,
			converge_resources = EXCLUDED.converge_resources,
			compliance_keep_per_node = EXCLUDED.compliance_keep_per_node,
			compliance_max_age_days = EXCLUDED.compliance_max_age_days,
			updated_at = EXCLUDED.updated_at,
			updated_by = EXCLUDED.updated_by
		RETURNING `+retentionColumns,
		org, conv.KeepPerNode, conv.MaxAgeDays, conv.RawMessages,
		comp.KeepPerNode, comp.MaxAgeDays, nullableString(updatedBy), conv.Resources,
	))
	if err != nil {
		return r, fmt.Errorf("store: save retention settings: %w", err)
	}
	return r, nil
}

// RecordPrune records a pass over org as its last_prune. An org with no
// saved settings has nowhere to record it, which is not an error.
func (s *RetentionStore) RecordPrune(ctx context.Context, org string, p PruneResult) error {
	_, err := s.db.Pool.Exec(ctx, `
		UPDATE retention_settings SET
			last_prune_at = $2,
			last_prune_converge_runs_deleted = $3,
			last_prune_compliance_reports_deleted = $4,
			last_prune_raw_messages_cleared = $5,
			last_prune_error = $6,
			last_prune_resources_trimmed = $7
		 WHERE org = $1`,
		org, p.At, p.ConvergeRunsDeleted, p.ComplianceReportsDeleted, p.RawMessagesCleared, nullableString(p.Error),
		p.ResourcesTrimmed)
	if err != nil {
		return fmt.Errorf("store: record prune: %w", err)
	}
	return nil
}

// The pruning statements below each change at most limit rows, so that a
// first pass over a big table is many short statements, never one huge one.
// The pruner calls each until it changes fewer than limit. Each picks its
// rows afresh from the table, so running one twice, or on several replicas
// at once, is safe: a row already gone is simply not picked again. Two
// statements that pick the same row at the same moment make one of them
// fail with SQLSTATE 40001 (IsWriteConflict), and the caller retries it.
//
// SereneDB plans `DELETE ... WHERE id IN (subquery)` as a hash semi-join
// over the whole table's ids, not as primary-key lookups, so every
// statement reads the table's id column once. Its column store makes that
// cheap (about 30 ms for 1,000 rows out of 1M in a local spike).

// DeleteRunsBeyondKeep deletes up to limit of org's converge runs that
// aren't among their node's keep newest (by start time), and returns how
// many it deleted.
func (s *RetentionStore) DeleteRunsBeyondKeep(ctx context.Context, org string, keep, limit int) (int64, error) {
	return s.exec(ctx, "delete converge runs beyond keep_per_node", `
		DELETE FROM converge_runs WHERE run_id IN (
			SELECT run_id FROM (
				SELECT run_id,
				       row_number() OVER (PARTITION BY node_name ORDER BY start_time DESC, run_id DESC) AS rn
				  FROM converge_runs
				 WHERE org = $1
			) ranked
			 WHERE rn > $2
			 LIMIT $3)`, org, keep, limit)
}

// DeleteRunsOlderThan deletes up to limit of org's converge runs that
// started before cutoff, and returns how many it deleted.
func (s *RetentionStore) DeleteRunsOlderThan(ctx context.Context, org string, cutoff time.Time, limit int) (int64, error) {
	return s.exec(ctx, "delete converge runs older than max_age_days", `
		DELETE FROM converge_runs WHERE run_id IN (
			SELECT run_id FROM converge_runs WHERE org = $1 AND start_time < $2 LIMIT $3)`,
		org, cutoff, limit)
}

// ClearRawMessages sets raw_message to NULL on up to limit of org's
// converge runs that still have one, and returns how many it cleared. With
// keepLatest, each node's newest run (by start time) keeps its own.
func (s *RetentionStore) ClearRawMessages(ctx context.Context, org string, keepLatest bool, limit int) (int64, error) {
	if !keepLatest {
		return s.exec(ctx, "clear raw messages", `
			UPDATE converge_runs SET raw_message = NULL WHERE run_id IN (
				SELECT run_id FROM converge_runs WHERE org = $1 AND raw_message IS NOT NULL LIMIT $2)`,
			org, limit)
	}
	return s.exec(ctx, "clear raw messages but the latest", `
		UPDATE converge_runs SET raw_message = NULL WHERE run_id IN (
			SELECT run_id FROM (
				SELECT run_id, raw_message IS NOT NULL AS has_raw,
				       row_number() OVER (PARTITION BY node_name ORDER BY start_time DESC, run_id DESC) AS rn
				  FROM converge_runs
				 WHERE org = $1
			) ranked
			 WHERE rn > 1 AND has_raw
			 LIMIT $2)`, org, limit)
}

// TrimRunResources cuts the resources of up to limit of org's converge runs
// still marked resources_kept 'all' to the changed ones (ResourceChanged),
// marks them 'changed', and returns how many it trimmed. Each resource is
// kept as stored, in its order. A run with no resources (one only started)
// isn't touched; one whose resources aren't a JSON array is only marked.
// The run's counts and raw message stay as they are. The marker makes it
// idempotent: a trimmed run is never picked again, so the pruner calls it
// until it trims fewer than limit, like the statements above.
//
// A real node's resources are 0.3 to 1.1 MB a run, and SereneDB reads and
// rewrites every one picked inside this one statement, so limit should be
// tens, not the 1,000 the deletes take: 25 runs of 1.2 MB took about 200
// ms in a local spike.
//
// SereneDB evaluates the correlated subquery even for a row the CASE would
// skip, and json_array_elements fails on a scalar or an object, so the
// subquery is handed an empty array for those.
func (s *RetentionStore) TrimRunResources(ctx context.Context, org string, limit int) (int64, error) {
	return s.exec(ctx, "trim converge run resources", `
		UPDATE converge_runs c SET
			resources = CASE WHEN json_typeof(c.resources) = 'array' THEN COALESCE((
				SELECT json_agg(e.value ORDER BY e.n)
				  FROM json_array_elements(CASE WHEN json_typeof(c.resources) = 'array' THEN c.resources ELSE '[]'::json END)
				       WITH ORDINALITY AS e(value, n)
				 WHERE e.value ->> 'status' IN ('updated', 'failed')), '[]'::json)
			ELSE c.resources END,
			resources_kept = 'changed'
		 WHERE c.resources_kept = 'all' AND c.run_id IN (
			SELECT run_id FROM converge_runs
			 WHERE org = $1 AND resources_kept = 'all' AND resources IS NOT NULL
			 LIMIT $2)`, org, limit)
}

// DeleteReportsBeyondKeep deletes up to limit of org's compliance reports
// that aren't among their node's keep newest (by end time, or start time
// when a report has none), and returns how many it deleted.
func (s *RetentionStore) DeleteReportsBeyondKeep(ctx context.Context, org string, keep, limit int) (int64, error) {
	return s.exec(ctx, "delete compliance reports beyond keep_per_node", `
		DELETE FROM compliance_reports WHERE report_id IN (
			SELECT report_id FROM (
				SELECT report_id,
				       row_number() OVER (PARTITION BY node_name
				                          ORDER BY COALESCE(end_time, start_time) DESC, report_id DESC) AS rn
				  FROM compliance_reports
				 WHERE org = $1
			) ranked
			 WHERE rn > $2
			 LIMIT $3)`, org, keep, limit)
}

// DeleteReportsOlderThan deletes up to limit of org's compliance reports
// whose end time (or start time, when a report has none) is before cutoff,
// and returns how many it deleted.
func (s *RetentionStore) DeleteReportsOlderThan(ctx context.Context, org string, cutoff time.Time, limit int) (int64, error) {
	return s.exec(ctx, "delete compliance reports older than max_age_days", `
		DELETE FROM compliance_reports WHERE report_id IN (
			SELECT report_id FROM compliance_reports
			 WHERE org = $1 AND COALESCE(end_time, start_time) < $2
			 LIMIT $3)`, org, cutoff, limit)
}

func (s *RetentionStore) exec(ctx context.Context, what, sql string, args ...any) (int64, error) {
	tag, err := s.db.Pool.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("store: %s: %w", what, err)
	}
	return tag.RowsAffected(), nil
}

// IsWriteConflict reports whether err is SereneDB refusing a write because
// a concurrent statement changed the same row first, SQLSTATE 40001
// ("Conflict on tuple deletion!", "Conflict on update!"). Retrying the
// statement is safe.
func IsWriteConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40001"
}
