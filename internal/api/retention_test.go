package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// retentionBody is GET/PUT /api/v0/retention's answer, decoded loosely
// enough to check the JSON names and nulls.
type retentionBody struct {
	Org          string `json:"org"`
	ConvergeRuns struct {
		KeepPerNode int    `json:"keep_per_node"`
		MaxAgeDays  int    `json:"max_age_days"`
		RawMessages string `json:"raw_messages"`
		Resources   string `json:"resources"`
	} `json:"converge_runs"`
	ComplianceReports struct {
		KeepPerNode int `json:"keep_per_node"`
		MaxAgeDays  int `json:"max_age_days"`
	} `json:"compliance_reports"`
	UpdatedAt *string         `json:"updated_at"`
	UpdatedBy string          `json:"updated_by"`
	LastPrune json.RawMessage `json:"last_prune"`
}

func decodeRetention(t *testing.T, b []byte) retentionBody {
	t.Helper()
	var r retentionBody
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return r
}

func TestRetentionDefaultsAndPermission(t *testing.T) {
	e := newTestEnv(t, nil)
	reader := e.mint("reader", mustPreset(t, "read-only", nil), nil)
	keysAdminOnly := e.mint("keys", auth.Grants{{Permission: auth.KeysAdmin}}, nil)

	for _, key := range []string{reader, keysAdminOnly} {
		for _, method := range []string{"GET", "PUT"} {
			code, b, _ := e.do(key, method, "/api/v0/retention", []byte(`{}`))
			if code != http.StatusForbidden || !strings.Contains(errorText(b), "retention:admin") {
				t.Errorf("%s without retention:admin = %d %s, want 403 naming it", method, code, b)
			}
		}
	}
	if code, _, _ := e.do("", "GET", "/api/v0/retention", nil); code != http.StatusUnauthorized {
		t.Errorf("GET with no key = %d, want 401", code)
	}

	// An org with nothing saved gets exactly the defaults.
	code, b, _ := e.do(e.admin, "GET", "/api/v0/retention", nil)
	if code != http.StatusOK {
		t.Fatalf("GET = %d %s", code, b)
	}
	want := `{"org":"` + e.org + `","converge_runs":{"keep_per_node":0,"max_age_days":0,"raw_messages":"all","resources":"all"},"compliance_reports":{"keep_per_node":0,"max_age_days":0},"updated_at":null,"updated_by":"","last_prune":null}`
	if got := strings.TrimSpace(string(b)); got != want {
		t.Errorf("GET with nothing saved =\n%s\nwant\n%s", got, want)
	}

	// ?org= naming another org is refused, as on the other org-scoped routes.
	if code, _, _ := e.do(e.admin, "GET", "/api/v0/retention?org=someone-else", nil); code != http.StatusForbidden {
		t.Errorf("GET ?org=another = %d, want 403", code)
	}

	// The admin preset, and whoami, include retention:admin.
	code, b, _ = e.do(e.admin, "GET", "/api/v0/whoami", nil)
	if code != http.StatusOK || !strings.Contains(string(b), `{"permission":"retention:admin"}`) {
		t.Errorf("whoami for an admin key = %d %s, want retention:admin listed", code, b)
	}
}

