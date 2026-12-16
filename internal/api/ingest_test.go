package api

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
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
