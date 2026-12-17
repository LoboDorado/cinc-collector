package retention

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cinc-project/cinc-collector/internal/store"
)

func TestValidate(t *testing.T) {
	ok := []struct {
		conv store.ConvergeRetention
		comp store.ComplianceRetention
	}{
		{store.ConvergeRetention{RawMessages: "all", Resources: "all"}, store.ComplianceRetention{}},
		{store.ConvergeRetention{KeepPerNode: 10000, MaxAgeDays: 3650, RawMessages: "latest", Resources: "changed"}, store.ComplianceRetention{KeepPerNode: 10000, MaxAgeDays: 3650}},
		{store.ConvergeRetention{KeepPerNode: 1, RawMessages: "none", Resources: "changed"}, store.ComplianceRetention{KeepPerNode: 1}},
		{store.DefaultRetention("o").ConvergeRuns, store.ComplianceRetention{}},
	}
	for _, tc := range ok {
		if err := Validate(tc.conv, tc.comp); err != nil {
			t.Errorf("Validate(%+v, %+v) = %v, want nil", tc.conv, tc.comp, err)
		}
	}
	bad := []struct {
		conv store.ConvergeRetention
		comp store.ComplianceRetention
		want string
	}{
		{store.ConvergeRetention{KeepPerNode: -1, RawMessages: "all", Resources: "all"}, store.ComplianceRetention{}, "converge_runs.keep_per_node must be between 0 and 10000"},
		{store.ConvergeRetention{KeepPerNode: 10001, RawMessages: "all", Resources: "all"}, store.ComplianceRetention{}, "converge_runs.keep_per_node"},
		{store.ConvergeRetention{MaxAgeDays: 3651, RawMessages: "all", Resources: "all"}, store.ComplianceRetention{}, "converge_runs.max_age_days must be between 0 and 3650"},
		{store.ConvergeRetention{RawMessages: "all", Resources: "all"}, store.ComplianceRetention{KeepPerNode: -5}, "compliance_reports.keep_per_node"},
		{store.ConvergeRetention{RawMessages: "all", Resources: "all"}, store.ComplianceRetention{MaxAgeDays: 4000}, "compliance_reports.max_age_days"},
		{store.ConvergeRetention{RawMessages: "some", Resources: "all"}, store.ComplianceRetention{}, `converge_runs.raw_messages must be "all", "latest" or "none", not "some"`},
		{store.ConvergeRetention{Resources: "all"}, store.ComplianceRetention{}, "converge_runs.raw_messages"},
		{store.ConvergeRetention{RawMessages: "all", Resources: "updated"}, store.ComplianceRetention{}, `converge_runs.resources must be "all" or "changed", not "updated"`},
		{store.ConvergeRetention{RawMessages: "none"}, store.ComplianceRetention{}, `converge_runs.resources must be "all" or "changed", not ""`},
	}
	for _, tc := range bad {
		err := Validate(tc.conv, tc.comp)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Validate(%+v, %+v) = %v, want an error containing %q", tc.conv, tc.comp, err, tc.want)
		}
	}
}

// fakeLister serves settings to a Cache, counting reads. block, if set,
// holds a read until it's closed.
type fakeLister struct {
	mu    sync.Mutex
	list  []store.RetentionSettings
	err   error
	reads int
	block chan struct{}
}

func (f *fakeLister) List(ctx context.Context) ([]store.RetentionSettings, error) {
	f.mu.Lock()
	f.reads++
	block, list, err := f.block, f.list, f.err
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	return list, err
}

func (f *fakeLister) set(list []store.RetentionSettings, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list, f.err = list, err
}

func (f *fakeLister) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func settingsFor(org, raw string) store.RetentionSettings {
	s := store.DefaultRetention(org)
	s.ConvergeRuns.RawMessages = raw
	return s
}

func trimSettings(org string) store.RetentionSettings {
	s := store.DefaultRetention(org)
	s.ConvergeRuns.Resources = store.ResourcesChanged
	return s
}