func TestRetentionPutValidation(t *testing.T) {
	e := newTestEnv(t, nil)
	valid := func(conv, comp string) string {
		return `{"converge_runs":` + conv + `,"compliance_reports":` + comp + `}`
	}
	conv := `{"keep_per_node":5,"max_age_days":30,"raw_messages":"latest"}`
	comp := `{"keep_per_node":1,"max_age_days":0}`
	for _, tc := range []struct {
		what, body, text string
	}{
		{"keep too high", valid(`{"keep_per_node":10001,"max_age_days":0,"raw_messages":"all"}`, comp), "converge_runs.keep_per_node must be between 0 and 10000"},
		{"negative keep", valid(conv, `{"keep_per_node":-1,"max_age_days":0}`), "compliance_reports.keep_per_node must be between 0 and 10000"},
		{"age too high", valid(`{"keep_per_node":0,"max_age_days":3651,"raw_messages":"all"}`, comp), "converge_runs.max_age_days must be between 0 and 3650"},
		{"report age too high", valid(conv, `{"keep_per_node":0,"max_age_days":99999}`), "compliance_reports.max_age_days"},
		{"unknown raw_messages", valid(`{"keep_per_node":0,"max_age_days":0,"raw_messages":"some"}`, comp), `converge_runs.raw_messages must be "all", "latest" or "none"`},
		{"empty raw_messages", valid(`{"keep_per_node":0,"max_age_days":0,"raw_messages":""}`, comp), "converge_runs.raw_messages must be"},
		{"missing raw_messages", valid(`{"keep_per_node":0,"max_age_days":0}`, comp), "converge_runs.raw_messages is required"},
		{"missing keep", valid(`{"max_age_days":0,"raw_messages":"all"}`, comp), "converge_runs.keep_per_node is required"},
		{"null age", valid(conv, `{"keep_per_node":0,"max_age_days":null}`), "compliance_reports.max_age_days is required"},
		{"missing compliance_reports", `{"converge_runs":` + conv + `}`, "compliance_reports is required"},
		{"missing converge_runs", `{"compliance_reports":` + comp + `}`, "converge_runs is required"},
		{"empty body", `{}`, "converge_runs is required"},
		{"unknown top-level field", `{"converge_runs":` + conv + `,"compliance_reports":` + comp + `,"org":"other"}`, `unknown field "org"`},
		{"unknown nested field", valid(`{"keep_per_node":0,"max_age_days":0,"raw_messages":"all","keep_days":3}`, comp), `unknown field "keep_days"`},
		{"unknown resources", valid(`{"keep_per_node":0,"max_age_days":0,"raw_messages":"all","resources":"updated"}`, comp), `converge_runs.resources must be "all" or "changed", not "updated"`},
		{"empty resources", valid(`{"keep_per_node":0,"max_age_days":0,"raw_messages":"all","resources":""}`, comp), `converge_runs.resources must be "all" or "changed", not ""`},
		{"resources not a string", valid(`{"keep_per_node":0,"max_age_days":0,"raw_messages":"all","resources":true}`, comp), "invalid JSON body"},
		{"resources alone", valid(`{"resources":"changed"}`, comp), "converge_runs.keep_per_node is required"},
		{"wrong type", valid(`{"keep_per_node":"5","max_age_days":0,"raw_messages":"all"}`, comp), "invalid JSON body"},
		{"fraction", valid(`{"keep_per_node":1.5,"max_age_days":0,"raw_messages":"all"}`, comp), "invalid JSON body"},
		{"not JSON", `keep everything`, "invalid JSON body"},
	} {
		code, b, _ := e.do(e.admin, "PUT", "/api/v0/retention", []byte(tc.body))
		if code != http.StatusBadRequest || !strings.Contains(errorText(b), tc.text) {
			t.Errorf("%s: %d %s, want 400 mentioning %q", tc.what, code, b, tc.text)
		}
	}
	// Nothing was saved by any of them.
	if s, err := e.retention.Get(context.Background(), e.org); err != nil || s.UpdatedAt != nil {
		t.Errorf("after refused PUTs, stored = %+v, %v; want nothing saved", s, err)
	}
}

