package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeStore struct {
	byHash map[string]Principal
}

func (f fakeStore) Authenticate(_ context.Context, tokenHash string) (*Principal, error) {
	p, ok := f.byHash[tokenHash]
	if !ok {
		return nil, nil
	}
	return &p, nil
}

var testNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

// newTestKeys returns a middleware over three keys: reader holds
// reports:read, admin holds everything, expired held everything until an
// hour ago.
func newTestKeys(t *testing.T) (m *Middleware, reader, admin, expired string) {
	t.Helper()
	store := fakeStore{byHash: map[string]Principal{}}
	add := func(name string, grants Grants, expires *time.Time) string {
		token, hash, err := GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		store.byHash[hash] = Principal{ID: name + "-id", Name: name, Org: "acme", Grants: grants, ExpiresAt: expires}
		return token
	}
	all, err := Preset("admin", nil)
	if err != nil {
		t.Fatal(err)
	}
	past := testNow.Add(-time.Hour)
	future := testNow.Add(time.Hour)
	reader = add("reader", Grants{{Permission: ReportsRead}}, nil)
	admin = add("admin", all, &future)
	expired = add("expired", all, &past)
	return NewMiddleware(store, func() time.Time { return testNow }), reader, admin, expired
}

func call(h http.HandlerFunc, header, value string) (int, string) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if header != "" {
		req.Header.Set(header, value)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	var body struct {
		Error []string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, strings.Join(body.Error, "; ")
}

func TestMiddlewareRequire(t *testing.T) {
	m, reader, admin, expired := newTestKeys(t)

	var saw *Principal
	ok := func(w http.ResponseWriter, r *http.Request) {
		saw = PrincipalFrom(r.Context())
		w.WriteHeader(http.StatusOK)
	}
	needsRead := m.Require(ReportsRead, ok)
	needsKeys := m.Require(KeysAdmin, ok)
	anyKey := m.Require("", ok)

	if code, _ := call(needsRead, "", ""); code != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", code)
	}
	if code, _ := call(needsRead, "Authorization", "Bearer cinc_wrongvalue"); code != http.StatusUnauthorized {
		t.Errorf("unknown key = %d, want 401", code)
	}

	// Baseline: the reader key works where its permission is required...
	if code, msg := call(needsRead, "Authorization", "Bearer "+reader); code != http.StatusOK {
		t.Fatalf("reader on a reports:read route = %d %s, want 200", code, msg)
	}
	if saw == nil || saw.Name != "reader" || saw.Org != "acme" || TokenOrgOf(saw) != "acme" {
		t.Errorf("handler saw principal %+v, want reader in acme", saw)
	}
	// ...and is refused where it isn't, with the missing permission named.
	if code, msg := call(needsKeys, "Authorization", "Bearer "+reader); code != http.StatusForbidden || !strings.Contains(msg, "keys:admin") {
		t.Errorf("reader on a keys:admin route = %d %q, want 403 naming keys:admin", code, msg)
	}
	if code, _ := call(needsKeys, "Authorization", "Bearer "+admin); code != http.StatusOK {
		t.Errorf("admin on a keys:admin route = %d, want 200", code)
	}
	// A route needing no particular permission takes any valid key.
	if code, _ := call(anyKey, "Authorization", "Bearer "+reader); code != http.StatusOK {
		t.Errorf("reader on an any-key route = %d, want 200", code)
	}

	if code, msg := call(anyKey, "Authorization", "Bearer "+expired); code != http.StatusUnauthorized || !strings.Contains(msg, "expired") {
		t.Errorf("expired key = %d %q, want 401 saying it expired", code, msg)
	}
}

// The ingest endpoint's real callers -- chef-client's data_collector
// handler (via cinc-server-ng's reverse proxy) and InSpec's own automate
// reporter -- send the key as X-Data-Collector-Token, not Authorization:
// Bearer. See bearerToken's comment.
func TestMiddlewareAcceptsXDataCollectorToken(t *testing.T) {
	m, reader, _, _ := newTestKeys(t)
	h := m.Require(ReportsRead, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	if code, _ := call(h, "X-Data-Collector-Token", reader); code != http.StatusOK {
		t.Errorf("key via X-Data-Collector-Token = %d, want 200", code)
	}

	// Authorization takes precedence when both headers are set.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer cinc_wrongvalue")
	req.Header.Set("X-Data-Collector-Token", reader)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 (a malformed Authorization header should not silently fall back)", rec.Code)
	}
}
