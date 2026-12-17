package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cinc-project/cinc-collector/internal/auth"
)

// testDB opens a connection to a real SereneDB instance for integration
// tests, skipping if CINC_COLLECTOR_TEST_DB_DSN isn't set -- so `go test
// ./...` needs no external services by default, matching cinc-server-ng's
// own convention. Point it at the dev/docker-compose.yml instance locally;
// CI provides it via a SereneDB service container.
func testDB(t *testing.T) *DB {
	t.Helper()
	dsn := os.Getenv("CINC_COLLECTOR_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("CINC_COLLECTOR_TEST_DB_DSN not set; skipping integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := Open(ctx, dsn, 5)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := Migrate(dsn); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

func TestTokenStoreLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	tokens := NewTokenStore(db)

	name := uniqueName(t, "token")
	org := uniqueName(t, "org")
	grants := auth.Grants{{Permission: auth.ReportsRead}, {Permission: auth.ProfilesWrite, Namespaces: []string{"security"}}}
	expires := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	plaintext, info, err := tokens.Create(ctx, TokenSpec{
		Name: name, Org: org, Grants: grants, ExpiresAt: &expires, Description: "for a test", CreatedBy: "tester",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if info.ID == "" || info.Name != name || info.Org != org || info.Description != "for a test" || info.CreatedBy != "tester" {
		t.Errorf("Create returned %+v", info)
	}
	if info.ExpiresAt == nil || !info.ExpiresAt.Equal(expires) {
		t.Errorf("ExpiresAt = %v, want %v", info.ExpiresAt, expires)
	}
	if _, _, err := tokens.Create(ctx, TokenSpec{Name: name, Org: org, Grants: grants}); !errors.Is(err, ErrConflict) {
		t.Errorf("second Create with the same name = %v, want ErrConflict", err)
	}

	p, err := tokens.Authenticate(ctx, auth.HashToken(plaintext))
	if err != nil || p == nil {
		t.Fatalf("Authenticate = %v, %v; want the key", p, err)
	}
	if p.Name != name || p.Org != org || p.Grants.String() != grants.Normalize().String() || p.ExpiresAt == nil {
		t.Errorf("Authenticate = %+v", p)
	}

	// The org filter, and the permissions round trip through List.
	listed, err := tokens.List(ctx, org)
	if err != nil || len(listed) != 1 || listed[0].Permissions.String() != "reports:read; profiles:write=security" {
		t.Fatalf("List(org) = %+v, %v", listed, err)
	}

	if err := tokens.SetGrants(ctx, name, auth.Grants{{Permission: auth.ReportsWrite}}); err != nil {
		t.Fatalf("SetGrants: %v", err)
	}
	if p, _ := tokens.Authenticate(ctx, auth.HashToken(plaintext)); p == nil || p.Grants.String() != "reports:write" {
		t.Errorf("after SetGrants, Authenticate = %+v", p)
	}
	if err := tokens.SetGrants(ctx, name+"-missing", auth.Grants{{Permission: auth.ReportsWrite}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetGrants on a missing key = %v, want ErrNotFound", err)
	}

	// Revoking by id is scoped to the key's org.
	if err := tokens.RevokeID(ctx, org+"-other", info.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("RevokeID from another org = %v, want ErrNotFound", err)
	}
	if err := tokens.RevokeID(ctx, org, "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RevokeID with a malformed id = %v, want ErrNotFound", err)
	}
	if err := tokens.RevokeID(ctx, org, info.ID); err != nil {
		t.Fatalf("RevokeID: %v", err)
	}
	if p, err := tokens.Authenticate(ctx, auth.HashToken(plaintext)); err != nil || p != nil {
		t.Fatalf("Authenticate after revoke = %+v, %v; want nil", p, err)
	}
	if err := tokens.RevokeID(ctx, org, info.ID); err != nil {
		t.Errorf("revoking an already-revoked key = %v, want nil", err)
	}
}

func TestNamespaceStoreLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	namespaces := NewNamespaceStore(db)
	profiles := NewProfileStore(db)
	org := uniqueName(t, "org")

	n, err := namespaces.Create(ctx, Namespace{Org: org, Name: "security", Description: "Security team", CreatedBy: "tester"})
	if err != nil || n.ID == "" || n.Name != "security" {
		t.Fatalf("Create = %+v, %v", n, err)
	}
	if _, err := namespaces.Create(ctx, Namespace{Org: org, Name: "security"}); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate Create = %v, want ErrConflict", err)
	}
	// The same name in another org is a different namespace.
	if _, err := namespaces.Create(ctx, Namespace{Org: org + "-b", Name: "security"}); err != nil {
		t.Errorf("Create in another org: %v", err)
	}
	if _, err := namespaces.Create(ctx, Namespace{Org: org, Name: "app"}); err != nil {
		t.Fatal(err)
	}
	list, err := namespaces.List(ctx, org)
	if err != nil || len(list) != 2 || list[0].Name != "app" || list[1].Name != "security" {
		t.Fatalf("List = %+v, %v; want app, security", list, err)
	}

	if _, err := profiles.Create(ctx, ProfileMetadata{Org: org, Namespace: "security", Name: "cis", Version: "1.0.0", SHA256: "x", StorageKey: "k", SizeBytes: 1}); err != nil {
		t.Fatal(err)
	}
	if err := namespaces.Delete(ctx, org, "security"); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Delete of a namespace holding a profile = %v, want ErrNotEmpty", err)
	}
	if err := namespaces.Delete(ctx, org, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete of a missing namespace = %v, want ErrNotFound", err)
	}
	if err := namespaces.Delete(ctx, org, "app"); err != nil {
		t.Errorf("Delete of an empty namespace: %v", err)
	}
	if _, err := namespaces.Get(ctx, org, "app"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get after Delete = %v, want ErrNotFound", err)
	}
}

