package api

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/cinc-project/cinc-collector/internal/automate"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// When InSpec can't run at all, such as when a profile can't be fetched or
// isn't a profile, chef-client sends a report it made up: "status":
// "failed", the error as "status_message", and no profiles. It has no failed
// controls, but it must be stored as failed, not passed.
func TestIngestOfAScanThatCouldNotRun(t *testing.T) {
	e := newTestEnv(t, nil)
	server := e.mint("server", mustPreset(t, "server", nil), nil)

	raw, err := os.ReadFile("../automate/testdata/compliance_report_failed.json")
	if err != nil {
		t.Fatal(err)
	}
	// report_id is the table's key, so each run needs its own.
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	raw = []byte(strings.Replace(string(raw), "44444444-4444-4444-4444-444444444444", id, 1))

	if code, body, _ := e.do(server, "POST", "/data-collector/v0", raw); code != http.StatusOK {
		t.Fatalf("ingest = %d %s, want 200", code, body)
	}
	code, body, _ := e.do(e.admin, "GET", "/api/v0/compliance/reports/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("get report = %d %s", code, body)
	}
	var got struct {
		Status                                          string
		ControlsPassed, ControlsFailed, ControlsSkipped *int
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "failed" {
		t.Errorf("stored status = %q, want failed", got.Status)
	}
	if got.ControlsPassed == nil || *got.ControlsPassed != 0 || got.ControlsFailed == nil || *got.ControlsFailed != 0 {
		t.Errorf("stored control counts = %v/%v, want 0/0", got.ControlsPassed, got.ControlsFailed)
	}
}

func TestResourcesToStore(t *testing.T) {
	all := []automate.Resource{
		{Name: "a", Status: "up-to-date"}, {Name: "b", Status: "updated"}, {Name: "c", Status: "skipped"},
		{Name: "d", Status: "failed"}, {Name: "e", Status: "unprocessed"}, {Name: "f"},
	}
	keepAll := store.ConvergeRetention{RawMessages: "all", Resources: "all"}
	changed := store.ConvergeRetention{RawMessages: "all", Resources: "changed"}

	if got, kept := resourcesToStore(keepAll, all); len(got) != 6 || kept != "all" {
		t.Errorf("under all = %d resources, %q; want 6, all", len(got), kept)
	}
	got, kept := resourcesToStore(changed, all)
	if kept != "changed" || len(got) != 2 || got[0].Name != "b" || got[1].Name != "d" {
		t.Errorf("under changed = %+v, %q; want b and d, changed", got, kept)
	}
	if len(all) != 6 || all[1].Name != "b" {
		t.Error("filtering changed the message's own list")
	}
	// None changed: an empty list, not null. None sent: null, as under all.
	if got, _ := resourcesToStore(changed, all[:1]); got == nil || len(got) != 0 {
		t.Errorf("no changed resources = %#v, want an empty list", got)
	}
	if got, kept := resourcesToStore(changed, nil); got != nil || kept != "changed" {
		t.Errorf("no resources = %#v, %q; want nil, changed", got, kept)
	}
	// A cache that read no settings yet (or none at all) keeps everything.
	if got, kept := resourcesToStore(store.ConvergeRetention{}, all); len(got) != 6 || kept != "all" {
		t.Errorf("with empty settings = %d, %q; want 6, all", len(got), kept)
	}
}