func TestCacheReadsAtMostOncePerTTL(t *testing.T) {
	src := &fakeLister{list: []store.RetentionSettings{settingsFor("a", "none")}}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := NewCache(src, time.Minute, func() time.Time { return now })
	ctx := context.Background()

	if got := c.RawMessages(ctx, "a"); got != "none" {
		t.Errorf("RawMessages(a) = %q, want none", got)
	}
	if got := c.RawMessages(ctx, "b"); got != "all" {
		t.Errorf("an org with no saved settings = %q, want all", got)
	}
	for range 100 {
		c.RawMessages(ctx, "a")
	}
	if n := src.readCount(); n != 1 {
		t.Errorf("%d reads within the TTL, want 1", n)
	}

	// A change in the database shows only once the TTL has passed.
	src.set([]store.RetentionSettings{settingsFor("a", "latest"), settingsFor("b", "none")}, nil)
	now = now.Add(59 * time.Second)
	if got := c.RawMessages(ctx, "b"); got != "all" {
		t.Errorf("within the TTL, RawMessages(b) = %q, want the cached all", got)
	}
	now = now.Add(time.Second)
	if got := c.RawMessages(ctx, "b"); got != "none" {
		t.Errorf("after the TTL, RawMessages(b) = %q, want none", got)
	}
	if got := c.Get(ctx, "a").ConvergeRuns.RawMessages; got != "latest" {
		t.Errorf("after the TTL, a = %q, want latest", got)
	}
	if n := src.readCount(); n != 2 {
		t.Errorf("%d reads, want 2", n)
	}

	// A failed read keeps the last settings, and waits a TTL to try again.
	src.set(nil, errors.New("database down"))
	now = now.Add(time.Minute)
	if got := c.RawMessages(ctx, "b"); got != "none" {
		t.Errorf("after a failed read, RawMessages(b) = %q, want the last read's none", got)
	}
	c.RawMessages(ctx, "b")
	if n := src.readCount(); n != 3 {
		t.Errorf("%d reads, want 3: one failed read, then none until the TTL passes", n)
	}
}

func TestCacheBeforeFirstReadAndNil(t *testing.T) {
	src := &fakeLister{err: errors.New("database down")}
	c := NewCache(src, 0, nil)
	if got := c.RawMessages(context.Background(), "a"); got != "all" {
		t.Errorf("with no successful read, RawMessages = %q, want all", got)
	}
	if got := c.Resources(context.Background(), "a"); got != "all" {
		t.Errorf("with no successful read, Resources = %q, want all", got)
	}
	var none *Cache
	if got := none.RawMessages(context.Background(), "a"); got != "all" {
		t.Errorf("a nil Cache answers %q, want all", got)
	}
	if got := none.Converge(context.Background(), "a"); got != store.DefaultRetention("a").ConvergeRuns {
		t.Errorf("a nil Cache's Converge = %+v, want the defaults", got)
	}
	if got := none.Resources(context.Background(), "a"); got != "all" {
		t.Errorf("a nil Cache's Resources = %q, want all", got)
	}
	none.Put(settingsFor("a", "none")) // must not panic
}