func TestNodeStoreUpsertIsIdempotentOnConflict(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	nodes := NewNodeStore(db)
	org := uniqueName(t, "org")

	first := NodeUpsert{Org: org, Name: "node1", Platform: "ubuntu", SeenAt: time.Now()}
	if err := nodes.Upsert(ctx, first); err != nil {
		t.Fatalf("Upsert (create): %v", err)
	}

	second := first
	second.Platform = "rhel"
	second.SeenAt = first.SeenAt.Add(time.Minute)
	if err := nodes.Upsert(ctx, second); err != nil {
		t.Fatalf("Upsert (update): %v", err)
	}

	got, err := nodes.Get(ctx, org, "node1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Platform != "rhel" {
		t.Errorf("Platform = %q, want rhel (the second upsert should win)", got.Platform)
	}
}

func TestReportStoreSearch(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	reports := NewReportStore(db)
	org := uniqueName(t, "org")

	failed, passed := 0, 1
	err := reports.Create(ctx, ComplianceReport{
		ReportID:       uuid.New().String(),
		Org:            org,
		NodeName:       "node1",
		Status:         "passed",
		ControlsPassed: &passed,
		ControlsFailed: &failed,
		Profiles:       json.RawMessage(`[]`),
		RawReport:      json.RawMessage(`{}`),
		StartTime:      time.Now(),
	}, "ssh hardening baseline disable root login")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// SereneDB's inverted index is near-real-time, not immediately
	// consistent (it has a refresh_interval, ~1s by default): a row just
	// written may not be searchable yet. Poll briefly rather than assuming
	// either instant visibility or a fixed delay. See docs/specs.
	var results []SearchResult
	deadline := time.Now().Add(5 * time.Second)
	for {
		results, err = reports.Search(ctx, org, "hardening", "", 10)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(results) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(results) != 1 {
		t.Fatalf("Search returned %d results, want 1", len(results))
	}
	if results[0].NodeName != "node1" {
		t.Errorf("NodeName = %q, want node1", results[0].NodeName)
	}
}

func uniqueName(t *testing.T, prefix string) string {
	t.Helper()
	return prefix + "-" + t.Name() + "-" + time.Now().Format("150405.000000000")
}

// A run_id another org already holds is left alone: no key can overwrite
// another org's run by sending its id.
func TestRunUpsertLeavesAnotherOrgsRunAlone(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	runs := NewRunStore(db)
	owner, intruder := uniqueName(t, "owner"), uniqueName(t, "intruder")
	runID := uuid.NewString()
	start := time.Now().UTC().Truncate(time.Second)

	if err := runs.Upsert(ctx, ConvergeRun{RunID: runID, Org: owner, NodeName: "n1", Status: "started", StartTime: start}); err != nil {
		t.Fatalf("Upsert (create): %v", err)
	}
	if err := runs.Upsert(ctx, ConvergeRun{RunID: runID, Org: owner, NodeName: "n1", Status: "success", StartTime: start}); err != nil {
		t.Fatalf("Upsert (same org): %v", err)
	}
	err := runs.Upsert(ctx, ConvergeRun{RunID: runID, Org: intruder, NodeName: "n1", Status: "failure", StartTime: start, RawMessage: []byte(`{"forged":true}`)})
	if !errors.Is(err, ErrOtherOrg) {
		t.Fatalf("Upsert (other org) = %v, want ErrOtherOrg", err)
	}
	got, err := runs.Get(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Org != owner || got.Status != "success" || len(got.RawMessage) != 0 {
		t.Errorf("run after another org's upsert = org %q, status %q, raw %q; want %q, success, none", got.Org, got.Status, got.RawMessage, owner)
	}
}
