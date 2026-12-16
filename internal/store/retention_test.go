package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestRetentionSettingsLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	settings := NewRetentionStore(db)
	org := uniqueName(t, "org")

	// An org that has saved nothing gets the defaults: keep everything.
	got, err := settings.Get(ctx, org)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if want := DefaultRetention(org); !retentionEqual(got, want) || got.UpdatedAt != nil || got.LastPrune != nil {
		t.Errorf("Get of an org with nothing saved = %+v, want %+v", got, want)
	}

	// Recording a prune for an org with nothing saved is a no-op, not an error.
	if err := settings.RecordPrune(ctx, org, PruneResult{At: time.Now()}); err != nil {
		t.Errorf("RecordPrune with nothing saved: %v", err)
	}

	conv := ConvergeRetention{KeepPerNode: 5, MaxAgeDays: 30, RawMessages: RawMessagesLatest}
	comp := ComplianceRetention{KeepPerNode: 1, MaxAgeDays: 0}
	saved, err := settings.Put(ctx, org, conv, comp, "admin-key")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if saved.Org != org || saved.ConvergeRuns != conv || saved.ComplianceReports != comp || saved.UpdatedBy != "admin-key" || saved.UpdatedAt == nil || saved.LastPrune != nil {
		t.Errorf("Put returned %+v", saved)
	}
	if saved.UpdatedAt.Location() != time.UTC {
		t.Errorf("UpdatedAt = %v, want UTC", saved.UpdatedAt)
	}

	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if err := settings.RecordPrune(ctx, org, PruneResult{At: at, ConvergeRunsDeleted: 7, ComplianceReportsDeleted: 2, RawMessagesCleared: 40, Error: "boom"}); err != nil {
		t.Fatalf("RecordPrune: %v", err)
	}
	got, err = settings.Get(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if p := got.LastPrune; p == nil || !p.At.Equal(at) || p.ConvergeRunsDeleted != 7 || p.ComplianceReportsDeleted != 2 || p.RawMessagesCleared != 40 || p.Error != "boom" {
		t.Errorf("LastPrune after RecordPrune = %+v", got.LastPrune)
	}

	// Saving again changes the settings but keeps the last prune.
	conv2 := ConvergeRetention{RawMessages: RawMessagesNone}
	saved, err = settings.Put(ctx, org, conv2, ComplianceRetention{MaxAgeDays: 90}, "other-key")
	if err != nil {
		t.Fatalf("second Put: %v", err)
	}
	if saved.ConvergeRuns != conv2 || saved.ComplianceReports.MaxAgeDays != 90 || saved.UpdatedBy != "other-key" || saved.LastPrune == nil || saved.LastPrune.Error != "boom" {
		t.Errorf("second Put returned %+v (last prune %+v)", saved, saved.LastPrune)
	}

	list, err := settings.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if i := slices.IndexFunc(list, func(s RetentionSettings) bool { return s.Org == org }); i < 0 || list[i].ConvergeRuns != conv2 {
		t.Errorf("List doesn't hold the org's settings: %+v", list)
	}
}

func retentionEqual(a, b RetentionSettings) bool {
	return a.Org == b.Org && a.ConvergeRuns == b.ConvergeRuns && a.ComplianceReports == b.ComplianceReports && a.UpdatedBy == b.UpdatedBy
}

// seedRuns stores count runs for org/node, one an hour back from base, the
// newest first, each with resources and a raw message. It returns their ids,
// newest first.
func seedRuns(t *testing.T, runs *RunStore, org, node string, base time.Time, count int) []string {
	t.Helper()
	var ids []string
	for i := range count {
		id := uuid.NewString()
		ids = append(ids, id)
		end := base.Add(-time.Duration(i)*time.Hour + time.Minute)
		total := 3
		if err := runs.Upsert(context.Background(), ConvergeRun{
			RunID: id, Org: org, NodeName: node, Status: "success",
			StartTime: base.Add(-time.Duration(i) * time.Hour), EndTime: &end,
			TotalResourceCount: &total, UpdatedResourceCount: &total,
			RunList: json.RawMessage(`["recipe[a]"]`), Resources: json.RawMessage(`[{"type":"file"}]`),
			RawMessage: json.RawMessage(`{"message_type":"run_converge"}`),
		}); err != nil {
			t.Fatalf("seed run: %v", err)
		}
	}
	return ids
}

func runIDs(t *testing.T, runs *RunStore, org, node string) []string {
	t.Helper()
	list, err := runs.ListByNode(context.Background(), org, node, 200)
	if err != nil {
		t.Fatalf("ListByNode: %v", err)
	}
	var ids []string
	for _, r := range list {
		ids = append(ids, r.RunID)
	}
	return ids
}

