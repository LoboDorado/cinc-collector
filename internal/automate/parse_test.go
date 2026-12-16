package automate

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return raw
}

func TestDetect(t *testing.T) {
	cases := []struct {
		file string
		want Kind
	}{
		{"run_start.json", KindRunStart},
		{"run_converge.json", KindRunConverge},
		{"compliance_report.json", KindComplianceReport},
		{"compliance_report_failed.json", KindComplianceReport},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			got, err := Detect(readTestdata(t, c.file))
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if got != c.want {
				t.Errorf("Detect(%s) = %v, want %v", c.file, got, c.want)
			}
		})
	}
}

func TestDetectUnrecognized(t *testing.T) {
	_, err := Detect([]byte(`{"foo":"bar"}`))
	if err == nil {
		t.Fatal("expected an error for an unrecognized message shape")
	}
}

func TestRunStartMessageFields(t *testing.T) {
	var msg RunStartMessage
	if err := json.Unmarshal(readTestdata(t, "run_start.json"), &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg.OrganizationName != "acme" {
		t.Errorf("OrganizationName = %q, want %q", msg.OrganizationName, "acme")
	}
	if msg.NodeName != "web01.example.com" {
		t.Errorf("NodeName = %q, want %q", msg.NodeName, "web01.example.com")
	}
	if got := strOrEmptyTest(msg.RunID); got != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("RunID = %q", got)
	}
}

