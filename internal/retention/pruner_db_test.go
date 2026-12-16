package retention

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cinc-project/cinc-collector/internal/store"
)

// TestPruneOrgAgainstSereneDB runs a whole pass over a real SereneDB. It
// skips without CINC_COLLECTOR_TEST_DB_DSN, like the store's tests.
func TestPruneOrgAgainstSereneDB(t *testing.T) {
	dsn := os.Getenv("CINC_COLLECTOR_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("CINC_COLLECTOR_TEST_DB_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn, 5)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := store.Migrate(dsn); err != nil {
		t.Fatal(err)
	}
	settings := store.NewRetentionStore(db)
	runs := store.NewRunStore(db)
	reports := store.NewReportStore(db)
	org := "org-" + t.Name() + "-" + time.Now().Format("150405.000000000")
	now := time.Now()

	for _, node := range []string{"a", "b"} {
		for i := range 5 {
			start := now.Add(-time.Duration(i) * 24 * time.Hour)
			if err := runs.Upsert(ctx, store.ConvergeRun{
				RunID: uuid.NewString(), Org: org, NodeName: node, Status: "success", StartTime: start,
				RawMessage: json.RawMessage(`{"message_type":"run_converge"}`),
			}); err != nil {
				t.Fatal(err)
			}
			if err := reports.Create(ctx, store.ComplianceReport{
				ReportID: uuid.NewString(), Org: org, NodeName: node, Status: "passed",
				Profiles: json.RawMessage(`[]`), RawReport: json.RawMessage(`{}`), StartTime: start, EndTime: &start,
			}, ""); err != nil {
				t.Fatal(err)
			}
		}
	}

	saved, err := settings.Put(ctx, org,
		store.ConvergeRetention{KeepPerNode: 3, MaxAgeDays: 0, RawMessages: store.RawMessagesLatest},
		store.ComplianceRetention{KeepPerNode: 0, MaxAgeDays: 2}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	p := NewPruner(settings, PrunerOptions{BatchSize: 2, Logger: quietLogger(&logs)})
	res := p.PruneOrg(ctx, saved)
	// Runs: 2 deleted per node (keep 3). Raw messages: 2 cleared per node
	// (the 3 runs kept, but the newest). Reports: 3 per node, those from 2,
	// 3 and 4 days before the seeding, which are all more than 2 days old
	// by the time the pass starts.
	if res.ConvergeRunsDeleted != 4 || res.RawMessagesCleared != 4 || res.ComplianceReportsDeleted != 6 || res.Error != "" {
		t.Errorf("PruneOrg = %+v, want 4 runs deleted, 4 raw messages cleared, 6 reports deleted\n%s", res, logs.String())
	}
	got, err := settings.Get(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastPrune == nil || got.LastPrune.ConvergeRunsDeleted != 4 || got.LastPrune.At.IsZero() {
		t.Errorf("last_prune = %+v, want the pass recorded", got.LastPrune)
	}

	// A second pass finds nothing left to do.
	if res := p.PruneOrg(ctx, saved); res.ConvergeRunsDeleted+res.RawMessagesCleared+res.ComplianceReportsDeleted != 0 {
		t.Errorf("second pass = %+v, want nothing done", res)
	}
}

// Several replicas prune at once. Their statements collide on rows (SereneDB
// answers SQLSTATE 40001), which they retry, so between them they do the
// work exactly once and none fails.
func TestConcurrentPrunersAgainstSereneDB(t *testing.T) {
	dsn := os.Getenv("CINC_COLLECTOR_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("CINC_COLLECTOR_TEST_DB_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := store.Migrate(dsn); err != nil {
		t.Fatal(err)
	}
	settings := store.NewRetentionStore(db)
	org := "org-" + t.Name() + "-" + time.Now().Format("150405.000000000")

	// 200 nodes with 60 runs each, all with a raw message.
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO converge_runs (run_id, org, node_name, status, start_time, raw_message)
		SELECT gen_random_uuid(), $1, 'node-' || (g % 200), 'success', now() - (g || ' minutes')::interval, '{"x":1}'
		  FROM generate_series(1, 12000) g`, org); err != nil {
		t.Fatal(err)
	}
	saved, err := settings.Put(ctx, org, store.ConvergeRetention{KeepPerNode: 10, RawMessages: store.RawMessagesLatest}, store.ComplianceRetention{}, "test")
	if err != nil {
		t.Fatal(err)
	}

	const replicas = 3
	type outcome struct {
		res  store.PruneResult
		logs string
	}
	results := make(chan outcome, replicas)
	for range replicas {
		go func() {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			p := NewPruner(settings, PrunerOptions{BatchSize: 500, Logger: logger, ConflictRetries: 20, ConflictBackoff: 5 * time.Millisecond})
			res := p.PruneOrg(ctx, saved)
			results <- outcome{res, logs.String()}
		}()
	}
	var deleted, cleared int64
	conflicts := 0
	for range replicas {
		o := <-results
		r := o.res
		conflicts += strings.Count(o.logs, "write conflict")
		if r.Error != "" {
			t.Errorf("a replica's pass failed: %s", r.Error)
		}
		deleted += r.ConvergeRunsDeleted
		cleared += r.RawMessagesCleared
	}
	t.Logf("the replicas retried %d statements after a write conflict", conflicts)
	// 50 runs over the keep per node; 9 of the 10 kept lose their raw message.
	if deleted != 200*50 || cleared != 200*9 {
		t.Errorf("together the replicas deleted %d runs and cleared %d raw messages, want %d and %d", deleted, cleared, 200*50, 200*9)
	}
	var left, withRaw int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*), count(raw_message) FROM converge_runs WHERE org = $1`, org).Scan(&left, &withRaw); err != nil {
		t.Fatal(err)
	}
	if left != 200*10 || withRaw != 200 {
		t.Errorf("%d runs left, %d with a raw message; want %d and %d", left, withRaw, 200*10, 200)
	}
}
