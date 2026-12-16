package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/retention"
	"github.com/cinc-project/cinc-collector/internal/storage"
	"github.com/cinc-project/cinc-collector/internal/storage/local"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// testEnv is the real API over a real SereneDB and a local blob store, for
// one fresh org. It skips without CINC_COLLECTOR_TEST_DB_DSN, like the
// store's own integration tests.
type testEnv struct {
	t          *testing.T
	h          http.Handler
	org        string
	tokens     *store.TokenStore
	namespaces *store.NamespaceStore
	profiles   *store.ProfileStore
	runs       *store.RunStore
	reports    *store.ReportStore
	retention  *store.RetentionStore
	cache      *retention.Cache
	db         *store.DB
	admin      string // a key with the admin preset in org
}

func newTestEnv(t *testing.T, blobs storage.Backend) *testEnv {
	t.Helper()
	dsn := os.Getenv("CINC_COLLECTOR_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("CINC_COLLECTOR_TEST_DB_DSN not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := store.Open(ctx, dsn, 5)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(db.Close)
	if err := store.Migrate(dsn); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	if blobs == nil {
		lb, err := local.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		blobs = lb
	}
	e := &testEnv{
		t:          t,
		org:        "org-" + strings.ReplaceAll(t.Name(), "/", "-") + "-" + time.Now().Format("150405.000000000"),
		tokens:     store.NewTokenStore(db),
		namespaces: store.NewNamespaceStore(db),
		profiles:   store.NewProfileStore(db),
		runs:       store.NewRunStore(db),
		reports:    store.NewReportStore(db),
		retention:  store.NewRetentionStore(db),
		db:         db,
	}
	e.cache = retention.NewCache(e.retention, retention.DefaultCacheTTL, nil)
	e.h = New(Options{
		DB: db, Tokens: e.tokens, Namespaces: e.namespaces, Profiles: e.profiles,
		Runs: e.runs, Reports: e.reports, Nodes: store.NewNodeStore(db), Blobs: blobs,
		Retention: e.retention, RetentionCache: e.cache,
	}).Handler()
	e.admin = e.mint("admin", mustPreset(t, "admin", nil), nil)
	return e
}

func mustPreset(t *testing.T, name string, namespaces []string) auth.Grants {
	t.Helper()
	g, err := auth.Preset(name, namespaces)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// mint creates a key in the env's org directly in the store, bypassing the
// API's checks (so a test can also give one an expiry in the past).
func (e *testEnv) mint(name string, grants auth.Grants, expires *time.Time) string {
	e.t.Helper()
	token, _, err := e.tokens.Create(context.Background(), store.TokenSpec{
		Name: e.org + "-" + name, Org: e.org, Grants: grants, ExpiresAt: expires,
	})
	if err != nil {
		e.t.Fatalf("mint %s: %v", name, err)
	}
	return token
}

// namespace creates a namespace in the env's org directly in the store.
func (e *testEnv) namespace(name string) {
	e.t.Helper()
	if _, err := e.namespaces.Create(context.Background(), store.Namespace{Org: e.org, Name: name}); err != nil {
		e.t.Fatalf("create namespace %s: %v", name, err)
	}
}

// do sends a request with token (none if empty) and returns the status, the
// body, and the response headers.
func (e *testEnv) do(token, method, path string, body []byte) (int, []byte, http.Header) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes(), rec.Header()
}

// errorText returns an {"error": [...]} body's messages.
func errorText(body []byte) string {
	var e struct {
		Error []string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return strings.Join(e.Error, "; ")
}

// profileTarball returns a .tar.gz holding an inspec.yml for name/version
// and one control, as `inspec archive` writes it. extra distinguishes two
// tarballs of the same version.
func profileTarball(t *testing.T, name, version, extra string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{
		{"inspec.yml", "name: " + name + "\ntitle: " + name + " title\nversion: " + version + "\nsupports:\n  - platform: unix\n"},
		{"controls/x.rb", "# " + extra + "\ncontrol 'x' do\nend\n"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// macOSTarball returns a profile laid out as macOS tar writes `tar czf
// p.tar.gz p/` when the files carry extended attributes: an AppleDouble
// "._" file beside each.
func macOSTarball(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{
		{"._p", "\x00\x05\x16\x07"},
		{"p/._inspec.yml", "\x00\x05\x16\x07"},
		{"p/inspec.yml", "name: p\nversion: 1.0.0\n"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
