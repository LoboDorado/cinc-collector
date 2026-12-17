package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cinc-project/cinc-collector/internal/auth"
)

// runStatus returns a run's stored status as admin in env sees it, or "" if
// that org can't see it (404).
func runStatus(t *testing.T, env *testEnv, runID string) string {
	t.Helper()
	code, body, _ := env.do(env.admin, "GET", "/api/v0/runs/"+runID, nil)
	if code == http.StatusNotFound {
		return ""
	}
	if code != http.StatusOK {
		t.Fatalf("get run = %d %s", code, body)
	}
	var run struct{ Org, Status string }
	if err := json.Unmarshal(body, &run); err != nil {
		t.Fatal(err)
	}
	if run.Org != env.org {
		t.Fatalf("run %s is in org %q, but %q's admin sees it", runID, run.Org, env.org)
	}
	return run.Status
}

// withoutOrg returns msg with its organization_name removed.
func withoutOrg(t *testing.T, msg []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(msg, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "organization_name")
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A key files runs under its own org only. A run naming another org is
// refused unless the key holds reports:write-any-org, as cinc-server-ng's
// forwarding key does when it serves several orgs.
func TestRunsGoOnlyUnderTheKeysOrg(t *testing.T) {
	e := newTestEnv(t, nil)
	other := newTestEnv(t, nil)
	server := e.mint("server", mustPreset(t, "server", nil), nil)
	start := time.Now().Add(-time.Hour)

	// Its own org, named or not.
	ownID, ownStart, ownConverge := runMessages(t, e.org, "n1", start)
	for _, msg := range [][]byte{ownStart, ownConverge} {
		if code, body, _ := e.do(server, "POST", "/data-collector/v0", msg); code != http.StatusOK {
			t.Fatalf("own org's run = %d %s, want 200", code, body)
		}
	}
	if got := runStatus(t, e, ownID); got != "success" {
		t.Errorf("own org's run status = %q, want success", got)
	}
	unnamedID, unnamedStart, _ := runMessages(t, e.org, "n2", start)
	if code, body, _ := e.do(server, "POST", "/data-collector/v0", withoutOrg(t, unnamedStart)); code != http.StatusOK {
		t.Fatalf("run naming no org = %d %s, want 200", code, body)
	}
	if got := runStatus(t, e, unnamedID); got != "started" {
		t.Errorf("run naming no org: status in the key's org = %q, want started", got)
	}

	// Another org: refused, and stored nowhere.
	foreignID, foreignStart, foreignConverge := runMessages(t, other.org, "n1", start)
	for _, msg := range [][]byte{foreignStart, foreignConverge} {
		code, body, _ := e.do(server, "POST", "/data-collector/v0", msg)
		if code != http.StatusForbidden || !strings.Contains(errorText(body), "only under org") {
			t.Fatalf("another org's run = %d %s, want 403 naming the key's org", code, body)
		}
	}
	if got := runStatus(t, other, foreignID); got != "" {
		t.Errorf("a refused run was stored in the org it named (status %q)", got)
	}
	if got := runStatus(t, e, foreignID); got != "" {
		t.Errorf("a refused run was stored in the key's org (status %q)", got)
	}

	// With reports:write-any-org, the org it names.
	anyOrg, err := auth.ParsePermissions("reports:write; reports:write-any-org; profiles:read")
	if err != nil {
		t.Fatal(err)
	}
	proxy := e.mint("proxy", anyOrg, nil)
	for _, msg := range [][]byte{foreignStart, foreignConverge} {
		if code, body, _ := e.do(proxy, "POST", "/data-collector/v0", msg); code != http.StatusOK {
			t.Fatalf("another org's run with reports:write-any-org = %d %s, want 200", code, body)
		}
	}
	if got := runStatus(t, other, foreignID); got != "success" {
		t.Errorf("run filed with reports:write-any-org: status in the named org = %q, want success", got)
	}
}

// A run whose id another org already holds is refused with 409, and that
// org's run is left as it was, even when the message names the sender's
// own org.
func TestARunIDAnotherOrgHoldsIsRefused(t *testing.T) {
	e := newTestEnv(t, nil)
	other := newTestEnv(t, nil)
	theirs := other.mint("server", mustPreset(t, "server", nil), nil)
	mine := e.mint("server", mustPreset(t, "server", nil), nil)
	start := time.Now().Add(-time.Hour)

	runID, runStart, runConverge := runMessages(t, other.org, "n1", start)
	for _, msg := range [][]byte{runStart, runConverge} {
		if code, body, _ := other.do(theirs, "POST", "/data-collector/v0", msg); code != http.StatusOK {
			t.Fatalf("their run = %d %s, want 200", code, body)
		}
	}

	// The same run id, filed under e's org with a forged failure.
	var m map[string]any
	if err := json.Unmarshal(runConverge, &m); err != nil {
		t.Fatal(err)
	}
	m["organization_name"], m["status"] = e.org, "failure"
	forged, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	code, body, _ := e.do(mine, "POST", "/data-collector/v0", forged)
	if code != http.StatusConflict {
		t.Fatalf("a run id another org holds = %d %s, want 409", code, body)
	}
	if got := runStatus(t, other, runID); got != "success" {
		t.Errorf("their run's status after the forged one = %q, want success", got)
	}
	if got := runStatus(t, e, runID); got != "" {
		t.Errorf("the forged run is visible in the sender's org (status %q)", got)
	}
}

// Only the CLI grants reports:write-any-org: a keys:admin key can't hand
// out more than its own org, and the admin preset doesn't include it.
func TestKeysAPIRefusesReportsAnyOrg(t *testing.T) {
	e := newTestEnv(t, nil)
	body := `{"name":"` + e.org + `-proxy","permissions":[{"permission":"reports:write"},{"permission":"reports:write-any-org"}]}`
	code, resp, _ := e.do(e.admin, "POST", "/api/v0/keys", []byte(body))
	if code != http.StatusForbidden || !strings.Contains(errorText(resp), "only be granted with the cinc-collector CLI") {
		t.Fatalf("create with reports:write-any-org = %d %s, want 403 pointing at the CLI", code, resp)
	}

	code, resp, _ = e.do(e.admin, "POST", "/api/v0/keys", []byte(`{"name":"`+e.org+`-admin2","preset":"admin"}`))
	if code != http.StatusCreated {
		t.Fatalf("create admin key = %d %s, want 201", code, resp)
	}
	var created struct{ Permissions auth.Grants }
	if err := json.Unmarshal(resp, &created); err != nil {
		t.Fatal(err)
	}
	if created.Permissions.Has(auth.ReportsAnyOrg) {
		t.Error("an admin-preset key holds reports:write-any-org")
	}
}
