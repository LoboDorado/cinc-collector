package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cinc-project/cinc-collector/internal/store"
)

func TestKeyAdministration(t *testing.T) {
	e := newTestEnv(t, nil)
	e.namespace("security")
	reader := e.mint("reader", mustPreset(t, "read-only", nil), nil)
	body := []byte(`{"name":"` + e.org + `-ci","description":"CI publisher","preset":"publisher","namespaces":["security"]}`)

	// Baseline: a key without keys:admin can't mint keys.
	if code, b, _ := e.do(reader, "POST", "/api/v0/keys", body); code != http.StatusForbidden {
		t.Fatalf("read-only key creating a key = %d %s, want 403", code, b)
	}

	code, b, _ := e.do(e.admin, "POST", "/api/v0/keys", body)
	if code != http.StatusCreated {
		t.Fatalf("admin creating a key = %d %s, want 201", code, b)
	}
	var created struct {
		ID, Name, Org, Key, Description, CreatedBy string
	}
	if err := json.Unmarshal(b, &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.Key, "cinc_") || created.Org != e.org || created.Description != "CI publisher" || !strings.HasPrefix(created.CreatedBy, "key ") {
		t.Errorf("create answered %s", b)
	}

	// The new key works, with exactly the preset's permissions.
	code, b, _ = e.do(created.Key, "GET", "/api/v0/whoami", nil)
	if code != http.StatusOK || !strings.Contains(string(b), `"permission":"profiles:write","namespaces":["security"]`) || strings.Contains(string(b), "keys:admin") {
		t.Errorf("whoami for the new key = %d %s", code, b)
	}
	if code, _, _ := e.do(created.Key, "POST", "/api/v0/profiles/security", profileTarball(t, "p", "1.0.0", "")); code != http.StatusCreated {
		t.Errorf("the new publisher key uploading to its namespace = %d, want 201", code)
	}

	// The list shows it, never its secret.
	code, b, _ = e.do(e.admin, "GET", "/api/v0/keys", nil)
	if code != http.StatusOK || !strings.Contains(string(b), created.Name) || strings.Contains(string(b), created.Key) || strings.Contains(string(b), "token_hash") {
		t.Errorf("list = %d %s", code, b)
	}

	// Refusals.
	for _, tc := range []struct {
		what, body string
		want       int
		text       string
	}{
		{"duplicate name", string(body), http.StatusConflict, "already exists"},
		{"unknown namespace", `{"name":"` + e.org + `-x","preset":"publisher","namespaces":["nope"]}`, http.StatusBadRequest, "does not exist"},
		{"preset and permissions", `{"name":"` + e.org + `-x","preset":"ingest","permissions":[{"permission":"reports:read"}]}`, http.StatusBadRequest, "not both"},
		{"unknown permission", `{"name":"` + e.org + `-x","permissions":[{"permission":"reports:delete"}]}`, http.StatusBadRequest, "unknown permission"},
		{"no permissions", `{"name":"` + e.org + `-x"}`, http.StatusBadRequest, "no permissions"},
		{"expiry in the past", `{"name":"` + e.org + `-x","preset":"ingest","expires_at":"2000-01-01T00:00:00Z"}`, http.StatusBadRequest, "future"},
		{"bad name", `{"name":"has space","preset":"ingest"}`, http.StatusBadRequest, "invalid key name"},
		{"unknown field", `{"name":"` + e.org + `-x","preset":"ingest","org":"other"}`, http.StatusBadRequest, "unknown field"},
	} {
		code, b, _ := e.do(e.admin, "POST", "/api/v0/keys", []byte(tc.body))
		if code != tc.want || !strings.Contains(errorText(b), tc.text) {
			t.Errorf("%s: %d %s, want %d mentioning %q", tc.what, code, b, tc.want, tc.text)
		}
	}

	// Revoking: another org's admin can't, this org's can, and then the key
	// stops working.
	other := newTestEnv(t, nil)
	if code, _, _ := other.do(other.admin, "DELETE", "/api/v0/keys/"+created.ID, nil); code != http.StatusNotFound {
		t.Errorf("another org revoking the key = %d, want 404", code)
	}
	if code, _, _ := e.do(e.admin, "DELETE", "/api/v0/keys/not-a-uuid", nil); code != http.StatusNotFound {
		t.Errorf("revoking a malformed id = %d, want 404", code)
	}
	if code, b, _ := e.do(e.admin, "DELETE", "/api/v0/keys/"+created.ID, nil); code != http.StatusOK {
		t.Fatalf("revoke = %d %s", code, b)
	}
	if code, _, _ := e.do(created.Key, "GET", "/api/v0/whoami", nil); code != http.StatusUnauthorized {
		t.Errorf("a revoked key = %d, want 401", code)
	}
}