// The cache carries converge_runs.resources with the other settings, from
// the table and from a Put, so ingest reads it from memory.
func TestCacheCarriesResources(t *testing.T) {
	changed := settingsFor("a", "none")
	changed.ConvergeRuns.Resources = "changed"
	src := &fakeLister{list: []store.RetentionSettings{changed, settingsFor("b", "all")}}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := NewCache(src, time.Minute, func() time.Time { return now })
	ctx := context.Background()

	if got := c.Resources(ctx, "a"); got != "changed" {
		t.Errorf("Resources(a) = %q, want changed", got)
	}
	if got := c.Converge(ctx, "a"); got.RawMessages != "none" || got.Resources != "changed" {
		t.Errorf("Converge(a) = %+v, want raw_messages none and resources changed", got)
	}
	for org, want := range map[string]string{"b": "all", "unknown": "all"} {
		if got := c.Resources(ctx, org); got != want {
			t.Errorf("Resources(%s) = %q, want %s", org, got, want)
		}
	}
	back := settingsFor("a", "none")
	c.Put(back)
	if got := c.Resources(ctx, "a"); got != "all" {
		t.Errorf("after a Put of all, Resources(a) = %q, want all", got)
	}
	if n := src.readCount(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

func TestCachePutAppliesAtOnce(t *testing.T) {
	src := &fakeLister{}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := NewCache(src, time.Minute, func() time.Time { return now })
	ctx := context.Background()
	if got := c.RawMessages(ctx, "a"); got != "all" {
		t.Fatalf("RawMessages = %q, want all", got)
	}
	c.Put(settingsFor("a", "none"))
	if got := c.RawMessages(ctx, "a"); got != "none" {
		t.Errorf("after Put, RawMessages = %q, want none", got)
	}

	// A read that started before a Put mustn't undo it when it lands.
	block := make(chan struct{})
	src.mu.Lock()
	src.block = block
	src.list = []store.RetentionSettings{settingsFor("a", "all")} // what the read saw
	src.mu.Unlock()
	now = now.Add(time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.RawMessages(ctx, "a") // starts the read, which blocks
	}()
	for src.readCount() < 2 {
		time.Sleep(time.Millisecond)
	}
	// Meanwhile, other callers go on with the cached copy.
	if got := c.RawMessages(ctx, "a"); got != "none" {
		t.Errorf("during a read, RawMessages = %q, want the cached none", got)
	}
	c.Put(settingsFor("a", "latest"))
	close(block)
	<-done
	if got := c.RawMessages(ctx, "a"); got != "latest" {
		t.Errorf("after the read landed, RawMessages = %q, want the Put's latest", got)
	}
}

// fakeStore is a Store whose tables are counts of rows to prune per
// statement kind, per org.
type fakeStore struct {
	mu        sync.Mutex
	settings  []store.RetentionSettings
	pending   map[string]map[string]int64 // org -> statement -> rows left
	conflicts map[string]int              // statement -> conflicts to answer first
	fail      map[string]error            // org -> error from every statement
	recorded  map[string]store.PruneResult
	calls     map[string]int // statement -> calls
	cutoffs   []time.Time
	limits    []int // TrimRunResources's limit, each call
}

func newFakeStore(settings ...store.RetentionSettings) *fakeStore {
	return &fakeStore{
		settings: settings, pending: map[string]map[string]int64{}, conflicts: map[string]int{},
		fail: map[string]error{}, recorded: map[string]store.PruneResult{}, calls: map[string]int{},
	}
}

func (f *fakeStore) List(ctx context.Context) ([]store.RetentionSettings, error) {
	return f.settings, nil
}

func (f *fakeStore) RecordPrune(ctx context.Context, org string, p store.PruneResult) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recorded[org] = p
	return nil
}

func (f *fakeStore) take(org, stmt string, limit int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[stmt]++
	if err := f.fail[org]; err != nil {
		return 0, err
	}
	if f.conflicts[stmt] > 0 {
		f.conflicts[stmt]--
		return 0, &pgconn.PgError{Code: "40001", Message: "Conflict on tuple deletion!"}
	}
	left := f.pending[org][stmt]
	n := min(left, int64(limit))
	if f.pending[org] != nil {
		f.pending[org][stmt] = left - n
	}
	return n, nil
}

func (f *fakeStore) DeleteRunsOlderThan(ctx context.Context, org string, cutoff time.Time, limit int) (int64, error) {
	f.mu.Lock()
	f.cutoffs = append(f.cutoffs, cutoff)
	f.mu.Unlock()
	return f.take(org, "runs-age", limit)
}

func (f *fakeStore) DeleteRunsBeyondKeep(ctx context.Context, org string, keep, limit int) (int64, error) {
	return f.take(org, "runs-keep", limit)
}

func (f *fakeStore) ClearRawMessages(ctx context.Context, org string, keepLatest bool, limit int) (int64, error) {
	if keepLatest {
		return f.take(org, "raw-latest", limit)
	}
	return f.take(org, "raw-none", limit)
}

func (f *fakeStore) TrimRunResources(ctx context.Context, org string, limit int) (int64, error) {
	f.mu.Lock()
	f.limits = append(f.limits, limit)
	f.mu.Unlock()
	return f.take(org, "trim", limit)
}

func (f *fakeStore) DeleteReportsOlderThan(ctx context.Context, org string, cutoff time.Time, limit int) (int64, error) {
	return f.take(org, "reports-age", limit)
}

func (f *fakeStore) DeleteReportsBeyondKeep(ctx context.Context, org string, keep, limit int) (int64, error) {
	return f.take(org, "reports-keep", limit)
}

func quietLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

func TestPrunerPassOverOrgs(t *testing.T) {
	full := store.RetentionSettings{
		Org:               "full",
		ConvergeRuns:      store.ConvergeRetention{KeepPerNode: 1, MaxAgeDays: 30, RawMessages: "latest"},
		ComplianceReports: store.ComplianceRetention{KeepPerNode: 1, MaxAgeDays: 7},
	}
	broken := store.RetentionSettings{Org: "broken", ConvergeRuns: store.ConvergeRetention{KeepPerNode: 1, RawMessages: "all"}}
	idle := store.DefaultRetention("idle")
	none := store.RetentionSettings{Org: "none", ConvergeRuns: store.ConvergeRetention{RawMessages: "none"}}
	st := newFakeStore(full, broken, idle, none)
	st.pending["full"] = map[string]int64{"runs-age": 25, "runs-keep": 10, "raw-latest": 20, "reports-age": 3, "reports-keep": 0}
	st.pending["none"] = map[string]int64{"raw-none": 5}
	st.fail["broken"] = errors.New("disk full")
	st.conflicts["runs-keep"] = 2

	var logs bytes.Buffer
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	p := NewPruner(st, PrunerOptions{BatchSize: 10, Now: func() time.Time { return now }, Logger: quietLogger(&logs), ConflictBackoff: time.Millisecond})
	p.PruneAll(context.Background())

	got := st.recorded["full"]
	if got.ConvergeRunsDeleted != 35 || got.RawMessagesCleared != 20 || got.ComplianceReportsDeleted != 3 || got.Error != "" || !got.At.Equal(now) {
		t.Errorf("full's result = %+v, want 35 runs, 20 raw messages, 3 reports, no error", got)
	}
	// 25 rows at 10 a statement: 10, 10, 5. Keep: two conflicts, then 10, 0.
	// raw: 10, 10, 0. reports-age: 3. reports-keep: 0.
	for stmt, want := range map[string]int{"runs-age": 3, "runs-keep": 4, "raw-latest": 3, "reports-age": 1, "reports-keep": 1} {
		if st.calls[stmt] < want {
			t.Errorf("%s ran %d times, want at least %d", stmt, st.calls[stmt], want)
		}
	}
	if len(st.cutoffs) == 0 || !st.cutoffs[0].Equal(now.Add(-30*24*time.Hour)) {
		t.Errorf("age cutoffs = %v, want 30 days before now", st.cutoffs)
	}

	// The failing org is recorded and logged at ERROR, and doesn't stop the
	// orgs after it.
	if r, ok := st.recorded["broken"]; !ok || !strings.Contains(r.Error, "disk full") {
		t.Errorf("broken's result = %+v, want its error recorded", r)
	}
	if r := st.recorded["none"]; r.RawMessagesCleared != 5 {
		t.Errorf("none's result = %+v, want 5 raw messages cleared", r)
	}
	// An org whose settings keep everything is still recorded, with nothing done.
	if r, ok := st.recorded["idle"]; !ok || r.ConvergeRunsDeleted != 0 || r.Error != "" {
		t.Errorf("idle's result = %+v, %v; want a recorded empty pass", r, ok)
	}
	out := logs.String()
	for _, want := range []string{
		`level=INFO msg="retention: pruned" org=full converge_runs_deleted=35 compliance_reports_deleted=3 raw_messages_cleared=20`,
		`level=ERROR msg="retention: prune failed" org=broken`,
		`level=INFO msg="retention: pruned" org=none`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("logs lack %q:\n%s", want, out)
		}
	}
}