func TestRetentionPutSavesAndAnswers(t *testing.T) {
	e := newTestEnv(t, nil)
	other := newTestEnv(t, nil)
	body := `{"converge_runs":{"keep_per_node":5,"max_age_days":30,"raw_messages":"latest"},"compliance_reports":{"keep_per_node":1,"max_age_days":0}}`
	code, b, _ := e.do(e.admin, "PUT", "/api/v0/retention", []byte(body))
	if code != http.StatusOK {
		t.Fatalf("PUT = %d %s", code, b)
	}
	got := decodeRetention(t, b)
	if got.Org != e.org || got.ConvergeRuns.KeepPerNode != 5 || got.ConvergeRuns.MaxAgeDays != 30 || got.ConvergeRuns.RawMessages != "latest" ||
		got.ComplianceReports.KeepPerNode != 1 || got.ComplianceReports.MaxAgeDays != 0 {
		t.Errorf("PUT answered %s", b)
	}
	if got.ConvergeRuns.Resources != "all" {
		t.Errorf("PUT without resources answered resources %q, want the default all", got.ConvergeRuns.Resources)
	}
	if got.UpdatedBy != e.org+"-admin" {
		t.Errorf("updated_by = %q, want the key's name %q", got.UpdatedBy, e.org+"-admin")
	}
	if got.UpdatedAt == nil {
		t.Fatalf("updated_at is null after a PUT: %s", b)
	}
	if _, err := time.Parse(time.RFC3339, *got.UpdatedAt); err != nil {
		t.Errorf("updated_at %q is not RFC 3339: %v", *got.UpdatedAt, err)
	}
	if string(got.LastPrune) != "null" {
		t.Errorf("last_prune = %s, want null before any pass", got.LastPrune)
	}

	// GET answers the same; another org still has the defaults.
	code, b2, _ := e.do(e.admin, "GET", "/api/v0/retention", nil)
	if code != http.StatusOK || string(b2) != string(b) {
		t.Errorf("GET after PUT = %d %s, want %s", code, b2, b)
	}
	code, b3, _ := other.do(other.admin, "GET", "/api/v0/retention", nil)
	if code != http.StatusOK || decodeRetention(t, b3).UpdatedAt != nil {
		t.Errorf("another org's GET = %d %s, want its defaults", code, b3)
	}

	// The pass record shows up in GET.
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if err := e.retention.RecordPrune(context.Background(), e.org, store.PruneResult{At: at, ConvergeRunsDeleted: 3, RawMessagesCleared: 9, ResourcesTrimmed: 4}); err != nil {
		t.Fatal(err)
	}
	_, b4, _ := e.do(e.admin, "GET", "/api/v0/retention", nil)
	if lp := string(decodeRetention(t, b4).LastPrune); lp != `{"at":"2026-12-16T12:00:00Z","converge_runs_deleted":3,"compliance_reports_deleted":0,"raw_messages_cleared":9,"resources_trimmed":4,"error":""}` {
		t.Errorf("last_prune = %s", lp)
	}

	// The PUT updated this replica's cache at once.
	if mode := e.cache.RawMessages(context.Background(), e.org); mode != "latest" {
		t.Errorf("cache after PUT = %q, want latest", mode)
	}
}

