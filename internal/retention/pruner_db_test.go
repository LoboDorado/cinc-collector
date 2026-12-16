package retention

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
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

// mixedResources returns a run's resources, one of each status, the two
// changed ones named "u<i>" and "f<i>".
func mixedResources(i int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`[{"type":"file","name":"s%[1]d","status":"skipped"},`+
		`{"type":"file","name":"u%[1]d","status":"updated"},{"type":"file","name":"d%[1]d","status":"up-to-date"},`+
		`{"type":"file","name":"f%[1]d","status":"failed"},{"type":"file","name":"x%[1]d","status":"unprocessed"}]`, i))
}

// resourceNames returns the names of a stored run's resources, in order,
// and what the run says it kept.
func resourceNames(t *testing.T, runs *store.RunStore, id string) ([]string, string) {
	t.Helper()
	r, err := runs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var list []struct{ Name string }
	if err := json.Unmarshal(r.Resources, &list); err != nil {
		t.Fatalf("resources %s: %v", r.Resources, err)
	}
	var names []string
	for _, x := range list {
		names = append(names, x.Name)
	}
	return names, r.ResourcesKept
}

// A pass under resources "changed" trims every run stored with all its
// resources, in TrimBatchSize batches, keeping counts and raw messages, and
// records the count. A second pass trims nothing.
func TestPruneOrgTrimsResourcesAgainstSereneDB(t *testing.T) {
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
	org := "org-" + t.Name() + "-" + time.Now().Format("150405.000000000")
	now := time.Now()

	var ids []string
	total, updated := 5, 1
	for i := range 7 {
		id := uuid.NewString()
		ids = append(ids, id)
		if err := runs.Upsert(ctx, store.ConvergeRun{
			RunID: id, Org: org, NodeName: "n", Status: "success", StartTime: now.Add(-time.Duration(i) * time.Hour),
			TotalResourceCount: &total, UpdatedResourceCount: &updated, Resources: mixedResources(i),
			RawMessage: json.RawMessage(`{"resources":"all five"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	started := uuid.NewString() // a run still going: no resources yet
	if err := runs.Upsert(ctx, store.ConvergeRun{RunID: started, Org: org, NodeName: "n", Status: "started", StartTime: now}); err != nil {
		t.Fatal(err)
	}

	saved, err := settings.Put(ctx, org, store.ConvergeRetention{RawMessages: store.RawMessagesAll, Resources: store.ResourcesChanged}, store.ComplianceRetention{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	p := NewPruner(settings, PrunerOptions{TrimBatchSize: 3, Logger: quietLogger(&logs)})
	if res := p.PruneOrg(ctx, saved); res.ResourcesTrimmed != 7 || res.Error != "" {
		t.Fatalf("PruneOrg = %+v, want 7 runs trimmed\n%s", res, logs.String())
	}
	for i, id := range ids {
		names, kept := resourceNames(t, runs, id)
		if want := []string{fmt.Sprintf("u%d", i), fmt.Sprintf("f%d", i)}; !slices.Equal(names, want) || kept != store.ResourcesChanged {
			t.Errorf("run %d kept %v (%s), want %v (changed)", i, names, kept, want)
		}
		r, _ := runs.Get(ctx, id)
		if *r.TotalResourceCount != 5 || *r.UpdatedResourceCount != 1 || string(r.RawMessage) != `{"resources":"all five"}` {
			t.Errorf("run %d's counts or raw message changed: %d/%d %s", i, *r.TotalResourceCount, *r.UpdatedResourceCount, r.RawMessage)
		}
	}
	if r, err := runs.Get(ctx, started); err != nil || r.Resources != nil || r.ResourcesKept != store.ResourcesAll {
		t.Errorf("the started run = %+v, %v; want it untouched", r, err)
	}
	got, err := settings.Get(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastPrune == nil || got.LastPrune.ResourcesTrimmed != 7 {
		t.Errorf("last_prune = %+v, want resources_trimmed 7", got.LastPrune)
	}

	// Idempotent: the marker keeps a trimmed run from being picked again.
	if res := p.PruneOrg(ctx, saved); res.ResourcesTrimmed != 0 || res.Error != "" {
		t.Errorf("second pass = %+v, want nothing trimmed", res)
	}
	if got, _ := settings.Get(ctx, org); got.LastPrune == nil || got.LastPrune.ResourcesTrimmed != 0 {
		t.Errorf("last_prune after the second pass = %+v, want resources_trimmed 0", got.LastPrune)
	}
}

// Several replicas trim at once while ingest keeps storing new runs with
// all their resources. Between them the replicas trim each run exactly
// once, retrying their write conflicts, and ingest is never refused.
func TestConcurrentTrimmingAgainstSereneDB(t *testing.T) {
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
	runs := store.NewRunStore(db)
	org := "org-" + t.Name() + "-" + time.Now().Format("150405.000000000")

	const seeded = 600
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO converge_runs (run_id, org, node_name, status, start_time, resources, raw_message)
		SELECT gen_random_uuid(), $1, 'node-' || (g % 50), 'success', now() - (g || ' minutes')::interval, $2::json, '{"x":1}'
		  FROM generate_series(1, $3::int) g`, org, string(mixedResources(0)), seeded); err != nil {
		t.Fatal(err)
	}
	saved, err := settings.Put(ctx, org, store.ConvergeRetention{RawMessages: store.RawMessagesAll, Resources: store.ResourcesChanged}, store.ComplianceRetention{}, "test")
	if err != nil {
		t.Fatal(err)
	}

	// Ingest, meanwhile: runs stored as a replica with a stale cache would,
	// marked all.
	stop := make(chan struct{})
	ingested := make(chan int)
	ingestErr := make(chan error, 1)
	go func() {
		n := 0
		defer func() { ingested <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := runs.Upsert(ctx, store.ConvergeRun{RunID: uuid.NewString(), Org: org, NodeName: "new", Status: "success",
				StartTime: time.Now(), Resources: mixedResources(n), RawMessage: json.RawMessage(`{}`)}); err != nil {
				ingestErr <- err
				return
			}
			n++
		}
	}()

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
			p := NewPruner(settings, PrunerOptions{TrimBatchSize: 10, Logger: logger, ConflictRetries: 20, ConflictBackoff: 5 * time.Millisecond})
			results <- outcome{p.PruneOrg(ctx, saved), logs.String()}
		}()
	}
	var trimmed int64
	conflicts := 0
	for range replicas {
		o := <-results
		conflicts += strings.Count(o.logs, "write conflict")
		if o.res.Error != "" {
			t.Errorf("a replica's pass failed: %s", o.res.Error)
		}
		trimmed += o.res.ResourcesTrimmed
	}
	close(stop)
	n := <-ingested
	select {
	case err := <-ingestErr:
		t.Errorf("ingest failed while trimming: %v", err)
	default:
	}
	t.Logf("the replicas retried %d statements after a write conflict; %d runs ingested meanwhile", conflicts, n)

	// A last pass picks up whatever ingest stored after the replicas finished.
	last := NewPruner(settings, PrunerOptions{TrimBatchSize: 10, Logger: quietLogger(&bytes.Buffer{})}).PruneOrg(ctx, saved)
	if last.Error != "" {
		t.Fatalf("last pass: %s", last.Error)
	}
	trimmed += last.ResourcesTrimmed
	var count, all int64
	if err := db.Pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE resources_kept = 'all') FROM converge_runs WHERE org = $1`, org).Scan(&count, &all); err != nil {
		t.Fatal(err)
	}
	if count != int64(seeded+n) || all != 0 || trimmed != count {
		t.Errorf("%d runs, %d still all; trimmed %d in all; want %d, 0 and %d", count, all, trimmed, seeded+n, seeded+n)
	}
	var wrong int64
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM converge_runs WHERE org = $1 AND json_array_length(resources) <> 2`, org).Scan(&wrong); err != nil {
		t.Fatal(err)
	}
	if wrong != 0 {
		t.Errorf("%d runs don't hold exactly their 2 changed resources", wrong)
	}
}
