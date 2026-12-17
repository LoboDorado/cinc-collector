package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// ConvergeRun is one chef-client run, built from a Chef Automate
// data-collector run_start/run_converge message pair.
type ConvergeRun struct {
	RunID                string
	Org                  string
	NodeName             string
	Status               string
	StartTime            time.Time
	EndTime              *time.Time
	TotalResourceCount   *int
	UpdatedResourceCount *int
	RunList              json.RawMessage
	Resources            json.RawMessage // nil in ListByNode's results
	// ResourcesKept says what Resources holds: ResourcesAll, as the run
	// reported them, or ResourcesChanged, only the updated and failed ones
	// (the org's resources retention setting). Upsert stores an empty one
	// as ResourcesAll. A run that has only started has no Resources yet,
	// and reads ResourcesAll.
	ResourcesKept string
	Error         json.RawMessage
	// RawMessage is the latest data-collector message for the run, as
	// received. It's nil in ListByNode's results, when the org's retention
	// settings dropped it, and on ingest when they say to store none.
	RawMessage json.RawMessage
}

// RunStore manages the converge_runs table.
type RunStore struct {
	db *DB
}

// NewRunStore returns a RunStore backed by db.
func NewRunStore(db *DB) *RunStore { return &RunStore{db: db} }

// Upsert records a converge run. run_start and run_converge messages share
// the same run_id, so later messages for the same run overwrite earlier
// ones rather than producing duplicate rows.
//
// Only within one org: a run_id already stored under another org is left
// alone and answered with ErrOtherOrg, so no key can overwrite another
// org's run by sending its id. (The DO UPDATE's WHERE skips the row, and
// RETURNING then gives none.)
func (s *RunStore) Upsert(ctx context.Context, r ConvergeRun) error {
	if r.ResourcesKept == "" {
		r.ResourcesKept = ResourcesAll
	}
	var stored string
	err := s.db.Pool.QueryRow(ctx, `
		INSERT INTO converge_runs (
			run_id, org, node_name, status, start_time, end_time,
			total_resource_count, updated_resource_count,
			run_list, resources, error, raw_message, resources_kept
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (run_id) DO UPDATE SET
			status = EXCLUDED.status,
			end_time = EXCLUDED.end_time,
			total_resource_count = EXCLUDED.total_resource_count,
			updated_resource_count = EXCLUDED.updated_resource_count,
			run_list = EXCLUDED.run_list,
			resources = EXCLUDED.resources,
			error = EXCLUDED.error,
			raw_message = EXCLUDED.raw_message,
			resources_kept = EXCLUDED.resources_kept
		WHERE converge_runs.org = EXCLUDED.org
		RETURNING run_id
	`,
		r.RunID, r.Org, r.NodeName, r.Status, r.StartTime, r.EndTime,
		r.TotalResourceCount, r.UpdatedResourceCount,
		r.RunList, r.Resources, r.Error, nullableJSON(r.RawMessage), r.ResourcesKept,
	).Scan(&stored)
	if isNoRows(err) {
		return ErrOtherOrg
	}
	if err != nil {
		return fmt.Errorf("store: upsert converge run: %w", err)
	}
	return nil
}

// Get returns the run identified by runID, or ErrNotFound.
func (s *RunStore) Get(ctx context.Context, runID string) (*ConvergeRun, error) {
	var r ConvergeRun
	err := s.db.Pool.QueryRow(ctx, `
		SELECT run_id, org, node_name, status, start_time, end_time,
		       total_resource_count, updated_resource_count,
		       run_list, resources, resources_kept, error, raw_message
		  FROM converge_runs
		 WHERE run_id = $1
	`, runID).Scan(
		&r.RunID, &r.Org, &r.NodeName, &r.Status, &r.StartTime, &r.EndTime,
		&r.TotalResourceCount, &r.UpdatedResourceCount,
		&r.RunList, &r.Resources, &r.ResourcesKept, &r.Error, &r.RawMessage,
	)
	if err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get converge run: %w", err)
	}
	return &r, nil
}

// ListByNode returns runs for org/node, most recent first, up to limit
// (50 if limit is 0 or less). It leaves out each run's Resources and
// RawMessage, which can be a megabyte a run; Get returns them. Each run's
// ResourcesKept is there, saying what Get's Resources would hold.
func (s *RunStore) ListByNode(ctx context.Context, org, node string, limit int) ([]ConvergeRun, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Pool.Query(ctx, `
		SELECT run_id, org, node_name, status, start_time, end_time,
		       total_resource_count, updated_resource_count,
		       run_list, resources_kept, error
		  FROM converge_runs
		 WHERE org = $1 AND node_name = $2
		 ORDER BY start_time DESC
		 LIMIT $3
	`, org, node, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list converge runs: %w", err)
	}
	defer rows.Close()

	var out []ConvergeRun
	for rows.Next() {
		var r ConvergeRun
		if err := rows.Scan(
			&r.RunID, &r.Org, &r.NodeName, &r.Status, &r.StartTime, &r.EndTime,
			&r.TotalResourceCount, &r.UpdatedResourceCount,
			&r.RunList, &r.ResourcesKept, &r.Error,
		); err != nil {
			return nil, fmt.Errorf("store: scan converge run: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// nullableJSON returns nil for an empty value, so it's stored as SQL NULL
// rather than as JSON.
func nullableJSON(v json.RawMessage) any {
	if len(v) == 0 {
		return nil
	}
	return v
}