func rawMessageIDs(t *testing.T, db *DB, org string) []string {
	t.Helper()
	rows, err := db.Pool.Query(context.Background(),
		`SELECT run_id FROM converge_runs WHERE org = $1 AND raw_message IS NOT NULL ORDER BY start_time DESC`, org)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// drain calls a pruning statement until it changes fewer than limit rows,
// as the pruner does, and returns the total and how many calls it took.
func drain(t *testing.T, limit int, fn func(limit int) (int64, error)) (total int64, calls int) {
	t.Helper()
	for {
		n, err := fn(limit)
		calls++
		if err != nil {
			t.Fatal(err)
		}
		total += n
		if n < int64(limit) {
			return total, calls
		}
	}
}

func TestRunListLeavesOutResourcesAndRawMessage(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	runs := NewRunStore(db)
	org := uniqueName(t, "org")
	ids := seedRuns(t, runs, org, "n1", time.Now(), 2)

	list, err := runs.ListByNode(ctx, org, "n1", 0)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListByNode = %d runs, %v; want 2", len(list), err)
	}
	r := list[0]
	if r.RunID != ids[0] || r.Status != "success" || r.EndTime == nil || r.TotalResourceCount == nil || string(r.RunList) != `["recipe[a]"]` {
		t.Errorf("listed run lost its summary: %+v", r)
	}
	if r.Resources != nil || r.RawMessage != nil {
		t.Errorf("listed run has Resources %s and RawMessage %s, want both nil", r.Resources, r.RawMessage)
	}

	full, err := runs.Get(ctx, ids[0])
	if err != nil || full.Resources == nil || full.RawMessage == nil {
		t.Errorf("Get = %+v, %v; want Resources and RawMessage", full, err)
	}

	// A run stored with no raw message comes back with a nil one, not
	// JSON null.
	id := uuid.NewString()
	if err := runs.Upsert(ctx, ConvergeRun{RunID: id, Org: org, NodeName: "n2", Status: "started", StartTime: time.Now()}); err != nil {
		t.Fatalf("Upsert with no raw message: %v", err)
	}
	got, err := runs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.RawMessage != nil {
		t.Errorf("RawMessage = %q, want nil", got.RawMessage)
	}
	if b, _ := json.Marshal(got); !json.Valid(b) || !strings.Contains(string(b), `"RawMessage":null`) {
		t.Errorf("run JSON = %s, want RawMessage null", b)
	}
}

func TestPruneConvergeRuns(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	runs := NewRunStore(db)
	settings := NewRetentionStore(db)
	org := uniqueName(t, "org")
	other := uniqueName(t, "other")
	now := time.Now()

	a := seedRuns(t, runs, org, "a", now, 7)
	b := seedRuns(t, runs, org, "b", now.Add(-30*time.Minute), 3)
	untouched := seedRuns(t, runs, other, "a", now, 7)

	// Keep 4 per node, 2 rows per statement: node a loses its 3 oldest.
	total, calls := drain(t, 2, func(limit int) (int64, error) { return settings.DeleteRunsBeyondKeep(ctx, org, 4, limit) })
	if total != 3 || calls != 2 {
		t.Errorf("DeleteRunsBeyondKeep deleted %d in %d calls, want 3 in 2", total, calls)
	}
	if got := runIDs(t, runs, org, "a"); !slices.Equal(got, a[:4]) {
		t.Errorf("node a kept %v, want its 4 newest %v", got, a[:4])
	}
	if got := runIDs(t, runs, org, "b"); !slices.Equal(got, b) {
		t.Errorf("node b kept %v, want all 3", got)
	}

	// Older than 140 minutes: a's run from 3h ago and b's from 2.5h ago.
	total, _ = drain(t, 1000, func(limit int) (int64, error) {
		return settings.DeleteRunsOlderThan(ctx, org, now.Add(-140*time.Minute), limit)
	})
	if total != 2 {
		t.Errorf("DeleteRunsOlderThan deleted %d, want 2", total)
	}
	if got := runIDs(t, runs, org, "a"); !slices.Equal(got, a[:3]) {
		t.Errorf("node a kept %v, want %v", got, a[:3])
	}
	if got := runIDs(t, runs, org, "b"); !slices.Equal(got, b[:2]) {
		t.Errorf("node b kept %v, want %v", got, b[:2])
	}

	// raw_messages latest: only each node's newest run keeps its own.
	total, calls = drain(t, 2, func(limit int) (int64, error) { return settings.ClearRawMessages(ctx, org, true, limit) })
	if total != 3 || calls != 2 {
		t.Errorf("ClearRawMessages(latest) cleared %d in %d calls, want 3 in 2", total, calls)
	}
	if got := rawMessageIDs(t, db, org); !slices.Equal(got, []string{a[0], b[0]}) {
		t.Errorf("runs with a raw message: %v, want the two newest %v", got, []string{a[0], b[0]})
	}
	if total, _ := drain(t, 2, func(limit int) (int64, error) { return settings.ClearRawMessages(ctx, org, true, limit) }); total != 0 {
		t.Errorf("a second ClearRawMessages(latest) cleared %d, want 0", total)
	}
	// The run itself and its resources stay.
	if r, err := runs.Get(ctx, a[1]); err != nil || r.RawMessage != nil || r.Resources == nil {
		t.Errorf("run with its raw message cleared = %+v, %v", r, err)
	}

	// raw_messages none clears the rest.
	if total, _ := drain(t, 1000, func(limit int) (int64, error) { return settings.ClearRawMessages(ctx, org, false, limit) }); total != 2 {
		t.Errorf("ClearRawMessages(none) cleared %d, want 2", total)
	}
	if got := rawMessageIDs(t, db, org); len(got) != 0 {
		t.Errorf("runs still holding a raw message: %v", got)
	}

	// Nothing in another org was touched.
	if got := runIDs(t, runs, other, "a"); !slices.Equal(got, untouched) {
		t.Errorf("the other org's runs = %v, want all 7", got)
	}
	if got := rawMessageIDs(t, db, other); len(got) != 7 {
		t.Errorf("the other org has %d raw messages, want 7", len(got))
	}
}