func TestExpiredKeyIsRefused(t *testing.T) {
	e := newTestEnv(t, nil)
	past := time.Now().Add(-time.Minute)
	expired := e.mint("expired", mustPreset(t, "admin", nil), &past)
	code, b, _ := e.do(expired, "GET", "/api/v0/whoami", nil)
	if code != http.StatusUnauthorized || !strings.Contains(errorText(b), "expired") {
		t.Errorf("expired key = %d %s, want 401 saying it expired", code, b)
	}
	future := time.Now().Add(time.Hour)
	if code, _, _ := e.do(e.mint("live", mustPreset(t, "admin", nil), &future), "GET", "/api/v0/whoami", nil); code != http.StatusOK {
		t.Errorf("a key that hasn't expired = %d, want 200", code)
	}
}

func TestNamespaceAdministration(t *testing.T) {
	e := newTestEnv(t, nil)
	publisher := e.mint("publisher", mustPreset(t, "publisher", []string{"*"}), nil)

	// Baseline: a publisher can't create namespaces, even with every
	// namespace in its grants.
	if code, b, _ := e.do(publisher, "POST", "/api/v0/namespaces", []byte(`{"name":"security"}`)); code != http.StatusForbidden {
		t.Fatalf("publisher creating a namespace = %d %s, want 403", code, b)
	}
	code, b, _ := e.do(e.admin, "POST", "/api/v0/namespaces", []byte(`{"name":"security","description":"Security team"}`))
	if code != http.StatusCreated || !strings.Contains(string(b), `"Description":"Security team"`) {
		t.Fatalf("admin creating a namespace = %d %s, want 201", code, b)
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"name":"security"}`, http.StatusConflict},
		{`{"name":"Security"}`, http.StatusBadRequest},
		{`{"name":"a/b"}`, http.StatusBadRequest},
		{`{"name":""}`, http.StatusBadRequest},
	} {
		if code, b, _ := e.do(e.admin, "POST", "/api/v0/namespaces", []byte(tc.body)); code != tc.want {
			t.Errorf("create %s = %d %s, want %d", tc.body, code, b, tc.want)
		}
	}

	code, b, _ = e.do(publisher, "GET", "/api/v0/namespaces", nil)
	if code != http.StatusOK || !strings.Contains(string(b), `"Name":"security"`) {
		t.Errorf("list = %d %s", code, b)
	}

	if code, _, _ := e.do(publisher, "POST", "/api/v0/profiles/security", profileTarball(t, "p", "1.0.0", "")); code != http.StatusCreated {
		t.Fatalf("publishing into the new namespace = %d", code)
	}
	if code, b, _ := e.do(e.admin, "DELETE", "/api/v0/namespaces/security", nil); code != http.StatusConflict {
		t.Errorf("deleting a namespace holding a profile = %d %s, want 409", code, b)
	}
	if code, _, _ := e.do(e.admin, "DELETE", "/api/v0/profiles/security/p/1.0.0", nil); code != http.StatusOK {
		t.Fatal("delete profile")
	}
	if code, b, _ := e.do(e.admin, "DELETE", "/api/v0/namespaces/security", nil); code != http.StatusOK {
		t.Errorf("deleting an empty namespace = %d %s, want 200", code, b)
	}
	if code, _, _ := e.do(e.admin, "DELETE", "/api/v0/namespaces/security", nil); code != http.StatusNotFound {
		t.Errorf("deleting it again = %d, want 404", code)
	}
}

// A run or report looked up by id must belong to the key's org: ids are
// not secrets, and every key reads only its own org's data.
func TestRunsAndReportsByIDStayInTheKeysOrg(t *testing.T) {
	e := newTestEnv(t, nil)
	other := newTestEnv(t, nil)
	ctx := context.Background()
	runID := uuid.NewString()
	if err := e.runs.Upsert(ctx, store.ConvergeRun{RunID: runID, Org: e.org, NodeName: "n1", Status: "success", StartTime: time.Now(), RawMessage: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if code, b, _ := e.do(e.admin, "GET", "/api/v0/runs/"+runID, nil); code != http.StatusOK {
		t.Fatalf("own org's run = %d %s, want 200", code, b)
	}
	if code, b, _ := other.do(other.admin, "GET", "/api/v0/runs/"+runID, nil); code != http.StatusNotFound {
		t.Errorf("another org's run = %d %s, want 404", code, b)
	}
}