func TestPrunerGivesUpOnRepeatedConflicts(t *testing.T) {
	st := newFakeStore(store.RetentionSettings{Org: "o", ConvergeRuns: store.ConvergeRetention{KeepPerNode: 1, RawMessages: "all"}})
	st.conflicts["runs-keep"] = 100
	var logs bytes.Buffer
	p := NewPruner(st, PrunerOptions{Logger: quietLogger(&logs), ConflictRetries: 3, ConflictBackoff: time.Millisecond})
	res := p.PruneOrg(context.Background(), st.settings[0])
	if !strings.Contains(res.Error, "Conflict") || st.calls["runs-keep"] != 4 {
		t.Errorf("result %+v after %d calls, want the conflict error after 4", res, st.calls["runs-keep"])
	}
}

func TestPrunerInterruptedPassIsNotRecorded(t *testing.T) {
	st := newFakeStore(store.RetentionSettings{Org: "o", ConvergeRuns: store.ConvergeRetention{KeepPerNode: 1, RawMessages: "all"}})
	st.conflicts["runs-keep"] = 100
	ctx, cancel := context.WithCancel(context.Background())
	var logs bytes.Buffer
	p := NewPruner(st, PrunerOptions{Logger: quietLogger(&logs), ConflictBackoff: time.Hour})
	go func() {
		for {
			st.mu.Lock()
			n := st.calls["runs-keep"]
			st.mu.Unlock()
			if n > 0 {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	res := p.PruneOrg(ctx, st.settings[0])
	if res.Error == "" {
		t.Error("an interrupted pass must report its error")
	}
	if _, ok := st.recorded["o"]; ok {
		t.Error("an interrupted pass must not be recorded")
	}
	if !strings.Contains(logs.String(), "retention: prune interrupted") {
		t.Errorf("logs lack the interruption:\n%s", logs.String())
	}
}

func TestPrunerRunStopsWithItsContext(t *testing.T) {
	st := newFakeStore(store.RetentionSettings{Org: "o", ConvergeRuns: store.ConvergeRetention{RawMessages: "none"}})
	st.pending["o"] = map[string]int64{"raw-none": 1}
	var logs bytes.Buffer
	p := NewPruner(st, PrunerOptions{Interval: 20 * time.Millisecond, FirstDelay: time.Millisecond, Logger: quietLogger(&logs)})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st.mu.Lock()
		n := st.calls["raw-none"]
		st.mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return after its context ended")
	}
	if st.calls["raw-none"] < 2 {
		t.Errorf("Run made %d passes, want at least 2", st.calls["raw-none"])
	}

	// With no interval, Run returns at once.
	off := NewPruner(st, PrunerOptions{Logger: quietLogger(&logs)})
	returned := make(chan struct{})
	go func() { off.Run(context.Background()); close(returned) }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Run with no interval didn't return")
	}
}

// Trimming runs only for an org with resources "changed", in batches of
// TrimBatchSize rather than BatchSize, until a batch trims fewer, retrying
// a write conflict; its count is recorded and logged.
func TestPrunerTrimsResources(t *testing.T) {
	st := newFakeStore(trimSettings("changed"), settingsFor("all", "all"))
	st.pending["changed"] = map[string]int64{"trim": 7}
	st.pending["all"] = map[string]int64{"trim": 7}
	st.conflicts["trim"] = 1
	var logs bytes.Buffer
	p := NewPruner(st, PrunerOptions{BatchSize: 1000, TrimBatchSize: 3, Logger: quietLogger(&logs), ConflictBackoff: time.Millisecond})
	p.PruneAll(context.Background())

	if got := st.recorded["changed"]; got.ResourcesTrimmed != 7 || got.Error != "" {
		t.Errorf("changed's result = %+v, want 7 runs trimmed", got)
	}
	if got := st.recorded["all"]; got.ResourcesTrimmed != 0 {
		t.Errorf("all's result = %+v, want nothing trimmed", got)
	}
	// One conflict, then 3, 3, 1.
	if st.calls["trim"] != 4 {
		t.Errorf("trim ran %d times, want 4", st.calls["trim"])
	}
	for _, l := range st.limits {
		if l != 3 {
			t.Errorf("trim limits = %v, want 3 each", st.limits)
			break
		}
	}
	if left := st.pending["all"]["trim"]; left != 7 {
		t.Errorf("all's runs were trimmed: %d left of 7", left)
	}
	if want := `msg="retention: pruned" org=changed converge_runs_deleted=0 compliance_reports_deleted=0 raw_messages_cleared=0 resources_trimmed=7`; !strings.Contains(logs.String(), want) {
		t.Errorf("logs lack %q:\n%s", want, logs.String())
	}

	// The default trim batch is 25.
	def := NewPruner(st, PrunerOptions{Logger: quietLogger(&logs)})
	st.pending["changed"]["trim"] = 30
	st.limits = nil
	if res := def.PruneOrg(context.Background(), st.settings[0]); res.ResourcesTrimmed != 30 {
		t.Errorf("default pass = %+v, want 30 trimmed", res)
	}
	if len(st.limits) != 2 || st.limits[0] != DefaultTrimBatchSize {
		t.Errorf("default trim limits = %v, want two of %d", st.limits, DefaultTrimBatchSize)
	}
}