func TestPruneComplianceReports(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	reports := NewReportStore(db)
	settings := NewRetentionStore(db)
	org := uniqueName(t, "org")
	now := time.Now()

	// Node a: five reports an hour apart, newest first, except that the
	// second has no end time, so its start time ranks it: it started a
	// minute after the first ended, making it the newest.
	var ids []string
	add := func(node string, start time.Time, end *time.Time) string {
		id := uuid.NewString()
		if err := reports.Create(ctx, ComplianceReport{
			ReportID: id, Org: org, NodeName: node, Status: "passed",
			Profiles: json.RawMessage(`[]`), RawReport: json.RawMessage(`{}`),
			StartTime: start, EndTime: end,
		}, ""); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for i := range 5 {
		start := now.Add(-time.Duration(i) * time.Hour)
		end := start.Add(time.Minute)
		if i == 1 {
			ids = append(ids, add("a", now.Add(2*time.Minute), nil))
			continue
		}
		ids = append(ids, add("a", start, &end))
	}
	// newest first by COALESCE(end_time, start_time): ids[1], ids[0], ids[2], ids[3], ids[4]
	want := []string{ids[1], ids[0], ids[2], ids[3], ids[4]}
	single := add("b", now.Add(-10*24*time.Hour), nil)

	reportIDs := func(node string) []string {
		rows, err := db.Pool.Query(ctx, `SELECT report_id FROM compliance_reports WHERE org = $1 AND node_name = $2
			ORDER BY COALESCE(end_time, start_time) DESC`, org, node)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			out = append(out, id)
		}
		return out
	}

	total, calls := drain(t, 1, func(limit int) (int64, error) { return settings.DeleteReportsBeyondKeep(ctx, org, 2, limit) })
	if total != 3 || calls != 4 {
		t.Errorf("DeleteReportsBeyondKeep deleted %d in %d calls, want 3 in 4", total, calls)
	}
	if got := reportIDs("a"); !slices.Equal(got, want[:2]) {
		t.Errorf("node a kept %v, want %v", got, want[:2])
	}
	if got := reportIDs("b"); !slices.Equal(got, []string{single}) {
		t.Errorf("node b kept %v, want its one report", got)
	}

	// Older than a week: b's report, judged by its start time.
	if total, _ := drain(t, 1000, func(limit int) (int64, error) {
		return settings.DeleteReportsOlderThan(ctx, org, now.Add(-7*24*time.Hour), limit)
	}); total != 1 {
		t.Errorf("DeleteReportsOlderThan deleted %d, want 1", total)
	}
	if got := reportIDs("b"); len(got) != 0 {
		t.Errorf("node b kept %v, want none", got)
	}
	if got := reportIDs("a"); len(got) != 2 {
		t.Errorf("node a kept %v, want 2", got)
	}
}

func TestIsWriteConflict(t *testing.T) {
	if !IsWriteConflict(&pgconn.PgError{Code: "40001", Message: "Conflict on tuple deletion!"}) {
		t.Error("SQLSTATE 40001 must count as a write conflict")
	}
	if IsWriteConflict(&pgconn.PgError{Code: "23505"}) || IsWriteConflict(errors.New("40001")) || IsWriteConflict(nil) {
		t.Error("only SQLSTATE 40001 counts as a write conflict")
	}
}