func TestRunConvergeMessageFields(t *testing.T) {
	var msg RunConvergeMessage
	if err := json.Unmarshal(readTestdata(t, "run_converge.json"), &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg.Status != "success" {
		t.Errorf("Status = %q, want success", msg.Status)
	}
	if msg.TotalResourceCount != 2 || msg.UpdatedResourceCount != 1 {
		t.Errorf("resource counts = %d/%d, want 2/1", msg.TotalResourceCount, msg.UpdatedResourceCount)
	}
	if len(msg.Resources) != 1 {
		t.Fatalf("len(Resources) = %d, want 1", len(msg.Resources))
	}
	if msg.Resources[0].Duration != "12" {
		t.Errorf("Resources[0].Duration = %q, want \"12\" (string, not number)", msg.Resources[0].Duration)
	}

	fields := ExtractNodeFields(msg.Node)
	if fields.Platform != "ubuntu" || fields.PlatformFamily != "debian" {
		t.Errorf("ExtractNodeFields platform = %+v", fields)
	}
	if fields.ChefVersion != "19.0.0" {
		t.Errorf("ExtractNodeFields.ChefVersion = %q, want 19.0.0", fields.ChefVersion)
	}
	if fields.Environment != "production" {
		t.Errorf("ExtractNodeFields.Environment = %q, want production", fields.Environment)
	}
}

// A failed run's message carries "error" at the run level and on each failed
// resource, and chef/chef's run_end_message.rb sends its "description" as an
// object ({"title", "sections"}, or {} when no formatter described the error),
// never a string. Decoding it as a string failed every failed run's report.
func TestRunConvergeFailureMessageFields(t *testing.T) {
	raw := readTestdata(t, "run_converge_failure.json")
	if kind, err := Detect(raw); err != nil || kind != KindRunConverge {
		t.Fatalf("Detect = %v, %v; want KindRunConverge", kind, err)
	}
	var msg RunConvergeMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg.Status != "failure" {
		t.Errorf("Status = %q, want failure", msg.Status)
	}
	if msg.Error == nil {
		t.Fatal("Error is nil")
	}
	if msg.Error.Class != "Net::HTTPClientException" {
		t.Errorf("Error.Class = %q", msg.Error.Class)
	}
	if !strings.Contains(string(msg.Error.Description), `"title"`) {
		t.Errorf("Error.Description = %s, want the description object kept as sent", msg.Error.Description)
	}
	if len(msg.Resources) != 1 || msg.Resources[0].Error == nil {
		t.Fatalf("want one failed resource with an error, got %+v", msg.Resources)
	}
	if !strings.Contains(string(msg.Resources[0].Error.Description), `"sections"`) {
		t.Errorf("Resources[0].Error.Description = %s, want the description object kept as sent", msg.Resources[0].Error.Description)
	}

	// The ingest path stores the run-level error re-encoded; it must still be
	// the object Chef sent.
	stored, err := json.Marshal(msg.Error)
	if err != nil {
		t.Fatalf("marshal Error: %v", err)
	}
	if !strings.Contains(string(stored), `"description":{"title"`) {
		t.Errorf("re-encoded Error = %s, want description as an object", stored)
	}
}

// A resource's ignore_failure is true, false, or "quiet" (chef/chef's
// resource.rb allows :quiet, which run_end_message.rb sends unchanged).
// Decoding it as a bool failed the whole report with a 500, on every run of
// a node with an `ignore_failure :quiet` resource.
func TestRunConvergeIgnoreFailureKeptAsSent(t *testing.T) {
	for _, value := range []string{`true`, `false`, `"quiet"`} {
		t.Run(value, func(t *testing.T) {
			raw := []byte(`{"message_type":"run_converge","message_version":"1.1.0","node_name":"web01",` +
				`"resources":[{"type":"execute","name":"x","id":"x","after":{},"before":{},"duration":"1",` +
				`"delta":"","ignore_failure":` + value + `,"result":"run","status":"updated"}]}`)
			var msg RunConvergeMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got := string(msg.Resources[0].IgnoreFailure); got != value {
				t.Errorf("IgnoreFailure = %s, want %s", got, value)
			}
			// The ingest path stores resources re-encoded; the value must survive.
			stored, err := json.Marshal(msg.Resources)
			if err != nil {
				t.Fatalf("marshal Resources: %v", err)
			}
			if !strings.Contains(string(stored), `"ignore_failure":`+value) {
				t.Errorf("re-encoded Resources = %s, want ignore_failure %s", stored, value)
			}
		})
	}
}

func TestComplianceReportCountsAndSearchText(t *testing.T) {
	var rep ComplianceReport
	if err := json.Unmarshal(readTestdata(t, "compliance_report.json"), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	counts := rep.Counts()
	if counts.Failed != 1 || counts.Passed != 0 || counts.Skipped != 0 {
		t.Errorf("Counts() = %+v, want {Passed:0 Failed:1 Skipped:0}", counts)
	}

	text := rep.SearchText()
	for _, want := range []string{"ssh-hardening", "Disable root login over SSH", "PermitRootLogin"} {
		if !strings.Contains(text, want) {
			t.Errorf("SearchText() = %q, want it to contain %q", text, want)
		}
	}
}

// When InSpec can't run at all, chef-client sends a report it made up
// (chef/chef's compliance/runner.rb failed_report, then the automate
// reporter's enriched_report fields): "status": "failed", the error as
// "status_message", and no profiles. It has no failed controls, but the scan
// didn't run, so it isn't passed.
func TestComplianceReportThatCouldNotRun(t *testing.T) {
	var rep ComplianceReport
	if err := json.Unmarshal(readTestdata(t, "compliance_report_failed.json"), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := rep.OverallStatus(); got != "failed" {
		t.Errorf("OverallStatus() = %q, want failed", got)
	}
	if c := rep.Counts(); c != (ControlCounts{}) {
		t.Errorf("Counts() = %+v, want none", c)
	}
	if !strings.Contains(rep.SearchText(), "doesn't look like a supported profile structure") {
		t.Errorf("SearchText() = %q, want the status message", rep.SearchText())
	}
}

func TestComplianceReportOverallStatus(t *testing.T) {
	result := func(status string) Result { return Result{Status: status} }
	control := func(results ...Result) Control { return Control{ID: "c", Results: results} }
	for _, tc := range []struct {
		what     string
		status   string
		profiles []Profile
		want     string
	}{
		{"a control passed", "", []Profile{{Status: "loaded", Controls: []Control{control(result("passed"))}}}, "passed"},
		{"a control failed", "", []Profile{{Status: "loaded", Controls: []Control{control(result("passed")), control(result("failed"))}}}, "failed"},
		{"every control skipped", "", []Profile{{Status: "loaded", Controls: []Control{control(result("skipped"))}}}, "skipped"},
		{"made up by chef-client", "failed", nil, "failed"},
		// InSpec marks a profile it couldn't load failed, and runs none of
		// its controls; the other profiles' still run.
		{"a profile couldn't be loaded", "", []Profile{
			{Status: "loaded", Controls: []Control{control(result("passed"))}},
			{Status: "failed", StatusMessage: "Failed to load source for controls/x.rb"},
		}, "failed"},
		{"the only profile is for another platform", "", []Profile{{Status: "skipped", SkipMessage: "Skipping profile: 'p' on unsupported platform"}}, "skipped"},
		{"a dependency is for another platform", "", []Profile{
			{Status: "loaded", Controls: []Control{control(result("passed"))}},
			{Status: "skipped"},
		}, "passed"},
		// Reports from before InSpec set a profile's status.
		{"no profile status", "", []Profile{{Controls: []Control{control(result("passed"))}}}, "passed"},
	} {
		rep := ComplianceReport{Status: tc.status, Profiles: tc.profiles}
		if got := rep.OverallStatus(); got != tc.want {
			t.Errorf("%s: OverallStatus() = %q, want %q", tc.what, got, tc.want)
		}
	}
}

func strOrEmptyTest(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