// runMessages returns a run_start and a run_converge message for org, from
// the testdata fixtures, with a fresh run id, the node name, and the start
// time.
func runMessages(t *testing.T, org, node string, start time.Time) (runID string, runStart, runConverge []byte) {
	t.Helper()
	runID = uuid.NewString()
	out := make([][]byte, 2)
	for i, name := range []string{"run_start", "run_converge"} {
		raw, err := os.ReadFile("../automate/testdata/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		m["organization_name"], m["node_name"], m["run_id"], m["id"] = org, node, runID, runID
		m["start_time"] = start.UTC().Format(time.RFC3339)
		if name == "run_converge" {
			m["end_time"] = start.Add(30 * time.Second).UTC().Format(time.RFC3339)
		}
		if out[i], err = json.Marshal(m); err != nil {
			t.Fatal(err)
		}
	}
	return runID, out[0], out[1]
}

func TestIngestHonorsRawMessagesNone(t *testing.T) {
	e := newTestEnv(t, nil)
	server := e.mint("server", mustPreset(t, "server", nil), nil)
	ctx := context.Background()

	ingest := func(runStart, runConverge []byte) {
		t.Helper()
		for _, m := range [][]byte{runStart, runConverge} {
			if code, b, _ := e.do(server, "POST", "/data-collector/v0", m); code != http.StatusOK {
				t.Fatalf("ingest = %d %s", code, b)
			}
		}
	}

	// Default ("all"): the raw message is stored.
	kept, s1, c1 := runMessages(t, e.org, "web01", time.Now().Add(-time.Hour))
	ingest(s1, c1)
	if r, err := e.runs.Get(ctx, kept); err != nil || r.RawMessage == nil {
		t.Fatalf("with the defaults, run = %+v, %v; want its raw message", r, err)
	}

	body := `{"converge_runs":{"keep_per_node":0,"max_age_days":0,"raw_messages":"none"},"compliance_reports":{"keep_per_node":0,"max_age_days":0}}`
	if code, b, _ := e.do(e.admin, "PUT", "/api/v0/retention", []byte(body)); code != http.StatusOK {
		t.Fatalf("PUT = %d %s", code, b)
	}

	// "none": a new run is stored with everything but its raw message.
	dropped, s2, c2 := runMessages(t, e.org, "web01", time.Now())
	ingest(s2, c2)
	r, err := e.runs.Get(ctx, dropped)
	if err != nil {
		t.Fatal(err)
	}
	if r.RawMessage != nil {
		t.Errorf("with raw_messages none, RawMessage = %.60s…, want nil", r.RawMessage)
	}
	if r.Status != "success" || r.Resources == nil || r.TotalResourceCount == nil || *r.TotalResourceCount != 2 {
		t.Errorf("with raw_messages none, the run lost its summary: %+v", r)
	}

	// The run detail answers RawMessage null; the earlier run keeps its own.
	code, b, _ := e.do(e.admin, "GET", "/api/v0/runs/"+dropped, nil)
	if code != http.StatusOK || !strings.Contains(string(b), `"RawMessage":null`) {
		t.Errorf("run detail = %d %.200s, want RawMessage null", code, b)
	}
	if r, _ := e.runs.Get(ctx, kept); r == nil || r.RawMessage == nil {
		t.Error("ingest under none must not touch runs already stored; the pruner clears those")
	}
}

func TestRunListIsLight(t *testing.T) {
	e := newTestEnv(t, nil)
	server := e.mint("server", mustPreset(t, "server", nil), nil)
	reader := e.mint("reader", mustPreset(t, "read-only", nil), nil)
	base := time.Now().Add(-24 * time.Hour)
	var ids []string
	for i := range 3 {
		id, s, c := runMessages(t, e.org, "db01", base.Add(time.Duration(i)*time.Hour))
		ids = append(ids, id)
		for _, m := range [][]byte{s, c} {
			if code, b, _ := e.do(server, "POST", "/data-collector/v0", m); code != http.StatusOK {
				t.Fatalf("ingest = %d %s", code, b)
			}
		}
	}

	code, b, _ := e.do(reader, "GET", "/api/v0/nodes/db01/runs", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, b)
	}
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("listed %d runs, want 3", len(list))
	}
	if got := strings.Trim(string(list[0]["RunID"]), `"`); got != ids[2] {
		t.Errorf("first listed run = %s, want the newest %s", got, ids[2])
	}
	for _, r := range list {
		if string(r["Resources"]) != "null" || string(r["RawMessage"]) != "null" {
			t.Errorf("listed run carries Resources %.40s / RawMessage %.40s, want null", r["Resources"], r["RawMessage"])
		}
		for _, field := range []string{"RunID", "Org", "NodeName", "Status", "StartTime", "EndTime", "TotalResourceCount", "UpdatedResourceCount", "RunList", "ResourcesKept", "Error"} {
			if _, ok := r[field]; !ok {
				t.Errorf("listed run lacks %s", field)
			}
		}
		if string(r["Status"]) != `"success"` || string(r["TotalResourceCount"]) != "2" || string(r["ResourcesKept"]) != `"all"` {
			t.Errorf("listed run's summary = %s / %s / %s", r["Status"], r["TotalResourceCount"], r["ResourcesKept"])
		}
	}

	// limit is honored, and capped at 200.
	if code, b, _ := e.do(reader, "GET", "/api/v0/nodes/db01/runs?limit=2", nil); code != http.StatusOK || strings.Count(string(b), `"RunID"`) != 2 {
		t.Errorf("limit=2 = %d %s", code, b)
	}
	for i := range 205 {
		if err := e.runs.Upsert(context.Background(), store.ConvergeRun{
			RunID: uuid.NewString(), Org: e.org, NodeName: "many", Status: "success",
			StartTime: base.Add(time.Duration(i) * time.Minute), RawMessage: []byte(`{}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if code, b, _ := e.do(reader, "GET", "/api/v0/nodes/many/runs?limit=1000", nil); code != http.StatusOK || strings.Count(string(b), `"RunID"`) != 200 {
		t.Errorf("limit=1000 listed %d runs (%d), want the cap of 200", strings.Count(string(b), `"RunID"`), code)
	}
	if code, b, _ := e.do(reader, "GET", "/api/v0/nodes/many/runs", nil); code != http.StatusOK || strings.Count(string(b), `"RunID"`) != 50 {
		t.Errorf("no limit listed %d runs (%d), want the default 50", strings.Count(string(b), `"RunID"`), code)
	}
}

// converge_runs.resources is optional in a PUT: left out (as cinc-dashboard
// 0.1.6 does) or null, the saved value stays as it is.
func TestRetentionPutResources(t *testing.T) {
	e := newTestEnv(t, nil)
	put := func(resources string) retentionBody {
		t.Helper()
		body := `{"converge_runs":{"keep_per_node":3,"max_age_days":0,"raw_messages":"latest"` + resources + `},"compliance_reports":{"keep_per_node":1,"max_age_days":0}}`
		code, b, _ := e.do(e.admin, "PUT", "/api/v0/retention", []byte(body))
		if code != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", body, code, b)
		}
		return decodeRetention(t, b)
	}
	if got := put(`,"resources":"changed"`); got.ConvergeRuns.Resources != "changed" || got.ConvergeRuns.KeepPerNode != 3 {
		t.Errorf("PUT resources changed answered %+v", got.ConvergeRuns)
	}
	if mode := e.cache.Resources(context.Background(), e.org); mode != "changed" {
		t.Errorf("cache after PUT = %q, want changed", mode)
	}
	if got := put(``); got.ConvergeRuns.Resources != "changed" {
		t.Errorf("PUT without resources answered %q, want the saved changed", got.ConvergeRuns.Resources)
	}
	if got := put(`,"resources":null`); got.ConvergeRuns.Resources != "changed" {
		t.Errorf("PUT with resources null answered %q, want the saved changed", got.ConvergeRuns.Resources)
	}
	code, b, _ := e.do(e.admin, "GET", "/api/v0/retention", nil)
	if code != http.StatusOK || !strings.Contains(string(b), `"raw_messages":"latest","resources":"changed"}`) {
		t.Errorf("GET = %d %s, want resources changed", code, b)
	}
	if got := put(`,"resources":"all"`); got.ConvergeRuns.Resources != "all" {
		t.Errorf("PUT resources all answered %q", got.ConvergeRuns.Resources)
	}
	if mode := e.cache.Resources(context.Background(), e.org); mode != "all" {
		t.Errorf("cache after PUT = %q, want all", mode)
	}
}

// mixedRunConverge returns runConverge with its resources replaced by one
// of each status chef-client sends, and its counts set to match.
func mixedRunConverge(t *testing.T, runConverge []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(runConverge, &m); err != nil {
		t.Fatal(err)
	}
	var resources []any
	for _, st := range []string{"up-to-date", "updated", "skipped", "failed", "unprocessed", "up-to-date"} {
		resources = append(resources, map[string]any{"type": "file", "name": "/etc/" + st, "id": "/etc/" + st,
			"after": map[string]any{}, "before": map[string]any{}, "duration": "1", "delta": "", "ignore_failure": false,
			"result": "create", "status": st})
	}
	m["resources"], m["total_resource_count"], m["updated_resource_count"] = resources, 6, 1
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Under resources "changed", ingest stores only the updated and failed
// resources and marks the run changed; the counts and the raw message stay
// as sent. Runs read changed or all in the list and the detail.
func TestIngestHonorsResourcesChanged(t *testing.T) {
	e := newTestEnv(t, nil)
	server := e.mint("server", mustPreset(t, "server", nil), nil)
	reader := e.mint("reader", mustPreset(t, "read-only", nil), nil)
	ingest := func(msgs ...[]byte) {
		t.Helper()
		for _, m := range msgs {
			if code, b, _ := e.do(server, "POST", "/data-collector/v0", m); code != http.StatusOK {
				t.Fatalf("ingest = %d %s", code, b)
			}
		}
	}
	type runBody struct {
		Resources            []struct{ Name, Status string }
		ResourcesKept        string
		TotalResourceCount   int
		UpdatedResourceCount int
		RawMessage           struct {
			Resources []json.RawMessage `json:"resources"`
		}
	}
	getRun := func(id string) runBody {
		t.Helper()
		code, b, _ := e.do(reader, "GET", "/api/v0/runs/"+id, nil)
		if code != http.StatusOK {
			t.Fatalf("GET run = %d %s", code, b)
		}
		var r runBody
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	before, s1, c1 := runMessages(t, e.org, "web01", time.Now().Add(-time.Hour))
	ingest(s1, mixedRunConverge(t, c1))
	if r := getRun(before); len(r.Resources) != 6 || r.ResourcesKept != "all" {
		t.Fatalf("with the defaults, run kept %d resources (%s), want 6 (all)", len(r.Resources), r.ResourcesKept)
	}

	body := `{"converge_runs":{"keep_per_node":0,"max_age_days":0,"raw_messages":"all","resources":"changed"},"compliance_reports":{"keep_per_node":0,"max_age_days":0}}`
	if code, b, _ := e.do(e.admin, "PUT", "/api/v0/retention", []byte(body)); code != http.StatusOK {
		t.Fatalf("PUT = %d %s", code, b)
	}

	after, s2, c2 := runMessages(t, e.org, "web01", time.Now())
	ingest(s2)
	// A started run has no resources yet, and reads all.
	if r := getRun(after); len(r.Resources) != 0 || r.ResourcesKept != "all" {
		t.Errorf("started run = %+v, want no resources, kept all", r)
	}
	ingest(mixedRunConverge(t, c2))
	r := getRun(after)
	var names []string
	for _, res := range r.Resources {
		names = append(names, res.Name+":"+res.Status)
	}
	if strings.Join(names, ",") != "/etc/updated:updated,/etc/failed:failed" || r.ResourcesKept != "changed" {
		t.Errorf("under changed, run kept %v (%s), want the updated and failed ones (changed)", names, r.ResourcesKept)
	}
	if r.TotalResourceCount != 6 || r.UpdatedResourceCount != 1 {
		t.Errorf("counts = %d/%d, want 6/1 as sent", r.TotalResourceCount, r.UpdatedResourceCount)
	}
	if len(r.RawMessage.Resources) != 6 {
		t.Errorf("the raw message holds %d resources, want all 6 as sent", len(r.RawMessage.Resources))
	}
	// Ingest leaves runs already stored to the pruner.
	if r := getRun(before); len(r.Resources) != 6 || r.ResourcesKept != "all" {
		t.Errorf("the earlier run = %d resources (%s), want 6 (all)", len(r.Resources), r.ResourcesKept)
	}

	// The list says what each run's resources hold.
	code, b, _ := e.do(reader, "GET", "/api/v0/nodes/web01/runs", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, b)
	}
	var list []struct {
		RunID, ResourcesKept string
		Resources            json.RawMessage
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].RunID != after || list[0].ResourcesKept != "changed" || list[1].ResourcesKept != "all" || string(list[0].Resources) != "null" {
		t.Errorf("list = %s, want the new run changed, the earlier all, both without resources", b)
	}

	// A run_converge with no resources at all is stored as before.
	empty, s3, c3 := runMessages(t, e.org, "web02", time.Now())
	var m map[string]any
	_ = json.Unmarshal(c3, &m)
	delete(m, "resources")
	c3, _ = json.Marshal(m)
	ingest(s3, c3)
	if got, err := e.runs.Get(context.Background(), empty); err != nil || string(got.Resources) != "null" || got.ResourcesKept != "changed" {
		t.Errorf("run with no resources = %+v, %v; want null resources, kept changed", got, err)
	}
}
